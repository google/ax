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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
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
	// uniharnessBinary is the ax-uniharness server path inside Dockerfile.uniharness.
	uniharnessBinary = "/usr/local/bin/ax-uniharness"
	// sessionTaskPrefix prefixes every per-session Task name.
	sessionTaskPrefix = "session-"
	// defaultUniharnessGatewayName is the egress Gateway auto-created in an
	// atespace when no explicit Gateway is configured for uniharness Tasks.
	defaultUniharnessGatewayName = "uniharness-gemini"
	// defaultIdleSuspendTimeout is how long an idle session's Task stays awake
	// before AgentService suspends it to free worker capacity.
	defaultIdleSuspendTimeout = time.Minute
	// defaultStartupTimeout bounds how long Send waits for uniharness inside a
	// newly resumed Task to begin accepting AgentService RPCs.
	defaultStartupTimeout = 15 * time.Second
	// defaultEventPollInterval is how often StreamEvents polls the store for
	// updates written by another ax-server replica.
	defaultEventPollInterval = time.Second
)

// TaskLifecycle is the subset of ax-server's Task and Gateway RPCs that
// UniharnessServer uses to create, resume, suspend, and delete per-session Tasks.
type TaskLifecycle interface {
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
	// IdleSuspendTimeout is how long an idle session's Task stays running
	// before it is suspended. Zero uses defaultIdleSuspendTimeout; negative
	// disables automatic idle suspension.
	IdleSuspendTimeout time.Duration
	// StartupTimeout bounds how long Send waits for uniharness inside a resumed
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

	store              store.Store
	tasks              TaskLifecycle
	image              string
	dial               ActorDialer
	idleSuspendTimeout time.Duration
	startupTimeout     time.Duration
	pollInterval       time.Duration

	mu          sync.Mutex
	watchers    map[string]context.CancelFunc
	idleTimers  map[string]*time.Timer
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
	dial := opts.DialActor
	if dial == nil {
		dial = newRouterDialer(opts.RouterURL, opts.RouterTLS)
	}
	idleTimeout := opts.IdleSuspendTimeout
	if idleTimeout == 0 {
		idleTimeout = defaultIdleSuspendTimeout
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
		store:              s,
		tasks:              tasks,
		image:              opts.Image,
		dial:               dial,
		idleSuspendTimeout: idleTimeout,
		startupTimeout:     startupTimeout,
		pollInterval:       pollInterval,
		watchers:           make(map[string]context.CancelFunc),
		idleTimers:         make(map[string]*time.Timer),
		subscribers:        make(map[string]map[chan struct{}]struct{}),
	}
}

// Close cancels all background session watchers and idle-suspend timers and
// waits for them to exit.
func (s *UniharnessServer) Close() {
	s.mu.Lock()
	for k, cancel := range s.watchers {
		cancel()
		delete(s.watchers, k)
	}
	for k, timer := range s.idleTimers {
		timer.Stop()
		delete(s.idleTimers, k)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// Recover scans existing session Tasks after an ax-server restart, re-attaching
// event watchers to sessions left RUNNING and scheduling idle suspension for
// idle sessions whose Tasks are still running.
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
		rec, err := s.store.GetSession(ctx, atespace, sessionID)
		if err != nil {
			continue
		}
		switch rec.Session.GetState() {
		case v1alpha1.SessionState_SESSION_STATE_RUNNING:
			s.ensureWatcher(atespace, sessionID)
		case v1alpha1.SessionState_SESSION_STATE_IDLE:
			if t.GetStatus().GetState() == v1alpha1.TaskState_TASK_STATE_RUNNING {
				s.scheduleIdleSuspend(atespace, sessionID)
			}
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
// record and its backing Task (in Suspended state until the first Send).
func (s *UniharnessServer) CreateSession(ctx context.Context, req *v1alpha1.CreateSessionRequest) (*v1alpha1.Session, error) {
	if s.image == "" {
		return nil, status.Error(codes.FailedPrecondition, "uniharness image is not configured")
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
	if err := s.store.CreateSession(ctx, rec, nil, nil); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, status.Errorf(codes.AlreadyExists, "session %q already exists", id)
		}
		return nil, status.Errorf(codes.Internal, "creating session: %v", err)
	}

	taskName := SessionTaskName(id)
	cmd := []string{
		uniharnessBinary,
		"-addr", metadata.DefaultAgentServiceAddr,
		"-disallow-ui",
		"-config-dir", "/workspace/.uniharness",
		"-workdir", "/workspace",
	}
	var gwRef *v1alpha1.GatewayRef
	if req.GetGateway() != nil {
		if req.GetGateway().GetName() == "" {
			_ = s.store.DeleteSession(context.WithoutCancel(ctx), atespace, id)
			return nil, status.Error(codes.InvalidArgument, "gateway.name: required when gateway is set")
		}
		gwRef = req.GetGateway()
	} else {
		if err := s.ensureDefaultGateway(ctx, atespace); err != nil {
			_ = s.store.DeleteSession(context.WithoutCancel(ctx), atespace, id)
			return nil, err
		}
		gwRef = &v1alpha1.GatewayRef{Name: defaultUniharnessGatewayName}
	}
	task := &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     taskName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.TaskSpec{
			Profile:  &v1alpha1.Profile{Image: s.image},
			Commands: cmd,
			Gateway:  gwRef,
			Env: []*v1alpha1.EnvVar{
				// The egress Gateway replaces x-goog-api-key with the real
				// Secret outside the sandbox; the placeholder enables API-key
				// auth in agy without exposing credentials inside the sandbox.
				{Name: "GEMINI_API_KEY", Value: "placeholder"},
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

func (s *UniharnessServer) ensureDefaultGateway(ctx context.Context, atespace string) error {
	_, err := s.tasks.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: defaultUniharnessGatewayName})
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
			Name:     defaultUniharnessGatewayName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{"generativelanguage.googleapis.com"},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{
								{
									Header:        "x-goog-api-key",
									CredentialUri: fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", atespace, model.DefaultSecretName, model.DefaultSecretKey),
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

// Send implements v1alpha1.AgentServiceServer. It resumes the session's Task,
// forwards the input to uniharness, and streams events into the store until the
// session goes idle (at which point the Task is scheduled for suspension).
func (s *UniharnessServer) Send(ctx context.Context, req *v1alpha1.SendRequest) (*v1alpha1.Session, error) {
	id := req.GetSessionId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id: required")
	}
	input := req.GetInput().GetText()
	if strings.TrimSpace(input) == "" {
		return nil, status.Error(codes.InvalidArgument, "input.text: must not be blank")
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
		return nil, status.Errorf(codes.FailedPrecondition, "session %q is already running", id)
	}

	s.cancelIdleSuspend(atespace, id)

	taskName := SessionTaskName(id)
	if _, err := s.tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: taskName}); err != nil {
		return nil, fmt.Errorf("resuming task for session %s: %w", id, err)
	}

	client, closeFn, err := s.dial(ctx, atespace, taskName)
	if err != nil {
		return nil, err
	}
	defer closeFn()

	// Ensure the session exists inside uniharness (idempotent across restores).
	if err := s.ensureRemoteSession(ctx, client, atespace, id); err != nil {
		return nil, err
	}

	// Forward Send (preserving incoming metadata such as x-agent if present).
	fwdCtx := forwardIncomingAgentMetadata(ctx)
	sess, err := client.Send(fwdCtx, &v1alpha1.SendRequest{
		Atespace:       atespace,
		SessionId:      id,
		Input:          req.GetInput(),
		PermissionMode: req.GetPermissionMode(),
	})
	if err != nil {
		return nil, err
	}

	rec.Session.State = v1alpha1.SessionState_SESSION_STATE_RUNNING
	rec.Session.UpdateTime = timestamppb.Now()
	if err := s.store.UpdateSession(ctx, rec, nil, nil); err != nil && !errors.Is(err, store.ErrConflict) {
		slog.Warn("updating session state to RUNNING", "atespace", atespace, "session", id, "error", err)
	}
	s.notifySubscribers(atespace, id)
	s.ensureWatcher(atespace, id)

	return sess, nil
}

func (s *UniharnessServer) ensureRemoteSession(ctx context.Context, client v1alpha1.AgentServiceClient, atespace, id string) error {
	deadline := time.Now().Add(s.startupTimeout)
	for {
		_, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{
			Atespace:  atespace,
			SessionId: id,
		})
		if err == nil || status.Code(err) == codes.AlreadyExists {
			return nil
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func forwardIncomingAgentMetadata(ctx context.Context) context.Context {
	md, ok := gmetadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	if vals := md.Get("x-agent"); len(vals) > 0 {
		return gmetadata.AppendToOutgoingContext(ctx, "x-agent", vals[0])
	}
	return ctx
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
			live, liveErr := client.GetSession(ctx, &v1alpha1.GetSessionRequest{Atespace: atespace, SessionId: id})
			closeFn()
			if liveErr == nil {
				return live, nil
			}
		}
	}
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

// Cancel implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) Cancel(ctx context.Context, req *v1alpha1.CancelRequest) (*emptypb.Empty, error) {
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
	return client.Cancel(ctx, &v1alpha1.CancelRequest{Atespace: atespace, SessionId: id})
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
	return client.AnswerPermission(ctx, req)
}

// CompactSession implements v1alpha1.AgentServiceServer.
func (s *UniharnessServer) CompactSession(ctx context.Context, req *v1alpha1.CompactSessionRequest) (*v1alpha1.CompactionResponse, error) {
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
	s.cancelIdleSuspend(atespace, id)
	taskName := SessionTaskName(id)
	if _, err := s.tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: taskName}); err != nil {
		return nil, fmt.Errorf("resuming task for compaction: %w", err)
	}
	client, closeFn, err := s.dial(ctx, atespace, taskName)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	if err := s.ensureRemoteSession(ctx, client, atespace, id); err != nil {
		return nil, err
	}
	resp, err := client.CompactSession(ctx, &v1alpha1.CompactSessionRequest{Atespace: atespace, SessionId: id})
	s.scheduleIdleSuspend(atespace, id)
	return resp, err
}

// DeleteSession implements v1alpha1.AgentServiceServer. It stops any watcher
// and idle timer, closes the session in uniharness, deletes the backing Task,
// and removes the session from the store.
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

	s.cancelIdleSuspend(atespace, id)
	s.stopWatcher(atespace, id)

	taskName := SessionTaskName(id)
	notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if client, closeFn, err := s.dial(notifyCtx, atespace, taskName); err == nil {
		_, _ = client.DeleteSession(notifyCtx, &v1alpha1.DeleteSessionRequest{Atespace: atespace, SessionId: id})
		closeFn()
	}
	cancel()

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

func (s *UniharnessServer) ensureWatcher(atespace, id string) {
	key := sessionKey(atespace, id)
	s.mu.Lock()
	if _, exists := s.watchers[key]; exists {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.watchers[key] = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.watchers, key)
			s.mu.Unlock()
		}()
		s.watchSession(ctx, atespace, id)
	}()
}

func (s *UniharnessServer) stopWatcher(atespace, id string) {
	key := sessionKey(atespace, id)
	s.mu.Lock()
	if cancel, ok := s.watchers[key]; ok {
		cancel()
		delete(s.watchers, key)
	}
	s.mu.Unlock()
}

func (s *UniharnessServer) watchSession(ctx context.Context, atespace, id string) {
	rec, err := s.store.GetSession(ctx, atespace, id)
	if err != nil {
		return
	}
	since := rec.LastSeq
	client, closeFn, err := s.dial(ctx, atespace, SessionTaskName(id))
	if err != nil {
		return
	}
	defer closeFn()

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{
		Atespace:  atespace,
		SessionId: id,
		SinceSeq:  since,
	})
	if err != nil {
		return
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				slog.Warn("uniharness event stream ended", "atespace", atespace, "session", id, "error", err)
			}
			return
		}
		if ev.GetSeq() <= since {
			continue
		}
		since = ev.GetSeq()

		rec, err := s.store.GetSession(ctx, atespace, id)
		if err != nil {
			return
		}
		rec.Session.UpdateTime = timestamppb.Now()
		var becameIdle, closed bool
		if st := ev.GetState(); st != nil {
			rec.Session.State = st.GetState()
			becameIdle = st.GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE
			closed = st.GetState() == v1alpha1.SessionState_SESSION_STATE_CLOSED
		}
		if err := s.store.UpdateSession(ctx, rec, []*v1alpha1.Event{ev}, nil); err != nil {
			slog.Warn("persisting uniharness event", "atespace", atespace, "session", id, "seq", ev.GetSeq(), "error", err)
			continue
		}
		s.notifySubscribers(atespace, id)
		if becameIdle {
			s.scheduleIdleSuspend(atespace, id)
			return
		}
		if closed {
			return
		}
	}
}

func (s *UniharnessServer) scheduleIdleSuspend(atespace, id string) {
	if s.idleSuspendTimeout < 0 {
		return
	}
	key := sessionKey(atespace, id)
	s.mu.Lock()
	if prev, ok := s.idleTimers[key]; ok {
		prev.Stop()
	}
	s.idleTimers[key] = time.AfterFunc(s.idleSuspendTimeout, func() {
		s.mu.Lock()
		delete(s.idleTimers, key)
		s.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rec, err := s.store.GetSession(ctx, atespace, id)
		if err != nil || rec.Session.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE {
			return
		}
		if _, err := s.tasks.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{
			Atespace: atespace,
			Name:     SessionTaskName(id),
		}); err != nil && status.Code(err) != codes.NotFound {
			slog.Warn("suspending idle session task", "atespace", atespace, "session", id, "error", err)
		}
	})
	s.mu.Unlock()
}

func (s *UniharnessServer) cancelIdleSuspend(atespace, id string) {
	key := sessionKey(atespace, id)
	s.mu.Lock()
	if timer, ok := s.idleTimers[key]; ok {
		timer.Stop()
		delete(s.idleTimers, key)
	}
	s.mu.Unlock()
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
