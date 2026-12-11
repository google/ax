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

// Package defaultagent is a minimal synchronous AgentService implementation
// backed by the default Gemini model over the Interactions API (store=false).
//
// TODO: Run the default agent in a Task instead of in-process inside ax-server.
package defaultagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/genai"
	ix "google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
	"google.golang.org/genai/interactions/retry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const geminiAPIVersion = "v1beta"

// Server implements v1alpha1.AgentServiceServer inline inside Send using a
// single pinned GenAI client and session storage. Cancel, AnswerPermission, and
// CompactSession stay unimplemented via UnimplementedAgentServiceServer.
type Server struct {
	v1alpha1.UnimplementedAgentServiceServer

	sessions     store.Store
	gemini       *genai.Client
	apiKey       func(ctx context.Context, atespace string) (string, error)
	pollInterval time.Duration
}

// NewServer constructs a Server backed by sessions and a pinned GenAI client.
func NewServer(sessions store.Store) (*Server, error) {
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		// Satisfies NewClient; Send sets x-goog-api-key per turn from the
		// session atespace's Secret.
		APIKey:      "per-request",
		HTTPOptions: genai.HTTPOptions{APIVersion: geminiAPIVersion},
	})
	if err != nil {
		return nil, fmt.Errorf("creating Gemini client: %w", err)
	}
	return &Server{
		sessions: sessions,
		gemini:   client,
		apiKey: func(ctx context.Context, atespace string) (string, error) {
			return model.GetKubernetesSecret(ctx, atespace, model.DefaultSecretName, model.DefaultSecretKey)
		},
		pollInterval: time.Second,
	}, nil
}

// CreateSession implements v1alpha1.AgentServiceServer.
func (s *Server) CreateSession(ctx context.Context, req *v1alpha1.CreateSessionRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		id = uuid.NewString()
	} else if err := uuid.Validate(id); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "session_id: must be a UUID, got %q", id)
	}
	now := timestamppb.Now()
	rec := &store.SessionRecord{Session: &v1alpha1.Session{
		Id:         id,
		Atespace:   atespaceOrDefault(req.GetAtespace()),
		State:      v1alpha1.SessionState_SESSION_STATE_IDLE,
		CreateTime: now,
		UpdateTime: now,
	}}
	err := s.sessions.CreateSession(ctx, rec, nil, nil)
	if errors.Is(err, store.ErrConflict) {
		return nil, status.Errorf(codes.AlreadyExists, "session %q already exists", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "creating session %q: %v", id, err)
	}
	return rec.Session, nil
}

// Send implements v1alpha1.AgentServiceServer synchronously, saving the turn's
// events and updated history once Gemini returns.
func (s *Server) Send(ctx context.Context, req *v1alpha1.SendRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	input := req.GetInput().GetText()
	if strings.TrimSpace(input) == "" {
		return nil, status.Error(codes.InvalidArgument, "input.text: must not be blank")
	}
	atespace := atespaceOrDefault(req.GetAtespace())

	rec, err := s.sessions.GetSession(ctx, atespace, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
	}
	var history []ix.Step
	raw, err := s.sessions.GetSessionState(ctx, atespace, id)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "reading session state: %v", err)
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &history); err != nil {
			return nil, status.Errorf(codes.Internal, "decoding session state: %v", err)
		}
	}
	key, err := s.apiKey(ctx, atespace)
	if err != nil || key == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "reading API key %s/%s: %v", model.DefaultSecretName, model.DefaultSecretKey, err)
	}

	startTime := timestamppb.Now()
	turnInput := append(history, ix.NewStep(ix.UserInputStep{
		Content: []ix.Content{ix.NewContent(ix.TextContent{Text: input})},
	}))
	storeRemote := false
	in := ix.NewInteractionsInput(turnInput)
	resp, err := s.gemini.Interactions.Create(
		ctx,
		operations.CreateInteractionRequest{
			Body: operations.NewCreateInteractionRequestBody(ix.CreateModelInteraction{
				Model: ix.Model(model.DefaultModel),
				Input: &in,
				Store: &storeRemote,
			}),
		},
		operations.WithSetHeaders(map[string]string{"x-goog-api-key": key}),
		operations.WithRetries(retry.Config{Strategy: "none"}),
	)
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}

	endTime := timestamppb.Now()
	events := stamp(startTime,
		stateEvent(&v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_RUNNING}),
		&v1alpha1.Event{Type: &v1alpha1.Event_Input{Input: &v1alpha1.InputEvent{Text: input}}},
	)
	outEvents, nextState, turnErr := turnOutcome(turnInput, resp, err)
	if turnErr != nil {
		msg := turnErr.Error()
		outEvents = []*v1alpha1.Event{
			{Type: &v1alpha1.Event_Error{Error: &v1alpha1.ErrorEvent{Text: msg}}},
			stateEvent(&v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_IDLE, Error: msg}),
		}
		nextState = nil
	}
	events = append(events, stamp(endTime, outEvents...)...)

	rec.Session.State = v1alpha1.SessionState_SESSION_STATE_IDLE
	rec.Session.UpdateTime = endTime
	err = s.sessions.UpdateSession(ctx, rec, events, nextState)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q was deleted", id)
	}
	if errors.Is(err, store.ErrConflict) {
		return nil, status.Errorf(codes.Aborted, "session %q changed while it was saved; try again", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "saving session %q: %v", id, err)
	}
	return rec.Session, nil
}

// GetSession implements v1alpha1.AgentServiceServer.
func (s *Server) GetSession(ctx context.Context, req *v1alpha1.GetSessionRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	rec, err := s.sessions.GetSession(ctx, atespaceOrDefault(req.GetAtespace()), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
	}
	return rec.Session, nil
}

// StreamEvents implements v1alpha1.AgentServiceServer.
func (s *Server) StreamEvents(req *v1alpha1.StreamEventsRequest, stream grpc.ServerStreamingServer[v1alpha1.Event]) error {
	ctx := stream.Context()
	id := req.GetSessionId()
	if id == "" {
		return status.Error(codes.InvalidArgument, "session_id: required")
	}
	since := req.GetSinceSeq()
	if since < 0 {
		return status.Errorf(codes.InvalidArgument, "since_seq: must not be negative, got %d", since)
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()

	var created *timestamppb.Timestamp
	for {
		rec, err := s.sessions.GetSession(ctx, atespace, id)
		switch {
		case errors.Is(err, store.ErrNotFound) && created == nil:
			return status.Errorf(codes.NotFound, "session %q not found", id)
		case err == nil && created == nil:
			created = rec.Session.GetCreateTime()
		case errors.Is(err, store.ErrNotFound), err == nil && !proto.Equal(created, rec.Session.GetCreateTime()):
			ev := stateEvent(&v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_CLOSED})
			ev.Seq, ev.Time = since+1, timestamppb.Now()
			return stream.Send(ev)
		case err != nil:
			return status.Errorf(codes.Internal, "getting session %q: %v", id, err)
		}
		if rec.LastSeq > since {
			events, err := s.sessions.ListSessionEvents(ctx, atespace, id, since)
			if err != nil {
				return status.Errorf(codes.Internal, "reading session events for %q: %v", id, err)
			}
			for _, ev := range events {
				if err := stream.Send(ev); err != nil {
					return err
				}
				since = ev.GetSeq()
			}
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-poll.C:
		}
	}
}

// DeleteSession implements v1alpha1.AgentServiceServer.
func (s *Server) DeleteSession(ctx context.Context, req *v1alpha1.DeleteSessionRequest) (*emptypb.Empty, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	err := s.sessions.DeleteSession(ctx, atespaceOrDefault(req.GetAtespace()), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "deleting session %q: %v", id, err)
	}
	return &emptypb.Empty{}, nil
}

func turnOutcome(turnInput []ix.Step, resp *operations.CreateInteractionResponse, err error) ([]*v1alpha1.Event, []byte, error) {
	if err != nil {
		return nil, nil, fmt.Errorf("gemini: %w", err)
	}
	gi := resp.Interaction
	if gi == nil {
		return nil, nil, errors.New("gemini: empty interaction")
	}
	if gi.Status != ix.InteractionStatusCompleted {
		return nil, nil, fmt.Errorf("gemini: interaction stopped with status %q", gi.Status)
	}
	state, err := json.Marshal(append(turnInput, gi.Steps...))
	if err != nil {
		return nil, nil, fmt.Errorf("encoding session history: %w", err)
	}
	var events []*v1alpha1.Event
	for _, step := range gi.Steps {
		var b strings.Builder
		switch step.Type {
		case ix.StepTypeThought:
			for _, p := range step.ThoughtStep.GetSummary() {
				if p.TextContent != nil {
					b.WriteString(p.TextContent.Text)
				}
			}
			if b.Len() > 0 {
				events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_Thinking{Thinking: &v1alpha1.ThinkingEvent{Text: b.String()}}})
			}
		case ix.StepTypeModelOutput:
			for _, p := range step.ModelOutputStep.GetContent() {
				if p.TextContent != nil {
					b.WriteString(p.TextContent.Text)
				}
			}
			if b.Len() > 0 {
				events = append(events, &v1alpha1.Event{Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: b.String()}}})
			}
		}
	}
	var usage *v1alpha1.Usage
	if u := gi.Usage; u != nil {
		usage = &v1alpha1.Usage{
			InputTokens:  int64Val(u.TotalInputTokens),
			OutputTokens: int64Val(u.TotalOutputTokens),
			CachedTokens: int64Val(u.TotalCachedTokens),
			TotalTokens:  int64Val(u.TotalTokens),
		}
	}
	return append(events, stateEvent(&v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_IDLE, Usage: usage})), state, nil
}

func atespaceOrDefault(atespace string) string {
	if atespace == "" {
		return v1alpha1.DefaultAtespace
	}
	return atespace
}

func stateEvent(ev *v1alpha1.SessionStateEvent) *v1alpha1.Event {
	return &v1alpha1.Event{Type: &v1alpha1.Event_State{State: ev}}
}

func stamp(now *timestamppb.Timestamp, events ...*v1alpha1.Event) []*v1alpha1.Event {
	for _, ev := range events {
		ev.Time = now
	}
	return events
}

func int64Val(p *int) int64 {
	if p == nil {
		return 0
	}
	return int64(*p)
}
