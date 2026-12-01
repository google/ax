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
// Runs are kept in the store and executed in the background, one model turn
// at a time: the agent does not run MCP tools yet. A turn's thought,
// model_output and function_call steps are added when it ends. A
// function_call to a client function pauses the run in
// RUN_STATE_REQUIRES_ACTION; SubmitInputSteps adds the client's steps and runs
// another turn.
//
// Because a run is its steps, a run left RUNNING by a stopped ax-server is
// resumed by Resume. Every update to a run is conditional on the version it
// read, so a run that is cancelled, or executed twice by two replicas, keeps
// a single consistent history.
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Server implements v1alpha1.AgentServiceServer.
type Server struct {
	v1alpha1.UnimplementedAgentServiceServer

	agents      AgentResolver
	runs        store.Store
	gemini      *geminiClient
	now         func() time.Time
	turnTimeout time.Duration
	// retryBackoff is the wait before the first retry of a model call that
	// failed with Unavailable; it doubles with every retry.
	retryBackoff time.Duration

	mu sync.Mutex
	// running cancels the turns this server is executing, by run key.
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
}

// DefaultTurnTimeout bounds a model turn, including its retries, so that a
// run whose model call never returns fails instead of staying RUNNING.
const DefaultTurnTimeout = 5 * time.Minute

// maxAttempts is how many times a turn calls the model when it is
// Unavailable, for example overloaded.
const maxAttempts = 5

// Option configures a Server.
type Option func(*Server)

// WithTurnTimeout sets how long a model turn may take before its run fails.
// The default is DefaultTurnTimeout.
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
// keeps its runs in runs.
func NewServer(agents AgentResolver, runs store.Store, opts ...Option) *Server {
	s := &Server{
		agents:       agents,
		runs:         runs,
		gemini:       &geminiClient{baseURL: DefaultBaseURL, http: http.DefaultClient},
		now:          time.Now,
		turnTimeout:  DefaultTurnTimeout,
		retryBackoff: 2 * time.Second,
		running:      map[string]context.CancelFunc{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Resume continues the runs that are RUNNING in the store, such as runs left
// behind by a stopped ax-server. Call it once the server starts.
func (s *Server) Resume(ctx context.Context) error {
	recs, err := s.runs.ListRuns(ctx, v1alpha1.RunState_RUN_STATE_RUNNING)
	if err != nil {
		return fmt.Errorf("listing running runs: %w", err)
	}
	for _, rec := range recs {
		s.start(rec.Run.GetAtespace(), rec.Run.GetId())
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

// CreateRun implements v1alpha1.AgentServiceServer.
func (s *Server) CreateRun(ctx context.Context, req *v1alpha1.CreateRunRequest) (*v1alpha1.Run, error) {
	if err := invalid(apivalidation.Validate_CreateRunRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	if _, err := pendingCalls(req.GetSteps()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	if err := checkLastStep(req.GetSteps()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	req = proto.CloneOf(req)
	req.Atespace = atespaceOrDefault(req.GetAtespace())
	if _, err := s.agents.ResolveAgent(ctx, req.GetAtespace(), req.GetAgent()); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	rec := &store.RunRecord{
		Request: req,
		Run: &v1alpha1.Run{
			Id:         uuid.NewString(),
			Atespace:   req.GetAtespace(),
			Agent:      req.GetAgent(),
			State:      v1alpha1.RunState_RUN_STATE_RUNNING,
			CreateTime: now,
			UpdateTime: now,
		},
	}
	if err := s.runs.CreateRun(ctx, rec); err != nil {
		return nil, status.Errorf(codes.Internal, "creating run: %v", err)
	}
	s.start(rec.Run.GetAtespace(), rec.Run.GetId())
	return view(rec.Run, 0), nil
}

// GetRun implements v1alpha1.AgentServiceServer.
func (s *Server) GetRun(ctx context.Context, req *v1alpha1.GetRunRequest) (*v1alpha1.Run, error) {
	if err := invalid(apivalidation.Validate_GetRunRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	if req.GetStepOffset() < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "step_offset: must not be negative, got %d", req.GetStepOffset())
	}
	rec, err := s.getRun(ctx, req.GetAtespace(), req.GetId())
	if err != nil {
		return nil, err
	}
	return view(rec.Run, int(req.GetStepOffset())), nil
}

// SubmitInputSteps implements v1alpha1.AgentServiceServer.
func (s *Server) SubmitInputSteps(ctx context.Context, req *v1alpha1.SubmitInputStepsRequest) (*v1alpha1.Run, error) {
	if err := invalid(apivalidation.Validate_SubmitInputStepsRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	for _, step := range req.GetSteps() {
		switch step.GetType().(type) {
		case *v1alpha1.Step_UserInput, *v1alpha1.Step_FunctionResult:
		default:
			return nil, status.Errorf(codes.InvalidArgument, "steps: a %s step cannot be submitted; only user_input and function_result can", stepType(step))
		}
	}
	rec, err := s.getRun(ctx, req.GetAtespace(), req.GetId())
	if err != nil {
		return nil, err
	}
	switch st := rec.Run.GetState(); st {
	case v1alpha1.RunState_RUN_STATE_REQUIRES_ACTION, v1alpha1.RunState_RUN_STATE_COMPLETED, v1alpha1.RunState_RUN_STATE_INCOMPLETE:
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "run %q is %s; steps can be submitted only to a run that requires action, is completed or is incomplete", req.GetId(), st)
	}
	for _, step := range req.GetSteps() {
		rec.Run.Steps = append(rec.Run.Steps, proto.CloneOf(step))
	}
	if err := checkLastStep(conversation(rec)); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "steps: %v", err)
	}
	rec.Run.State = v1alpha1.RunState_RUN_STATE_RUNNING
	rec.Run.UpdateTime = timestamppb.New(s.now())
	if err := s.runs.UpdateRun(ctx, rec); err != nil {
		return nil, updateError(req.GetId(), err)
	}
	s.start(rec.Run.GetAtespace(), rec.Run.GetId())
	return view(rec.Run, 0), nil
}

// CancelRun implements v1alpha1.AgentServiceServer.
func (s *Server) CancelRun(ctx context.Context, req *v1alpha1.CancelRunRequest) (*v1alpha1.Run, error) {
	if err := invalid(apivalidation.Validate_CancelRunRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	// The run's turn may finish while it is being cancelled; read it again
	// and retry if it does.
	for {
		rec, err := s.getRun(ctx, req.GetAtespace(), req.GetId())
		if err != nil {
			return nil, err
		}
		switch st := rec.Run.GetState(); st {
		case v1alpha1.RunState_RUN_STATE_RUNNING, v1alpha1.RunState_RUN_STATE_REQUIRES_ACTION:
		default:
			return nil, status.Errorf(codes.FailedPrecondition, "run %q is %s; only a running run or a run that requires action can be cancelled", req.GetId(), st)
		}
		rec.Run.State = v1alpha1.RunState_RUN_STATE_CANCELLED
		rec.Run.UpdateTime = timestamppb.New(s.now())
		err = s.runs.UpdateRun(ctx, rec)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, updateError(req.GetId(), err)
		}
		s.mu.Lock()
		if cancel, ok := s.running[runKey(rec.Run.GetAtespace(), rec.Run.GetId())]; ok {
			cancel()
		}
		s.mu.Unlock()
		return view(rec.Run, 0), nil
	}
}

func (s *Server) getRun(ctx context.Context, atespace, id string) (*store.RunRecord, error) {
	rec, err := s.runs.GetRun(ctx, atespaceOrDefault(atespace), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "run %q not found", id)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting run %q: %v", id, err)
	}
	return rec, nil
}

func updateError(id string, err error) error {
	if errors.Is(err, store.ErrConflict) {
		return status.Errorf(codes.Aborted, "run %q changed while it was updated; try again", id)
	}
	return status.Errorf(codes.Internal, "updating run %q: %v", id, err)
}

func runKey(atespace, id string) string { return atespace + "/" + id }

// start executes a turn of the run in the background.
func (s *Server) start(atespace, id string) {
	ctx, cancel := context.WithCancel(context.Background())
	key := runKey(atespace, id)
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

// execute runs one model turn of a RUNNING run and records its steps and the
// state it leaves the run in. It gives up if the run changed in the meantime,
// for example because it was cancelled.
func (s *Server) execute(ctx context.Context, atespace, id string) {
	rec, err := s.runs.GetRun(ctx, atespace, id)
	if err != nil {
		slog.Error("reading run", "atespace", atespace, "run", id, "error", err)
		return
	}
	if rec.Run.GetState() != v1alpha1.RunState_RUN_STATE_RUNNING {
		return
	}
	turnCtx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	res, err := s.turn(turnCtx, rec)
	cancel()
	if ctx.Err() != nil {
		return // cancelled; CancelRun recorded it
	}
	if err != nil {
		st := status.Convert(err)
		rec.Run.State = v1alpha1.RunState_RUN_STATE_FAILED
		rec.Run.Error = fmt.Sprintf("%s: %s", st.Code(), st.Message())
	} else {
		rec.Run.Steps = append(rec.Run.Steps, res.steps...)
		rec.Run.State = res.state
	}
	rec.Run.UpdateTime = timestamppb.New(s.now())
	if err := s.runs.UpdateRun(ctx, rec); err != nil && !errors.Is(err, store.ErrConflict) {
		slog.Error("saving run", "atespace", atespace, "run", id, "error", err)
	}
}

// turn calls the model on the run's conversation, retrying with backoff
// while it is Unavailable.
func (s *Server) turn(ctx context.Context, rec *store.RunRecord) (*geminiResult, error) {
	agent, err := s.agents.ResolveAgent(ctx, rec.Run.GetAtespace(), rec.Run.GetAgent())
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

// conversation returns the steps of the run's request followed by the steps
// added during the run.
func conversation(rec *store.RunRecord) []*v1alpha1.Step {
	return slices.Concat(rec.Request.GetSteps(), rec.Run.GetSteps())
}

// view returns a copy of run with the steps from offset on.
func view(run *v1alpha1.Run, offset int) *v1alpha1.Run {
	out := proto.CloneOf(run)
	out.StepCount = int32(len(out.Steps))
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

// checkLastStep reports whether steps can start a run: every function_call
// is answered, and the last step is one the client sends.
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
