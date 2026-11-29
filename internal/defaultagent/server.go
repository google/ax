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

// Package defaultagent is the built-in agent: it serves InteractionsService
// by running each interaction on a Gemini model through the Gemini
// Interactions API.
//
// The agent is a single model turn. The model's output, thought, and
// function_call steps are the interaction's steps; a function_call to a
// client tool stops the interaction with status requires_action, and the
// client answers in a new interaction. Interactions are kept in memory and are
// lost when the server restarts.
package defaultagent

import (
	"context"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Server implements v1alpha1.InteractionsServiceServer.
type Server struct {
	v1alpha1.UnimplementedInteractionsServiceServer

	agents AgentResolver
	gemini *geminiClient
	now    func() time.Time

	mu           sync.Mutex
	interactions map[interactionKey]*interaction
}

type interactionKey struct{ atespace, agent, id string }

type interaction struct {
	inputs []*v1alpha1.Step
	cancel context.CancelFunc
	// ix is guarded by Server.mu.
	ix *v1alpha1.Interaction
}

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

// NewServer returns a Server that runs the interactions of the agents that
// agents resolves.
func NewServer(agents AgentResolver, opts ...Option) *Server {
	s := &Server{
		agents:       agents,
		gemini:       &geminiClient{baseURL: DefaultBaseURL, http: http.DefaultClient},
		now:          time.Now,
		interactions: map[interactionKey]*interaction{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func atespaceOrDefault(atespace string) string {
	if atespace == "" {
		return v1alpha1.DefaultAtespace
	}
	return atespace
}

func invalid(errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
}

var createOp = operation.Operation{Type: operation.Create}

// CreateInteraction implements v1alpha1.InteractionsServiceServer.
func (s *Server) CreateInteraction(ctx context.Context, req *v1alpha1.CreateInteractionRequest) (*v1alpha1.Interaction, error) {
	if err := invalid(apivalidation.Validate_CreateInteractionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	e, runCtx, greq, err := s.start(ctx, req, req.GetBackground())
	if err != nil {
		return nil, err
	}
	if req.GetBackground() {
		go s.run(runCtx, e, greq)
		return s.snapshot(e, false), nil
	}
	s.run(runCtx, e, greq)
	return s.snapshot(e, false), nil
}

// StreamInteraction implements v1alpha1.InteractionsServiceServer. Steps are
// sent once the model turn ends, each whole as a step_start and step_stop.
func (s *Server) StreamInteraction(sreq *v1alpha1.StreamInteractionRequest, stream grpc.ServerStreamingServer[v1alpha1.InteractionEvent]) error {
	ctx := stream.Context()
	if err := invalid(apivalidation.Validate_StreamInteractionRequest(ctx, createOp, nil, sreq, nil)); err != nil {
		return err
	}
	e, runCtx, greq, err := s.start(ctx, sreq.GetRequest(), false)
	if err != nil {
		return err
	}
	var seq int
	send := func(ev *v1alpha1.InteractionEvent) error {
		seq++
		ev.EventId = strconv.Itoa(seq)
		return stream.Send(ev)
	}
	if err := send(&v1alpha1.InteractionEvent{Type: &v1alpha1.InteractionEvent_InteractionCreated{InteractionCreated: s.snapshot(e, false)}}); err != nil {
		e.cancel()
		return err
	}
	s.run(runCtx, e, greq)
	ix := s.snapshot(e, false)
	for i, step := range ix.GetSteps() {
		idx := int32(i) //nolint:gosec // a model turn has far fewer than 2^31 steps
		if err := send(&v1alpha1.InteractionEvent{Type: &v1alpha1.InteractionEvent_StepStart{StepStart: &v1alpha1.StepStart{Index: idx, Step: step}}}); err != nil {
			return err
		}
		if err := send(&v1alpha1.InteractionEvent{Type: &v1alpha1.InteractionEvent_StepStop{StepStop: &v1alpha1.StepStop{Index: idx}}}); err != nil {
			return err
		}
	}
	if ix.GetStatus() == v1alpha1.InteractionStatus_INTERACTION_STATUS_FAILED {
		return send(&v1alpha1.InteractionEvent{Type: &v1alpha1.InteractionEvent_Error{Error: ix.GetError()}})
	}
	return send(&v1alpha1.InteractionEvent{Type: &v1alpha1.InteractionEvent_InteractionCompleted{InteractionCompleted: ix}})
}

// GetInteraction implements v1alpha1.InteractionsServiceServer.
func (s *Server) GetInteraction(ctx context.Context, req *v1alpha1.GetInteractionRequest) (*v1alpha1.Interaction, error) {
	if err := invalid(apivalidation.Validate_GetInteractionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	e, err := s.lookup(req.GetAtespace(), req.GetAgent(), req.GetId())
	if err != nil {
		return nil, err
	}
	return s.snapshot(e, true), nil
}

// CancelInteraction implements v1alpha1.InteractionsServiceServer.
func (s *Server) CancelInteraction(ctx context.Context, req *v1alpha1.CancelInteractionRequest) (*v1alpha1.Interaction, error) {
	if err := invalid(apivalidation.Validate_CancelInteractionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	e, err := s.lookup(req.GetAtespace(), req.GetAgent(), req.GetId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	switch st := e.ix.GetStatus(); st {
	case v1alpha1.InteractionStatus_INTERACTION_STATUS_IN_PROGRESS, v1alpha1.InteractionStatus_INTERACTION_STATUS_REQUIRES_ACTION:
		e.ix.Status = v1alpha1.InteractionStatus_INTERACTION_STATUS_CANCELLED
		e.ix.UpdateTime = timestamppb.New(s.now())
	default:
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "interaction %q is %s; only in-progress interactions and interactions that require action can be cancelled", req.GetId(), enumString(st.Descriptor(), st.Number()))
	}
	s.mu.Unlock()
	e.cancel()
	return s.snapshot(e, true), nil
}

func (s *Server) lookup(atespace, agent, id string) (*interaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.interactions[interactionKey{atespaceOrDefault(atespace), agent, id}]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "interaction %q of agent %q not found", id, agent)
	}
	return e, nil
}

// start resolves the agent of req and records a new in-progress interaction.
// It returns the context to run the interaction in, which CancelInteraction
// cancels; unless background is set, it is also cancelled with ctx.
func (s *Server) start(ctx context.Context, req *v1alpha1.CreateInteractionRequest, background bool) (*interaction, context.Context, *geminiRequest, error) {
	atespace := atespaceOrDefault(req.GetAtespace())
	agent, err := s.agents.ResolveAgent(ctx, atespace, req.GetAgent())
	if err != nil {
		return nil, nil, nil, err
	}
	greq := &geminiRequest{
		apiKey:            agent.APIKey,
		model:             agent.Model,
		systemInstruction: joinInstructions(agent.SystemInstruction, req.GetSystemInstruction()),
		inputs:            cloneSteps(req.GetInputs()),
		tools:             req.GetTools(),
		generationConfig:  maps.Clone(agent.GenerationConfig),
		continuationToken: req.GetContinuationToken(),
	}
	if req.GetModel() != "" {
		greq.model = req.GetModel()
	}
	if gc := req.GetGenerationConfig(); gc != nil {
		obj, err := encode(gc)
		if err != nil {
			return nil, nil, nil, status.Errorf(codes.InvalidArgument, "generation_config: %v", err)
		}
		if greq.generationConfig == nil {
			greq.generationConfig = map[string]any{}
		}
		maps.Copy(greq.generationConfig, obj)
	}

	parent := ctx
	if background {
		parent = context.WithoutCancel(ctx)
	}
	runCtx, cancel := context.WithCancel(parent)
	now := timestamppb.New(s.now())
	e := &interaction{
		inputs: greq.inputs,
		cancel: cancel,
		ix: &v1alpha1.Interaction{
			Id:         uuid.NewString(),
			Atespace:   atespace,
			Agent:      req.GetAgent(),
			Model:      greq.model,
			Status:     v1alpha1.InteractionStatus_INTERACTION_STATUS_IN_PROGRESS,
			CreateTime: now,
			UpdateTime: now,
		},
	}
	s.mu.Lock()
	s.interactions[interactionKey{atespace, e.ix.Agent, e.ix.Id}] = e
	s.mu.Unlock()
	return e, runCtx, greq, nil
}

// run runs the interaction on Gemini and records how it stopped, unless it
// was cancelled in the meantime.
func (s *Server) run(ctx context.Context, e *interaction, greq *geminiRequest) {
	defer e.cancel()
	res, err := s.gemini.create(ctx, greq)

	s.mu.Lock()
	defer s.mu.Unlock()
	if e.ix.Status != v1alpha1.InteractionStatus_INTERACTION_STATUS_IN_PROGRESS {
		return
	}
	e.ix.UpdateTime = timestamppb.New(s.now())
	switch {
	case ctx.Err() != nil:
		e.ix.Status = v1alpha1.InteractionStatus_INTERACTION_STATUS_CANCELLED
	case err != nil:
		e.ix.Status = v1alpha1.InteractionStatus_INTERACTION_STATUS_FAILED
		e.ix.Error = &v1alpha1.InteractionError{Code: codes.Unavailable.String(), Message: err.Error()}
	default:
		e.ix.Status = res.status
		e.ix.Steps = res.steps
		e.ix.ContinuationToken = res.continuationToken
		e.ix.Error = res.err
	}
}

// snapshot returns a copy of the interaction, its steps preceded by its
// inputs if withInputs is set.
func (s *Server) snapshot(e *interaction, withInputs bool) *v1alpha1.Interaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := proto.CloneOf(e.ix)
	if withInputs {
		ix.Steps = append(cloneSteps(e.inputs), ix.Steps...)
	}
	return ix
}

func cloneSteps(steps []*v1alpha1.Step) []*v1alpha1.Step {
	out := make([]*v1alpha1.Step, 0, len(steps))
	for _, s := range steps {
		out = append(out, proto.CloneOf(s))
	}
	return out
}
