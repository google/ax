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

// Package defaultagent serves ax.v1alpha1.AgentService by running uniharness in
// a per-session AX Task (session-<uuid>).
package defaultagent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/lock"
	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	gmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// uniharnessBinary is the ax-server binary path inside Dockerfile.uniharness.
	uniharnessBinary = "/usr/local/bin/ax-server"
	// sessionTaskPrefix prefixes every per-session Task name.
	sessionTaskPrefix = "session-"
	// defaultAgentName is the harness used when CreateSessionRequest.agent is empty.
	defaultAgentName = "agy"
	// defaultStartupTimeout bounds how long SendEvents waits for uniharness inside a
	// newly resumed Task to begin accepting AgentService RPCs.
	defaultStartupTimeout = 15 * time.Second
	// defaultEventPollInterval is how often StreamEvents polls the store for
	// updates written by another ax-server replica.
	defaultEventPollInterval = time.Second
)

type agentProfile struct {
	name        string
	envVar      string
	gatewayName string
	hostname    string
	header      string
	prefix      string
	secretName  string
	secretKey   string
}

var supportedAgents = map[string]agentProfile{
	"agy": {
		name:        "agy",
		envVar:      "GEMINI_API_KEY",
		gatewayName: "uniharness-gemini",
		hostname:    "generativelanguage.googleapis.com",
		header:      "x-goog-api-key",
		secretName:  model.DefaultSecretName,
		secretKey:   model.DefaultSecretKey,
	},
	"claude": {
		name:        "claude",
		envVar:      "ANTHROPIC_API_KEY",
		gatewayName: "uniharness-anthropic",
		hostname:    "api.anthropic.com",
		header:      "x-api-key",
		secretName:  "anthropic-api-secret",
		secretKey:   "ANTHROPIC_API_KEY",
	},
	"codex": {
		name:        "codex",
		envVar:      "OPENAI_API_KEY",
		gatewayName: "uniharness-openai",
		hostname:    "api.openai.com",
		header:      "Authorization",
		prefix:      "Bearer ",
		secretName:  "openai-api-secret",
		secretKey:   "OPENAI_API_KEY",
	},
}

// TaskLifecycle is the subset of ax-server's Task and Gateway RPCs that
// UniharnessServer uses to create, resume, suspend, and delete per-session Tasks.
type TaskLifecycle interface {
	GetTask(ctx context.Context, req *v1alpha1.GetTaskRequest) (*v1alpha1.Task, error)
	CreateTask(ctx context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error)
	ResumeTask(ctx context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error)
	SuspendTask(ctx context.Context, req *v1alpha1.SuspendTaskRequest) (*v1alpha1.Task, error)
	DeleteTask(ctx context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error)
	GetGateway(ctx context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error)
	CreateGateway(ctx context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error)
}

// ActorDialer opens an AgentServiceClient routed to a session's Task actor.
type ActorDialer func(ctx context.Context, atespace, taskName string) (client v1alpha1.AgentServiceClient, closeFn func(), err error)

// UniharnessOptions configures a UniharnessServer.
type UniharnessOptions struct {
	// Locker serializes session transitions across ax-server replicas.
	Locker lock.Locker
	// Image is the digest-pinned container image containing uniharness
	// (Dockerfile.uniharness).
	Image string
	// RouterURL is the atenet-router base URL (for example
	// https://atenet-router.ate-system.svc.cluster.local:443). Ignored when
	// DialActor is set.
	RouterURL string
	// RouterTLS is the TLS configuration used when RouterURL is https://.
	RouterTLS *tls.Config
	// DialActor overrides how UniharnessServer connects to a session's Task
	// actor (used in unit tests).
	DialActor ActorDialer
	// StartupTimeout bounds how long SendEvents waits for uniharness inside a resumed
	// Task to accept its first RPC.
	StartupTimeout time.Duration
	// PollInterval overrides how often StreamEvents polls the store.
	PollInterval time.Duration
}

// UniharnessServer serves ax.v1alpha1.AgentService by running uniharness in a
// per-session AX Task (session-<uuid>). It owns the session and Task lifecycle:
// creating the Task, resuming it on input, persisting streamed events,
// suspending it when the session goes idle, deleting it on DeleteSession, and
// recovering active sessions after an ax-server restart.
type UniharnessServer struct {
	v1alpha1.UnimplementedAgentServiceServer

	store          store.Store
	locker         lock.Locker
	tasks          TaskLifecycle
	image          string
	dial           ActorDialer
	startupTimeout time.Duration
	pollInterval   time.Duration

	mu          sync.Mutex
	watchers    map[string]*watcher
	subscribers map[string]map[chan struct{}]struct{}
	wg          sync.WaitGroup
}

// SessionTaskName returns the Task name for sessionID. Because sessionID is a
// canonical UUID, the result is always a valid 44-character RFC 1123 label.
func SessionTaskName(sessionID string) string {
	return sessionTaskPrefix + strings.ToLower(sessionID)
}

// NewUniharnessServer constructs a UniharnessServer backed by s and tasks.
func NewUniharnessServer(s store.Store, tasks TaskLifecycle, opts UniharnessOptions) *UniharnessServer {
	if opts.Locker == nil {
		opts.Locker = lock.NewMemoryLocker()
	}
	dial := opts.DialActor
	if dial == nil {
		dial = newRouterDialer(opts.RouterURL, opts.RouterTLS)
	}
	startupTimeout := opts.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultStartupTimeout
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultEventPollInterval
	}
	return &UniharnessServer{
		store:          s,
		locker:         opts.Locker,
		tasks:          tasks,
		image:          opts.Image,
		dial:           dial,
		startupTimeout: startupTimeout,
		pollInterval:   pollInterval,
		watchers:       make(map[string]*watcher),
		subscribers:    make(map[string]map[chan struct{}]struct{}),
	}
}

// Close cancels all background session watchers and waits for them to exit.
func (s *UniharnessServer) Close() {
	s.mu.Lock()
	for k, w := range s.watchers {
		w.cancel()
		delete(s.watchers, k)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// Recover scans existing session Tasks after an ax-server restart, re-attaching
// event watchers to sessions left RUNNING and suspending idle sessions whose
// Tasks are still running.
func (s *UniharnessServer) Recover(ctx context.Context) error {
	tasks, err := s.store.ListTasks(ctx, "*", 0, 0)
	if err != nil {
		return fmt.Errorf("listing tasks for session recovery: %w", err)
	}
	for _, t := range tasks {
		name := t.GetMetadata().GetName()
		if !strings.HasPrefix(name, sessionTaskPrefix) {
			continue
		}
		sessionID := strings.TrimPrefix(name, sessionTaskPrefix)
		if err := uuid.Validate(sessionID); err != nil {
			continue
		}
		atespace := atespaceOrDefault(t.GetMetadata().GetAtespace())
		if err := s.recoverSession(ctx, atespace, sessionID); err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Warn("recovering session", "session", sessionID, "error", err)
		}
	}
	return ctx.Err()
}

func (s *UniharnessServer) recoverSession(ctx context.Context, space, id string) error {
	unlock, err := s.locker.Lock(ctx, "Session", space, id)
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := s.store.GetSession(ctx, space, id)
	if err != nil {
		return err
	}
	switch rec.Session.GetState() {
	case v1alpha1.SessionState_SESSION_STATE_RUNNING:
		state, err := s.loadState(ctx, rec)
		if err != nil {
			return err
		}
		s.startWatcher(rec, state, nil)
	case v1alpha1.SessionState_SESSION_STATE_IDLE:
		// The task store intentionally omits actor state.
		task, err := s.tasks.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: space, Name: SessionTaskName(id)})
		if err != nil {
			return err
		}
		if task.GetStatus().GetState() == v1alpha1.TaskState_TASK_STATE_RUNNING {
			s.suspendTask(space, id)
		}
	}
	return nil
}

func newRouterDialer(routerURL string, tlsCfg *tls.Config) ActorDialer {
	useTLS := strings.HasPrefix(routerURL, "https://")
	target := strings.TrimPrefix(strings.TrimPrefix(routerURL, "https://"), "http://")
	return func(_ context.Context, atespace, taskName string) (v1alpha1.AgentServiceClient, func(), error) {
		if target == "" {
			return nil, nil, status.Error(codes.FailedPrecondition, "router URL is not configured")
		}
		creds := insecure.NewCredentials()
		if useTLS {
			if tlsCfg != nil {
				creds = credentials.NewTLS(tlsCfg.Clone())
			} else {
				creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
			}
		}
		targetActor := atespace + "/" + taskName
		conn, err := grpc.NewClient(target,
			grpc.WithTransportCredentials(creds),
			grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				ctx = gmetadata.AppendToOutgoingContext(ctx, "ate-target-actor", targetActor)
				return invoker(ctx, method, req, reply, cc, opts...)
			}),
			grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				ctx = gmetadata.AppendToOutgoingContext(ctx, "ate-target-actor", targetActor)
				return streamer(ctx, desc, cc, method, opts...)
			}),
		)
		if err != nil {
			return nil, nil, status.Errorf(codes.Unavailable, "dialing actor %s: %v", targetActor, err)
		}
		return v1alpha1.NewAgentServiceClient(conn), func() { _ = conn.Close() }, nil
	}
}

func atespaceOrDefault(atespace string) string {
	if atespace == "" {
		return v1alpha1.DefaultAtespace
	}
	return atespace
}

func sessionKey(atespace, id string) string {
	return atespaceOrDefault(atespace) + "/" + id
}

// CreateSession implements v1alpha1.AgentServiceServer. It creates the session
// record and its backing Task (in Suspended state until the first SendEvents).
func (s *UniharnessServer) CreateSession(ctx context.Context, req *v1alpha1.CreateSessionRequest) (*v1alpha1.Session, error) {
	if s.image == "" {
		return nil, status.Error(codes.FailedPrecondition, "uniharness image is not configured")
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	if errs := apivalidation.ValidateCreateSessionRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	if err := session.ValidateModel(req.GetModel()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	agentName := req.GetAgent()
	if agentName == "" {
		agentName = defaultAgentName
	}
	profile, ok := supportedAgents[agentName]
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "agent: unsupported agent %q (want agy, claude, or codex)", agentName)
	}
	id := req.GetSessionId()
	if id == "" {
		id = uuid.NewString()
	} else if err := uuid.Validate(id); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "session_id: must be a UUID, got %q", id)
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	now := timestamppb.Now()
	rec := &store.SessionRecord{Session: &v1alpha1.Session{
		Id:         id,
		Atespace:   atespace,
		State:      v1alpha1.SessionState_SESSION_STATE_IDLE,
		CreateTime: now,
		UpdateTime: now,
	}}
	state, err := json.Marshal(harnessState{Model: req.GetModel()})
	if err != nil {
		return nil, err
	}
	if err := s.store.CreateSession(ctx, rec, nil, state); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, status.Errorf(codes.AlreadyExists, "session %q already exists", id)
		}
		return nil, status.Errorf(codes.Internal, "creating session: %v", err)
	}

	taskName := SessionTaskName(id)
	cmd := []string{
		uniharnessBinary,
		"uniharness",
		"-addr", metadata.DefaultAgentServiceAddr,
		"-agent", profile.name,
		"-config-dir", "/workspace/.uniharness",
		"-workdir", "/workspace",
	}
	var gwRef *v1alpha1.GatewayRef
	if req.GetGateway() != nil {
		gwRef = req.GetGateway()
	} else {
		if err := s.ensureDefaultGateway(ctx, atespace, profile); err != nil {
			_ = s.store.DeleteSession(context.WithoutCancel(ctx), atespace, id)
			return nil, err
		}
		gwRef = &v1alpha1.GatewayRef{Name: profile.gatewayName}
	}
	task := &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     taskName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.TaskSpec{
			Profile:  &v1alpha1.Profile{Image: s.image, Resources: req.SessionResources()},
			Commands: cmd,
			Gateway:  gwRef,
			Env: []*v1alpha1.EnvVar{
				// The egress Gateway replaces the API key header with the real
				// Secret outside the sandbox; the placeholder enables API-key
				// auth in the harness without exposing credentials inside the
				// sandbox.
				{Name: profile.envVar, Value: "placeholder"},
			},
			SessionId: id,
		},
	}
	if _, err := s.tasks.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: task}); err != nil {
		_ = s.store.DeleteSession(context.WithoutCancel(ctx), atespace, id)
		return nil, fmt.Errorf("creating task for session %s: %w", id, err)
	}
	return rec.Session, nil
}

func (s *UniharnessServer) ensureDefaultGateway(ctx context.Context, atespace string, profile agentProfile) error {
	_, err := s.tasks.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: profile.gatewayName})
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.NotFound {
		return err
	}
	gw := &v1alpha1.Gateway{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindGateway,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     profile.gatewayName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{profile.hostname},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{
								{
									Header:        profile.header,
									Prefix:        profile.prefix,
									CredentialUri: fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", atespace, profile.secretName, profile.secretKey),
								},
							},
						},
					},
				},
			},
		},
	}
	if _, err := s.tasks.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{Gateway: gw}); err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("creating default uniharness gateway: %w", err)
	}
	return nil
}

// SendEvents implements v1alpha1.AgentServiceServer. It resumes the session's
// Task, forwards the input to uniharness, and streams events into the store
// until the session goes idle (at which point the Task is scheduled for
// suspension).
func (s *UniharnessServer) SendEvents(ctx context.Context, req *v1alpha1.SendEventsRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	input := req.GetInput().GetText()
	if err := session.ValidateInput(input); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var result *v1alpha1.Session
	_, err := s.run(ctx, atespaceOrDefault(req.GetAtespace()), id, false, func(client v1alpha1.AgentServiceClient, seq int64) error {
		var err error
		result, err = client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
			SessionId:      id,
			Event:          &v1alpha1.SendEventsRequest_Input{Input: req.GetInput()},
			PermissionMode: req.GetPermissionMode(),
		})
		if err == nil {
			result.LastSeq = seq
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetSession implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) GetSession(ctx context.Context, req *v1alpha1.GetSessionRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	rec, err := s.store.GetSession(ctx, atespace, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting session: %v", err)
	}
	if rec.Session.GetState() == v1alpha1.SessionState_SESSION_STATE_RUNNING {
		if client, closeFn, err := s.dial(ctx, atespace, SessionTaskName(id)); err == nil {
			live, liveErr := client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: id})
			closeFn()
			if liveErr == nil {
				// Only the store can publish IDLE, after suspension and event persistence.
				live.State = rec.Session.State
				live.LastSeq = rec.LastSeq
				return live, nil
			}
		}
	}
	rec.Session.LastSeq = rec.LastSeq
	return rec.Session, nil
}

// StreamEvents implements v1alpha1.AgentServiceServer. It replays persisted
// events from the store and follows new events until SESSION_STATE_CLOSED.
func (s *UniharnessServer) StreamEvents(req *v1alpha1.StreamEventsRequest, stream grpc.ServerStreamingServer[v1alpha1.Event]) error {
	id := req.GetSessionId()
	if id == "" {
		return status.Error(codes.InvalidArgument, "session_id: required")
	}
	if req.GetSinceSeq() < 0 {
		return status.Error(codes.InvalidArgument, "since_seq: must be non-negative")
	}
	ctx := stream.Context()
	atespace := atespaceOrDefault(req.GetAtespace())
	if _, err := s.store.GetSession(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return status.Errorf(codes.Internal, "getting session: %v", err)
	}

	ch, unsub := s.subscribe(atespace, id)
	defer unsub()

	since := req.GetSinceSeq()
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for {
		events, err := s.store.ListSessionEvents(ctx, atespace, id, since)
		if err != nil {
			return status.Errorf(codes.Internal, "listing session events: %v", err)
		}
		for _, ev := range events {
			if err := stream.Send(ev); err != nil {
				return err
			}
			since = ev.GetSeq()
			if st := ev.GetState(); st != nil && st.GetState() == v1alpha1.SessionState_SESSION_STATE_CLOSED {
				return nil
			}
		}
		if _, err := s.store.GetSession(ctx, atespace, id); errors.Is(err, store.ErrNotFound) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ch:
		case <-ticker.C:
		}
	}
}

// CancelSession implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) CancelSession(ctx context.Context, req *v1alpha1.CancelSessionRequest) (*emptypb.Empty, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	if _, err := s.store.GetSession(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting session: %v", err)
	}
	client, closeFn, err := s.dial(ctx, atespace, SessionTaskName(id))
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: id})
}

// AnswerPermission implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) AnswerPermission(ctx context.Context, req *v1alpha1.AnswerPermissionRequest) (*emptypb.Empty, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	if _, err := s.store.GetSession(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting session: %v", err)
	}
	client, closeFn, err := s.dial(ctx, atespace, SessionTaskName(id))
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: id, Id: req.GetId(), Decision: req.GetDecision(), Message: req.GetMessage()})
}

// CompactSession implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) CompactSession(ctx context.Context, req *v1alpha1.CompactSessionRequest) (*v1alpha1.CompactionResponse, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	var resp *v1alpha1.CompactionResponse
	w, err := s.run(ctx, atespaceOrDefault(req.GetAtespace()), id, true, func(client v1alpha1.AgentServiceClient, _ int64) error {
		var err error
		resp, err = client.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: id})
		return err
	})
	if err != nil {
		return nil, err
	}
	// Do not let the caller start the next turn before its predecessor's
	// terminal event is durable and the task has been suspended.
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-w.done:
		return resp, nil
	}
}

// DeleteSession implements v1alpha1.AgentServiceServer. It stops any watcher,
// closes the session in uniharness, deletes the backing Task, and removes the
// session from the store.
func (s *UniharnessServer) DeleteSession(ctx context.Context, req *v1alpha1.DeleteSessionRequest) (*emptypb.Empty, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	rec, err := s.store.GetSession(ctx, atespace, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting session: %v", err)
	}

	s.stopWatcher(atespace, id)

	taskName := SessionTaskName(id)
	if rec.Session.GetState() == v1alpha1.SessionState_SESSION_STATE_RUNNING {
		notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if client, closeFn, err := s.dial(notifyCtx, atespace, taskName); err == nil {
			_, _ = client.DeleteSession(notifyCtx, &v1alpha1.DeleteSessionRequest{SessionId: id})
			closeFn()
		}
		cancel()
	}

	// Publish CLOSED before deleting so active StreamEvents clients terminate cleanly.
	now := timestamppb.Now()
	rec.Session.State = v1alpha1.SessionState_SESSION_STATE_CLOSED
	rec.Session.UpdateTime = now
	_ = s.store.UpdateSession(ctx, rec, []*v1alpha1.Event{{
		Time: now,
		Type: &v1alpha1.Event_State{State: &v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_CLOSED}},
	}}, nil)
	s.notifySubscribers(atespace, id)

	if _, err := s.tasks.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: taskName}); err != nil && status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("deleting task %s/%s: %w", atespace, taskName, err)
	}
	if err := s.store.DeleteSession(ctx, atespace, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.Internal, "deleting session: %v", err)
	}
	s.notifySubscribers(atespace, id)
	return &emptypb.Empty{}, nil
}

func (s *UniharnessServer) suspendTask(atespace, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s.tasks.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{
		Atespace: atespace,
		Name:     SessionTaskName(id),
	}); err != nil && status.Code(err) != codes.NotFound {
		slog.Warn("suspending idle session task", "atespace", atespace, "session", id, "error", err)
	}
}

func (s *UniharnessServer) subscribe(atespace, id string) (<-chan struct{}, func()) {
	key := sessionKey(atespace, id)
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.subscribers[key] == nil {
		s.subscribers[key] = make(map[chan struct{}]struct{})
	}
	s.subscribers[key][ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subscribers[key], ch)
		if len(s.subscribers[key]) == 0 {
			delete(s.subscribers, key)
		}
		s.mu.Unlock()
	}
}

func (s *UniharnessServer) notifySubscribers(atespace, id string) {
	key := sessionKey(atespace, id)
	s.mu.Lock()
	for ch := range s.subscribers[key] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
}
