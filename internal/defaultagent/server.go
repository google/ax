// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package defaultagent is the built-in agent: it serves AgentService by
// running each session's conversation on a Gemini model through the Gemini
// Interactions API.
//
// Sessions are kept in the store: the session, its events and the
// conversation the model sees. An input is processed in the background as one
// model turn; the agent runs no tools, so it asks for no permissions. The
// turn's events are published when it ends.
//
// Because a session records its running input, a session left RUNNING by a
// stopped ax-server is resumed by Resume. Every update to a session is
// conditional on the version it read, so an input that is canceled, or
// processed twice by two replicas, leaves a single consistent session.
//
// TODO: Run the default agent in a Task instead of in-process inside ax-server.
package defaultagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Server implements v1alpha1.AgentServiceServer.
type Server struct {
	v1alpha1.UnimplementedAgentServiceServer

	agents   AgentResolver
	sessions store.Store
	tasks    TaskLifecycle
	gemini   *geminiClient
	now      func() time.Time

	// pollInterval is how often StreamEvents reads a session it was not
	// notified about, which another replica may be processing.
	pollInterval time.Duration

	mu sync.Mutex
	// running cancels the turns this server is running, by session key.
	running map[string]context.CancelFunc
	// suspendAfter tracks per-turn suspend_after_turn requests by session key.
	suspendAfter map[string]bool
	// watchers are the StreamEvents calls following each session, by session
	// key; notify wakes them when this server updates the session.
	watchers map[string]map[chan struct{}]bool
	wg       sync.WaitGroup
}

// maxInputBytes bounds the text of SendRequest.input.
const maxInputBytes = 1 << 20

// Option configures a Server.
type Option func(*Server)

// WithBaseURL sets the Gemini API endpoint. The default is DefaultBaseURL.
func WithBaseURL(url string) Option {
	return func(s *Server) { s.gemini.baseURL = url }
}

// WithHTTPClient sets the HTTP client for the Gemini API. The default is
// http.DefaultClient.
func WithHTTPClient(c *http.Client) Option {
	return func(s *Server) { s.gemini.http = c }
}

// NewServer returns a Server that runs the agents that agents resolves and
// keeps its sessions in sessions.
func NewServer(agents AgentResolver, sessions store.Store, opts ...Option) *Server {
	s := &Server{
		agents:       agents,
		sessions:     sessions,
		gemini:       &geminiClient{baseURL: DefaultBaseURL, http: http.DefaultClient},
		now:          time.Now,
		pollInterval: time.Second,
		watchers:     map[string]map[chan struct{}]bool{},
		running:      map[string]context.CancelFunc{},
		suspendAfter: map[string]bool{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Resume continues the inputs of the sessions that are RUNNING in the store,
// such as sessions left behind by a stopped ax-server. Call it once the
// server starts.
func (s *Server) Resume(ctx context.Context) error {
	recs, err := s.sessions.ListSessions(ctx, v1alpha1.Status_STATUS_RUNNING)
	if err != nil {
		return fmt.Errorf("listing running sessions: %w", err)
	}
	for _, rec := range recs {
		s.start(rec.Session.GetAgent().GetAtespace(), rec.Session.GetId())
	}
	return nil
}

var createOp = operation.Operation{Type: operation.Create}

func invalid(errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
}

func atespaceOrDefault(atespace string) string {
	if atespace == "" {
		return v1alpha1.DefaultAtespace
	}
	return atespace
}

// Send implements v1alpha1.AgentServiceServer.
func (s *Server) Send(ctx context.Context, req *v1alpha1.SendRequest) (*v1alpha1.Session, error) {
	if err := invalid(apivalidation.Validate_SendRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	input := req.GetInput().GetText()
	switch {
	case strings.TrimSpace(input) == "":
		return nil, status.Error(codes.InvalidArgument, "input.text: must not be blank")
	case len(input) > maxInputBytes:
		return nil, status.Errorf(codes.InvalidArgument, "input.text: must be at most %d bytes, got %d", maxInputBytes, len(input))
	case strings.ContainsRune(input, 0):
		return nil, status.Error(codes.InvalidArgument, "input.text: must not contain NUL bytes")
	}
	id := req.GetSessionId()
	if id != "" {
		u, err := uuid.Parse(id)
		if err != nil || u.String() != strings.ToLower(id) {
			return nil, status.Errorf(codes.InvalidArgument, "session_id: %q must be a UUID", id)
		}
	}
	mode := req.GetPermissionMode()
	if _, ok := v1alpha1.PermissionMode_name[int32(mode)]; !ok {
		return nil, status.Errorf(codes.InvalidArgument, "permission_mode: unknown mode %d", mode)
	}
	agent := &v1alpha1.AgentRef{
		Name:     req.GetAgent().GetName(),
		Atespace: atespaceOrDefault(req.GetAgent().GetAtespace()),
	}

	var rec *store.SessionRecord
	if id != "" {
		var err error
		rec, err = s.sessions.GetSession(ctx, agent.GetAtespace(), id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
		}
	}
	now := timestamppb.New(s.now())
	if rec == nil {
		resolved, err := s.agents.ResolveAgent(ctx, agent.GetAtespace(), agent.GetName())
		if err != nil {
			return nil, err
		}
		if id == "" {
			id = uuid.NewString()
		}
		if mode == v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED {
			mode = v1alpha1.PermissionMode_PERMISSION_MODE_ASK
		}
		var taskName string
		if resolved != nil && resolved.Resource != nil {
			taskName = agentTaskName(agent.GetName(), id)
		}
		rec = &store.SessionRecord{Session: &v1alpha1.Session{
			Id:             id,
			Agent:          agent,
			PermissionMode: mode,
			CreateTime:     now,
			TaskName:       taskName,
		}}
		accept(rec, input, now)
		if err := s.sessions.CreateSession(ctx, rec); err != nil {
			return nil, updateError(id, err)
		}
	} else {
		sess := rec.Session
		if agent.GetName() != "" && agent.GetName() != sess.GetAgent().GetName() {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q runs agent %q, not %q; a session cannot switch agents", id, sess.GetAgent().GetName(), agent.GetName())
		}
		if mode != v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED && mode != sess.GetPermissionMode() {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q has permission mode %s, not %s", id, sess.GetPermissionMode(), mode)
		}
		if sess.GetStatus() == v1alpha1.Status_STATUS_RUNNING {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q is busy with another input", id)
		}
		accept(rec, input, now)
		if err := s.sessions.SaveSession(ctx, rec); err != nil {
			return nil, updateError(id, err)
		}
	}
	key := sessionKey(agent.GetAtespace(), id)
	if req.GetSuspendAfterTurn() {
		s.mu.Lock()
		s.suspendAfter[key] = true
		s.mu.Unlock()
	}
	s.notify(key)
	s.startWithDepth(agent.GetAtespace(), id, subAgentDepth(ctx))
	return proto.CloneOf(rec.Session), nil
}

// accept makes input the input the session is processing.
func accept(rec *store.SessionRecord, input string, now *timestamppb.Timestamp) {
	rec.Session.Status = v1alpha1.Status_STATUS_RUNNING
	rec.Session.LastResult = &v1alpha1.Result{
		Status:    v1alpha1.Status_STATUS_RUNNING,
		Input:     input,
		StartTime: now,
	}
	publish(rec, now, &v1alpha1.Event{Type: &v1alpha1.Event_Status{Status: &v1alpha1.StatusEvent{
		Status: v1alpha1.Status_STATUS_RUNNING,
		Agent:  proto.CloneOf(rec.Session.GetAgent()),
	}}})
	publish(rec, now, &v1alpha1.Event{Type: &v1alpha1.Event_Input{Input: &v1alpha1.InputEvent{Text: input}}})
}

// finish ends the input the session is processing: it publishes ev, the
// input's final status event, and makes the session idle.
func finish(rec *store.SessionRecord, now *timestamppb.Timestamp, ev *v1alpha1.StatusEvent) {
	res := rec.Session.GetLastResult()
	res.Status = ev.GetStatus()
	res.Error = ev.GetError()
	res.FinishTime = now
	publish(rec, now, &v1alpha1.Event{Type: &v1alpha1.Event_Status{Status: ev}})
	rec.Session.Status = v1alpha1.Status_STATUS_IDLE
	publish(rec, now, &v1alpha1.Event{Type: &v1alpha1.Event_Status{Status: &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_IDLE}}})
}

// publish adds ev to the session's events with the next seq.
func publish(rec *store.SessionRecord, now *timestamppb.Timestamp, ev *v1alpha1.Event) {
	ev.Seq = 1
	if n := len(rec.Events); n > 0 {
		ev.Seq = rec.Events[n-1].GetSeq() + 1
	}
	ev.Time = now
	rec.Events = append(rec.Events, ev)
	rec.Session.UpdateTime = now
}

// GetSession implements v1alpha1.AgentServiceServer.
func (s *Server) GetSession(ctx context.Context, req *v1alpha1.GetSessionRequest) (*v1alpha1.Session, error) {
	if err := invalid(apivalidation.Validate_GetSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	rec, err := s.getSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	return rec.Session, nil
}

// StreamEvents implements v1alpha1.AgentServiceServer.
func (s *Server) StreamEvents(req *v1alpha1.StreamEventsRequest, stream grpc.ServerStreamingServer[v1alpha1.Event]) error {
	ctx := stream.Context()
	if err := invalid(apivalidation.Validate_StreamEventsRequest(ctx, createOp, nil, req, nil)); err != nil {
		return err
	}
	if req.GetSinceSeq() < 0 {
		return status.Errorf(codes.InvalidArgument, "since_seq: must not be negative, got %d", req.GetSinceSeq())
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	// Watch before the first read so that no update is missed.
	changed, stop := s.watch(sessionKey(atespace, req.GetSessionId()))
	defer stop()
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()

	since := req.GetSinceSeq()
	var created *timestamppb.Timestamp
	for {
		rec, err := s.sessions.GetSession(ctx, atespace, req.GetSessionId())
		switch {
		case errors.Is(err, store.ErrNotFound) && created == nil:
			return status.Errorf(codes.NotFound, "session %q not found", req.GetSessionId())
		case err == nil && created == nil:
			created = rec.Session.GetCreateTime()
		case errors.Is(err, store.ErrNotFound), err == nil && !proto.Equal(created, rec.Session.GetCreateTime()):
			// The session was deleted, and perhaps created again since.
			return stream.Send(&v1alpha1.Event{
				Seq:  since + 1,
				Time: timestamppb.New(s.now()),
				Type: &v1alpha1.Event_Status{Status: &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_CLOSED}},
			})
		case err != nil:
			return status.Errorf(codes.Internal, "getting session %q: %v", req.GetSessionId(), err)
		}
		for _, ev := range rec.Events {
			if ev.GetSeq() <= since {
				continue
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
			since = ev.GetSeq()
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-changed:
		case <-poll.C:
		}
	}
}

// watch returns a channel that receives when this server updates the session
// with key, and a function to stop watching.
func (s *Server) watch(key string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.watchers[key] == nil {
		s.watchers[key] = map[chan struct{}]bool{}
	}
	s.watchers[key][ch] = true
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.watchers[key], ch)
		if len(s.watchers[key]) == 0 {
			delete(s.watchers, key)
		}
		s.mu.Unlock()
	}
}

// notify wakes the StreamEvents calls following the session with key.
func (s *Server) notify(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.watchers[key] {
		select {
		case ch <- struct{}{}:
		default: // already pending
		}
	}
}

// stop cancels the turn of the session with key, if this server runs it, and
// wakes the streams following the session.
func (s *Server) stop(key string) {
	s.mu.Lock()
	if cancel, ok := s.running[key]; ok {
		cancel()
	}
	s.mu.Unlock()
	s.notify(key)
}

// Cancel implements v1alpha1.AgentServiceServer.
func (s *Server) Cancel(ctx context.Context, req *v1alpha1.CancelRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_CancelRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	// The session's turn may finish while it is being canceled; read it again
	// and retry if it does.
	for {
		rec, err := s.getSession(ctx, req.GetAtespace(), req.GetSessionId())
		if err != nil {
			return nil, err
		}
		if rec.Session.GetStatus() != v1alpha1.Status_STATUS_RUNNING {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q is not processing an input", req.GetSessionId())
		}
		finish(rec, timestamppb.New(s.now()), &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_CANCELED, Error: "canceled"})
		err = s.sessions.SaveSession(ctx, rec)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, updateError(req.GetSessionId(), err)
		}
		s.stop(sessionKey(rec.Session.GetAgent().GetAtespace(), rec.Session.GetId()))
		return &emptypb.Empty{}, nil
	}
}

// AnswerPermission implements v1alpha1.AgentServiceServer. The default agent
// runs no tools, so no session has a pending permission request.
func (s *Server) AnswerPermission(ctx context.Context, req *v1alpha1.AnswerPermissionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_AnswerPermissionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	switch req.GetDecision() {
	case v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW, v1alpha1.PermissionDecision_PERMISSION_DECISION_DENY:
	default:
		return nil, status.Error(codes.InvalidArgument, "decision: must be allow or deny")
	}
	if _, err := s.getSession(ctx, req.GetAtespace(), req.GetSessionId()); err != nil {
		return nil, err
	}
	return nil, status.Errorf(codes.NotFound, "session %q has no pending permission request %q", req.GetSessionId(), req.GetId())
}

// CompactSession implements v1alpha1.AgentServiceServer. The default agent
// does not compact yet.
func (s *Server) CompactSession(ctx context.Context, req *v1alpha1.CompactSessionRequest) (*v1alpha1.CompactionResponse, error) {
	if err := invalid(apivalidation.Validate_CompactSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	if _, err := s.getSession(ctx, req.GetAtespace(), req.GetSessionId()); err != nil {
		return nil, err
	}
	return nil, status.Error(codes.Unimplemented, "the default agent does not support compaction")
}

// DeleteSession implements v1alpha1.AgentServiceServer.
func (s *Server) DeleteSession(ctx context.Context, req *v1alpha1.DeleteSessionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_DeleteSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	var taskName string
	if rec, err := s.sessions.GetSession(ctx, atespace, req.GetSessionId()); err == nil && rec != nil {
		taskName = rec.Session.GetTaskName()
	}
	err := s.sessions.DeleteSession(ctx, atespace, req.GetSessionId())
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", req.GetSessionId())
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "deleting session %q: %v", req.GetSessionId(), err)
	}
	// Stop the session's turn, if this server runs it, and end the streams
	// following it. A turn another replica runs finds it gone when it saves.
	s.stop(sessionKey(atespace, req.GetSessionId()))
	if taskName != "" && s.tasks != nil {
		if delErr := s.tasks.DeleteTask(ctx, atespace, taskName); delErr != nil {
			slog.Warn("deleting backing task for session failed", "atespace", atespace, "session", req.GetSessionId(), "task", taskName, "error", delErr)
		}
	}
	return &emptypb.Empty{}, nil
}

// SuspendSession implements v1alpha1.AgentServiceServer.
func (s *Server) SuspendSession(ctx context.Context, req *v1alpha1.SuspendSessionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_SuspendSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	rec, err := s.getSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	if rec.Session.GetStatus() == v1alpha1.Status_STATUS_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "session %q is currently running; wait or cancel before suspending", req.GetSessionId())
	}
	taskName := rec.Session.GetTaskName()
	if taskName == "" || s.tasks == nil {
		return &emptypb.Empty{}, nil
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	if err := s.tasks.SuspendTask(ctx, atespace, taskName); err != nil {
		return nil, status.Errorf(codes.Internal, "suspending backing task %q: %v", taskName, err)
	}
	return &emptypb.Empty{}, nil
}

func (s *Server) getSession(ctx context.Context, atespace, id string) (*store.SessionRecord, error) {
	rec, err := s.sessions.GetSession(ctx, atespaceOrDefault(atespace), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
	}
	return rec, nil
}

func updateError(id string, err error) error {
	if errors.Is(err, store.ErrConflict) {
		return status.Errorf(codes.Aborted, "session %q changed while it was saved; try again", id)
	}
	return status.Errorf(codes.Internal, "saving session %q: %v", id, err)
}

func sessionKey(atespace, id string) string { return atespace + "/" + id }

// start runs a turn of the session in the background.
func (s *Server) start(atespace, id string) {
	s.startWithDepth(atespace, id, 0)
}

func (s *Server) startWithDepth(atespace, id string, depth int) {
	baseCtx := context.Background()
	if depth > 0 {
		baseCtx = context.WithValue(baseCtx, subAgentDepthKey{}, depth)
	}
	ctx, cancel := context.WithCancel(baseCtx)
	key := sessionKey(atespace, id)
	s.mu.Lock()
	s.running[key] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, key)
			delete(s.suspendAfter, key)
			s.mu.Unlock()
			cancel()
		}()
		s.process(ctx, atespace, id)
	}()
}

// process runs one model turn (or sandboxed task turn) on the input of a
// RUNNING session, publishes its events and makes the session idle. It gives
// up if the session changed in the meantime, for example because the input was
// canceled.
func (s *Server) process(ctx context.Context, atespace, id string) {
	rec, err := s.sessions.GetSession(ctx, atespace, id)
	if errors.Is(err, store.ErrNotFound) {
		return // deleted
	}
	if err != nil {
		slog.Error("reading session", "atespace", atespace, "session", id, "error", err)
		return
	}
	if rec.Session.GetStatus() != v1alpha1.Status_STATUS_RUNNING {
		return
	}
	key := sessionKey(atespace, id)
	s.mu.Lock()
	wantSuspend := s.suspendAfter[key]
	s.mu.Unlock()

	agent, resolveErr := s.agents.ResolveAgent(ctx, rec.Session.GetAgent().GetAtespace(), rec.Session.GetAgent().GetName())
	turnCtx := ctx
	var cancel context.CancelFunc
	if resolveErr == nil && agent != nil && agent.Limits.GetActiveDeadlineSeconds() > 0 {
		turnCtx, cancel = context.WithTimeout(ctx, time.Duration(agent.Limits.GetActiveDeadlineSeconds())*time.Second)
	}
	var (
		geminiRes  *geminiResult
		sandboxRes *sandboxTurnResult
		turnErr    error
	)
	switch {
	case resolveErr != nil:
		turnErr = resolveErr
	case agent != nil && agent.Resource != nil:
		sandboxRes, turnErr = s.runSandboxedTurn(turnCtx, rec, agent)
	default:
		geminiRes, turnErr = s.turnWithAgent(turnCtx, rec, agent)
	}
	if cancel != nil {
		cancel()
	}

	if ctx.Err() != nil {
		return // canceled; Cancel recorded it
	}
	now := timestamppb.New(s.now())
	if turnErr == nil {
		if sandboxRes != nil {
			turnErr = recordSandbox(rec, now, sandboxRes)
		} else {
			turnErr = record(rec, now, geminiRes)
		}
	}
	if turnErr != nil {
		st := status.Convert(turnErr)
		msg := fmt.Sprintf("%s: %s", st.Code(), st.Message())
		publish(rec, now, &v1alpha1.Event{Type: &v1alpha1.Event_Error{Error: &v1alpha1.ErrorEvent{Text: msg}}})
		finish(rec, now, &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_FAILED, Error: msg})
	}
	if err := s.sessions.SaveSession(ctx, rec); err != nil {
		// A conflict means the session changed meanwhile, for example the
		// input was canceled; not found means it was deleted. Either way, the
		// turn's result is dropped.
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			slog.Error("saving session", "atespace", atespace, "session", id, "error", err)
		}
		return
	}
	s.notify(key)

	if agent != nil && agent.Resource != nil && (agent.Resource.GetSpec().GetAutoSuspend() || wantSuspend) {
		s.maybeAutoSuspend(atespace, rec.Session.GetTaskName())
	}
}

// record adds a model turn to the session: the input and the model's steps
// to its history, and the turn's events, ending the input.
func record(rec *store.SessionRecord, now *timestamppb.Timestamp, res *geminiResult) error {
	result := rec.Session.GetLastResult()
	steps := append([]map[string]any{userInput(result.GetInput())}, res.steps...)
	history := proto.CloneOf(rec.History)
	if history == nil {
		history = &structpb.ListValue{}
	}
	var events []*v1alpha1.Event
	var output strings.Builder
	for i, step := range steps {
		v, err := structpb.NewStruct(step)
		if err != nil {
			return status.Errorf(codes.Internal, "decoding the Gemini response: %v", err)
		}
		history.Values = append(history.Values, structpb.NewStructValue(v))
		if i == 0 {
			continue // the input
		}
		switch step["type"] {
		case "thought":
			if text := stepText(step, "summary"); text != "" {
				events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_Thinking{Thinking: &v1alpha1.ThinkingEvent{Text: text}}})
			}
		case "function_call":
			toolName, _ := step["name"].(string)
			events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_ToolUse{ToolUse: &v1alpha1.ToolUseEvent{
				Tool: toolName,
				Text: formatFunctionCallSummary(step),
			}}})
		case "function_result":
			toolName, _ := step["name"].(string)
			events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_ToolResult{ToolResult: &v1alpha1.ToolResultEvent{
				Tool: toolName,
			}}})
		case "model_output":
			if text := stepText(step, "content"); text != "" {
				events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: text}}})
				output.WriteString(text)
			}
		}
	}
	rec.History = history
	for _, ev := range events {
		publish(rec, now, ev)
	}
	result.Output = output.String()
	result.Usage = res.usage
	if res.incomplete {
		finish(rec, now, &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_FAILED, Error: "the model stopped at its output token limit", Usage: res.usage})
		return nil
	}
	finish(rec, now, &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_COMPLETED, Usage: res.usage})
	return nil
}

// turnWithAgent calls the model on the session's conversation followed by its
// input, executing call_agent tool calls against authorized sub-agents when
// configured.
func (s *Server) turnWithAgent(ctx context.Context, rec *store.SessionRecord, agent *Agent) (*geminiResult, error) {
	tools := buildSubAgentTools(agent.SubAgents)
	input := append(rec.History.AsSlice(), userInput(rec.Session.GetLastResult().GetInput()))

	maxRounds := defaultMaxRounds
	if m := int(agent.Limits.GetMaxTurns()); m > 0 {
		maxRounds = m
	}

	var allSteps []map[string]any
	var totalUsage *v1alpha1.Usage

	for round := 0; round < maxRounds; round++ {
		req := &geminiRequest{
			apiKey:            agent.APIKey,
			model:             agent.Model,
			systemInstruction: agent.SystemInstruction,
			input:             input,
			generationConfig:  agent.GenerationConfig,
			tools:             tools,
		}
		res, err := s.gemini.create(ctx, req)
		if err != nil {
			return nil, err
		}
		totalUsage = addUsage(totalUsage, res.usage)
		allSteps = append(allSteps, res.steps...)

		calls := extractFunctionCalls(res.steps)
		if len(calls) == 0 || len(agent.SubAgents) == 0 {
			return &geminiResult{
				steps:      allSteps,
				incomplete: res.incomplete,
				usage:      totalUsage,
			}, nil
		}

		for _, st := range res.steps {
			input = append(input, st)
		}
		parentAtespace := rec.Session.GetAgent().GetAtespace()
		for _, call := range calls {
			fnRes := s.runSubAgentCall(ctx, parentAtespace, agent.SubAgents, call)
			allSteps = append(allSteps, fnRes)
			input = append(input, fnRes)
		}
	}
	return nil, status.Errorf(codes.ResourceExhausted, "agent exceeded max_turns (%d) during sub-agent delegation", maxRounds)
}
