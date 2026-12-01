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
// running the conversation on a Gemini model through the Gemini Interactions
// API.
//
// Executions are kept in the store and executed in the background, one model
// turn at a time: the agent does not run MCP tools yet. A turn's thought,
// model_output and function_call steps are added when it ends. A function_call
// to a client function pauses the execution in EXECUTION_STATE_REQUIRES_ACTION;
// SubmitInputs adds the client's steps and executions another turn.
//
// Because an execution is its steps, an execution left RUNNING by a stopped
// ax-server is resumed by Resume. Every update to an execution is conditional
// on the version it read, so an execution that is cancelled, or executed twice
// by two replicas, keeps a single consistent history.
package defaultagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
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
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Server implements v1alpha1.AgentServiceServer.
type Server struct {
	v1alpha1.UnimplementedAgentServiceServer

	agents      AgentResolver
	executions  store.Store
	gemini      *geminiClient
	now         func() time.Time
	turnTimeout time.Duration
	// retryBackoff is the wait before the first retry of a model call that
	// failed with Unavailable; it doubles with every retry.
	retryBackoff time.Duration

	// pollInterval is how often StreamExecution reads an execution it was not
	// notified about, which another replica may be executing.
	pollInterval time.Duration

	mu sync.Mutex
	// running cancels the turns this server is executing, by execution key.
	running map[string]context.CancelFunc
	// watchers are the StreamExecution calls following each execution, by
	// execution key; notify wakes them when this server updates the execution.
	watchers map[string]map[chan struct{}]bool
	wg       sync.WaitGroup
}

// DefaultTurnTimeout bounds a model turn, including its retries, so that a
// execution whose model call never returns fails instead of staying RUNNING.
const DefaultTurnTimeout = 5 * time.Minute

// maxAttempts is how many times a turn calls the model when it is
// Unavailable, for example overloaded.
const maxAttempts = 5

// Option configures a Server.
type Option func(*Server)

// WithTurnTimeout sets how long a model turn may take before its execution
// fails. The default is DefaultTurnTimeout.
func WithTurnTimeout(d time.Duration) Option {
	return func(s *Server) { s.turnTimeout = d }
}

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
// keeps its executions in executions.
func NewServer(agents AgentResolver, executions store.Store, opts ...Option) *Server {
	s := &Server{
		agents:       agents,
		executions:   executions,
		gemini:       &geminiClient{baseURL: DefaultBaseURL, http: http.DefaultClient},
		now:          time.Now,
		turnTimeout:  DefaultTurnTimeout,
		retryBackoff: 2 * time.Second,
		pollInterval: time.Second,
		watchers:     map[string]map[chan struct{}]bool{},
		running:      map[string]context.CancelFunc{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Resume continues the executions that are RUNNING in the store, such as
// executions left behind by a stopped ax-server. Call it once the server
// starts.
func (s *Server) Resume(ctx context.Context) error {
	recs, err := s.executions.ListExecutions(ctx, v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING)
	if err != nil {
		return fmt.Errorf("listing running executions: %w", err)
	}
	for _, rec := range recs {
		s.start(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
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

// CreateExecution implements v1alpha1.AgentServiceServer.
func (s *Server) CreateExecution(ctx context.Context, req *v1alpha1.CreateExecutionRequest) (*v1alpha1.Execution, error) {
	if err := invalid(apivalidation.Validate_CreateExecutionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	if _, err := pendingCalls(req.GetSteps()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	if err := checkLastStep(req.GetSteps()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	req = proto.CloneOf(req)
	agent := &v1alpha1.AgentRef{
		Name:     req.GetAgent().GetName(),
		Atespace: atespaceOrDefault(req.GetAgent().GetAtespace()),
	}
	req.Agent = agent
	if _, err := s.agents.ResolveAgent(ctx, agent.GetAtespace(), agent.GetName()); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	rec := &store.ExecutionRecord{
		Request: req,
		Execution: &v1alpha1.Execution{
			Id:         uuid.NewString(),
			Agent:      proto.CloneOf(agent),
			State:      v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING,
			CreateTime: now,
			UpdateTime: now,
		},
	}
	if err := s.executions.CreateExecution(ctx, rec); err != nil {
		return nil, status.Errorf(codes.Internal, "creating execution: %v", err)
	}
	s.start(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
	return view(rec.Execution, 0), nil
}

// StreamExecution implements v1alpha1.AgentServiceServer.
func (s *Server) StreamExecution(req *v1alpha1.StreamExecutionRequest, stream grpc.ServerStreamingServer[v1alpha1.Execution]) error {
	ctx := stream.Context()
	if err := invalid(apivalidation.Validate_StreamExecutionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return err
	}
	if req.GetStepOffset() < 0 {
		return status.Errorf(codes.InvalidArgument, "step_offset: must not be negative, got %d", req.GetStepOffset())
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	// Watch before the first read so that no update is missed.
	changed, stop := s.watch(executionKey(atespace, req.GetId()))
	defer stop()
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()

	sent := int(req.GetStepOffset())
	var last *v1alpha1.Execution
	for {
		rec, err := s.getExecution(ctx, atespace, req.GetId())
		if err != nil {
			return err
		}
		execution := view(rec.Execution, sent)
		if last == nil || len(execution.GetSteps()) > 0 || execution.GetState() != last.GetState() {
			if err := stream.Send(execution); err != nil {
				return err
			}
			sent = max(sent, int(execution.GetLastStepIndex())+1)
			last = execution
		}
		if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING {
			return nil
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-changed:
		case <-poll.C:
		}
	}
}

// watch returns a channel that receives when this server updates the execution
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

// notify wakes the StreamExecution calls following the execution with key.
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

// SubmitInputs implements v1alpha1.AgentServiceServer.
func (s *Server) SubmitInputs(ctx context.Context, req *v1alpha1.SubmitInputsRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_SubmitInputsRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	for _, step := range req.GetSteps() {
		switch step.GetType().(type) {
		case *v1alpha1.Step_UserInput, *v1alpha1.Step_FunctionResult:
		default:
			return nil, status.Errorf(codes.InvalidArgument, "steps: a %s step cannot be submitted; only user_input and function_result can", stepType(step))
		}
	}
	rec, err := s.getExecution(ctx, req.GetAtespace(), req.GetId())
	if err != nil {
		return nil, err
	}
	switch st := rec.Execution.GetState(); st {
	case v1alpha1.ExecutionState_EXECUTION_STATE_REQUIRES_ACTION, v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED, v1alpha1.ExecutionState_EXECUTION_STATE_INCOMPLETE:
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "execution %q is %s; steps can be submitted only to an execution that requires action, is completed or is incomplete", req.GetId(), st)
	}
	for _, step := range req.GetSteps() {
		rec.Execution.Steps = append(rec.Execution.Steps, proto.CloneOf(step))
	}
	if err := checkLastStep(conversation(rec)); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	rec.Execution.State = v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING
	rec.Execution.UpdateTime = timestamppb.New(s.now())
	if err := s.executions.UpdateExecution(ctx, rec); err != nil {
		return nil, updateError(req.GetId(), err)
	}
	s.notify(executionKey(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId()))
	s.start(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
	return &emptypb.Empty{}, nil
}

// CancelExecution implements v1alpha1.AgentServiceServer.
func (s *Server) CancelExecution(ctx context.Context, req *v1alpha1.CancelExecutionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_CancelExecutionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	// The execution's turn may finish while it is being cancelled; read it
	// again and retry if it does.
	for {
		rec, err := s.getExecution(ctx, req.GetAtespace(), req.GetId())
		if err != nil {
			return nil, err
		}
		switch st := rec.Execution.GetState(); st {
		case v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING, v1alpha1.ExecutionState_EXECUTION_STATE_REQUIRES_ACTION:
		default:
			return nil, status.Errorf(codes.FailedPrecondition, "execution %q is %s; only a running execution or an execution that requires action can be cancelled", req.GetId(), st)
		}
		rec.Execution.State = v1alpha1.ExecutionState_EXECUTION_STATE_CANCELLED
		rec.Execution.UpdateTime = timestamppb.New(s.now())
		err = s.executions.UpdateExecution(ctx, rec)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, updateError(req.GetId(), err)
		}
		key := executionKey(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
		s.mu.Lock()
		if cancel, ok := s.running[key]; ok {
			cancel()
		}
		s.mu.Unlock()
		s.notify(key)
		return &emptypb.Empty{}, nil
	}
}

// DeleteExecution implements v1alpha1.AgentServiceServer.
func (s *Server) DeleteExecution(ctx context.Context, req *v1alpha1.DeleteExecutionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_DeleteExecutionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	err := s.executions.DeleteExecution(ctx, atespace, req.GetId())
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "execution %q not found", req.GetId())
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "deleting execution %q: %v", req.GetId(), err)
	}
	// Stop the execution's turn, if this server runs it, and end the streams
	// following it. A turn another replica runs finds it gone when it saves.
	key := executionKey(atespace, req.GetId())
	s.mu.Lock()
	if cancel, ok := s.running[key]; ok {
		cancel()
	}
	s.mu.Unlock()
	s.notify(key)
	return &emptypb.Empty{}, nil
}

func (s *Server) getExecution(ctx context.Context, atespace, id string) (*store.ExecutionRecord, error) {
	rec, err := s.executions.GetExecution(ctx, atespaceOrDefault(atespace), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "execution %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting execution %q: %v", id, err)
	}
	return rec, nil
}

func updateError(id string, err error) error {
	if errors.Is(err, store.ErrConflict) {
		return status.Errorf(codes.Aborted, "execution %q changed while it was updated; try again", id)
	}
	return status.Errorf(codes.Internal, "updating execution %q: %v", id, err)
}

func executionKey(atespace, id string) string { return atespace + "/" + id }

// start executes a turn of the execution in the background.
func (s *Server) start(atespace, id string) {
	ctx, cancel := context.WithCancel(context.Background())
	key := executionKey(atespace, id)
	s.mu.Lock()
	s.running[key] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, key)
			s.mu.Unlock()
			cancel()
		}()
		s.execute(ctx, atespace, id)
	}()
}

// execute runs one model turn of a RUNNING execution and records its steps and
// the state it leaves the execution in. It gives up if the execution changed in
// the meantime, for example because it was cancelled.
func (s *Server) execute(ctx context.Context, atespace, id string) {
	rec, err := s.executions.GetExecution(ctx, atespace, id)
	if errors.Is(err, store.ErrNotFound) {
		return // deleted
	}
	if err != nil {
		slog.Error("reading execution", "atespace", atespace, "execution", id, "error", err)
		return
	}
	if rec.Execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING {
		return
	}
	turnCtx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	res, err := s.turn(turnCtx, rec)
	cancel()
	if ctx.Err() != nil {
		return // cancelled; CancelExecution recorded it
	}
	if err != nil {
		st := status.Convert(err)
		rec.Execution.State = v1alpha1.ExecutionState_EXECUTION_STATE_FAILED
		rec.Execution.Error = fmt.Sprintf("%s: %s", st.Code(), st.Message())
	} else {
		rec.Execution.Steps = append(rec.Execution.Steps, res.steps...)
		rec.Execution.State = res.state
	}
	rec.Execution.UpdateTime = timestamppb.New(s.now())
	if err := s.executions.UpdateExecution(ctx, rec); err != nil {
		// A conflict means the execution changed meanwhile, for example was
		// cancelled; not found means it was deleted. Either way, the turn's
		// result is dropped.
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			slog.Error("saving execution", "atespace", atespace, "execution", id, "error", err)
		}
		return
	}
	s.notify(executionKey(atespace, id))
}

// turn calls the model on the execution's conversation, retrying with backoff
// while it is Unavailable.
func (s *Server) turn(ctx context.Context, rec *store.ExecutionRecord) (*geminiResult, error) {
	agent, err := s.agents.ResolveAgent(ctx, rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetAgent().GetName())
	if err != nil {
		return nil, err
	}
	req := &geminiRequest{
		apiKey:            agent.APIKey,
		model:             agent.Model,
		systemInstruction: agent.SystemInstruction,
		steps:             conversation(rec),
		functions:         rec.Request.GetFunctions(),
		generationConfig:  agent.GenerationConfig,
	}
	backoff := s.retryBackoff
	for attempt := 1; ; attempt++ {
		res, err := s.gemini.create(ctx, req)
		if status.Code(err) != codes.Unavailable || attempt == maxAttempts {
			return res, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// conversation returns the steps of the execution's request followed by the
// steps added during the execution.
func conversation(rec *store.ExecutionRecord) []*v1alpha1.Step {
	return slices.Concat(rec.Request.GetSteps(), rec.Execution.GetSteps())
}

// view returns a copy of execution with the steps from offset on.
func view(execution *v1alpha1.Execution, offset int) *v1alpha1.Execution {
	out := proto.CloneOf(execution)
	out.LastStepIndex = int32(len(out.Steps)) - 1
	out.Steps = out.Steps[min(offset, len(out.Steps)):]
	return out
}

// pendingCalls returns the IDs of the function_call steps that no
// function_result answers.
func pendingCalls(steps []*v1alpha1.Step) (map[string]bool, error) {
	pending := map[string]bool{}
	for _, step := range steps {
		switch t := step.GetType().(type) {
		case nil:
			return nil, errors.New("a step has no type")
		case *v1alpha1.Step_FunctionCall:
			pending[t.FunctionCall.GetId()] = true
		case *v1alpha1.Step_FunctionResult:
			id := t.FunctionResult.GetCallId()
			if !pending[id] {
				return nil, fmt.Errorf("function_result %q answers no function_call", id)
			}
			delete(pending, id)
		}
	}
	return pending, nil
}

// checkLastStep reports whether steps can start an execution: every
// function_call is answered, and the last step is one the client sends.
func checkLastStep(steps []*v1alpha1.Step) error {
	pending, err := pendingCalls(steps)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("function_call %q has no function_result", slices.Sorted(maps.Keys(pending))[0])
	}
	switch last := steps[len(steps)-1]; last.GetType().(type) {
	case *v1alpha1.Step_UserInput, *v1alpha1.Step_FunctionResult:
		return nil
	default:
		return fmt.Errorf("the last step is %s; it must be user_input or function_result", stepType(last))
	}
}

// stepType returns the name of the step's type, such as "user_input".
func stepType(s *v1alpha1.Step) string {
	m := s.ProtoReflect()
	if fd := m.WhichOneof(m.Descriptor().Oneofs().ByName(typeKey)); fd != nil {
		return string(fd.Name())
	}
	return "unset"
}
