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

package defaultagent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// defaultAgentBinary is the command started inside each session Task.
	defaultAgentBinary = "/usr/local/bin/ax-default-agent"
	// defaultAgentGatewayName is the egress Gateway auto-created in an atespace
	// when a session's Agent binds no Gateway of its own.
	defaultAgentGatewayName = "ax-default-agent-gw"
	// defaultStartupTimeout bounds how long Send waits for a newly started
	// Task's ax-default-agent process to begin accepting AgentService RPCs.
	defaultStartupTimeout = 15 * time.Second
)

// TaskLifecycle is the subset of ax-server's Task and Gateway RPCs that
// TaskServer uses to provision and clean up per-session Tasks.
type TaskLifecycle interface {
	CreateTask(ctx context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error)
	ResumeTask(ctx context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error)
	DeleteTask(ctx context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error)
	GetGateway(ctx context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error)
	CreateGateway(ctx context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error)
}

// ActorDialer opens an AgentServiceClient routed to the given Task actor.
type ActorDialer func(ctx context.Context, atespace, taskName string) (client v1alpha1.AgentServiceClient, closeFn func(), err error)

// TaskServerOptions configures a TaskServer.
type TaskServerOptions struct {
	// Image is the digest-pinned container image containing ax-default-agent.
	Image string
	// RouterURL is the atenet-router base URL (for example
	// https://atenet-router.ate-system.svc.cluster.local:443). Ignored when
	// DialActor is set.
	RouterURL string
	// RouterTLS is the TLS configuration used when RouterURL is https://.
	RouterTLS *tls.Config
	// DialActor overrides how TaskServer connects to a session's Task actor
	// (used in unit tests).
	DialActor ActorDialer
	// StartupTimeout overrides how long Send waits for a new Task's agent to
	// accept its first RPC.
	StartupTimeout time.Duration
}

// TaskServer serves AgentService by running each session in its own AX Task
// container (running ax-default-agent) and proxying RPCs to that Task through
// atenet-router.
type TaskServer struct {
	v1alpha1.UnimplementedAgentServiceServer

	agents         AgentResolver
	sessions       store.Store
	tasks          TaskLifecycle
	image          string
	dial           ActorDialer
	startupTimeout time.Duration
}

// SessionTaskName returns the Task name for sessionID (always a valid RFC 1123
// label because sessionID is a canonical UUID).
func SessionTaskName(sessionID string) string {
	return "session-" + strings.ToLower(sessionID)
}

// NewTaskServer creates a TaskServer that runs each AgentService session in
// its own Task.
func NewTaskServer(agents AgentResolver, sessions store.Store, tasks TaskLifecycle, opts TaskServerOptions) *TaskServer {
	dial := opts.DialActor
	if dial == nil {
		dial = newRouterDialer(opts.RouterURL, opts.RouterTLS)
	}
	timeout := opts.StartupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	return &TaskServer{
		agents:         agents,
		sessions:       sessions,
		tasks:          tasks,
		image:          opts.Image,
		dial:           dial,
		startupTimeout: timeout,
	}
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
				ctx = metadata.AppendToOutgoingContext(ctx, "ate-target-actor", targetActor)
				return invoker(ctx, method, req, reply, cc, opts...)
			}),
			grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				ctx = metadata.AppendToOutgoingContext(ctx, "ate-target-actor", targetActor)
				return streamer(ctx, desc, cc, method, opts...)
			}),
		)
		if err != nil {
			return nil, nil, status.Errorf(codes.Unavailable, "dialing actor %s: %v", targetActor, err)
		}
		return v1alpha1.NewAgentServiceClient(conn), func() { _ = conn.Close() }, nil
	}
}

// Send implements v1alpha1.AgentServiceServer.
func (s *TaskServer) Send(ctx context.Context, req *v1alpha1.SendRequest) (*v1alpha1.Session, error) {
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
	agentRef := &v1alpha1.AgentRef{
		Name:     req.GetAgent().GetName(),
		Atespace: atespaceOrDefault(req.GetAgent().GetAtespace()),
	}

	var rec *store.SessionRecord
	if id != "" {
		var err error
		rec, err = s.sessions.GetSession(ctx, agentRef.GetAtespace(), id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
		}
	}

	isNew := rec == nil
	if isNew {
		if id == "" {
			id = uuid.NewString()
		}
		if mode == v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED {
			mode = v1alpha1.PermissionMode_PERMISSION_MODE_ASK
		}
		if err := s.createSessionTask(ctx, agentRef, id, mode); err != nil {
			return nil, err
		}
	} else {
		sess := rec.Session
		if agentRef.GetName() != "" && agentRef.GetName() != sess.GetAgent().GetName() {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q runs agent %q, not %q; a session cannot switch agents", id, sess.GetAgent().GetName(), agentRef.GetName())
		}
		if mode != v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED && mode != sess.GetPermissionMode() {
			return nil, status.Errorf(codes.FailedPrecondition, "session %q has permission mode %s, not %s", id, sess.GetPermissionMode(), mode)
		}
	}

	taskName := SessionTaskName(id)
	client, closeFn, err := s.dial(ctx, agentRef.GetAtespace(), taskName)
	if err != nil {
		return nil, err
	}
	defer closeFn()

	fwd := &v1alpha1.SendRequest{
		Agent:          agentRef,
		SessionId:      id,
		Input:          req.GetInput(),
		PermissionMode: mode,
	}
	if !isNew {
		return client.Send(ctx, fwd)
	}

	// A freshly resumed Task's ax-default-agent may still be binding its local
	// gRPC listener; retry Unavailable until it accepts the first Send.
	deadline := time.Now().Add(s.startupTimeout)
	for {
		sess, err := client.Send(ctx, fwd)
		if err == nil {
			return sess, nil
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *TaskServer) createSessionTask(ctx context.Context, agentRef *v1alpha1.AgentRef, sessionID string, mode v1alpha1.PermissionMode) error {
	if s.image == "" {
		return status.Error(codes.FailedPrecondition, "default agent image is not configured")
	}
	atespace := agentRef.GetAtespace()
	resolved, err := s.agents.ResolveAgent(ctx, atespace, agentRef.GetName())
	if err != nil {
		return err
	}

	var wsRef *v1alpha1.WorkspaceRef
	var gwRef *v1alpha1.GatewayRef
	if agentRef.GetName() != "" {
		a, err := s.sessions.GetAgent(ctx, atespace, agentRef.GetName())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return status.Errorf(codes.NotFound, "agent %q not found in atespace %q", agentRef.GetName(), atespace)
			}
			return status.Errorf(codes.Internal, "getting agent %q: %v", agentRef.GetName(), err)
		}
		wsRef = a.GetSpec().GetWorkspace()
		gwRef = a.GetSpec().GetGateway()
	}

	if gwRef == nil {
		if err := s.ensureDefaultGateway(ctx, atespace); err != nil {
			return err
		}
		gwRef = &v1alpha1.GatewayRef{Name: defaultAgentGatewayName}
	}

	env := []*v1alpha1.EnvVar{
		{Name: "AX_MODEL", Value: resolved.Model},
		{Name: "GEMINI_API_KEY", Value: resolved.APIKey},
	}
	if resolved.SystemInstruction != "" {
		env = append(env, &v1alpha1.EnvVar{Name: "AX_SYSTEM_INSTRUCTION", Value: resolved.SystemInstruction})
	}
	if len(resolved.GenerationConfig) > 0 {
		raw, err := json.Marshal(resolved.GenerationConfig)
		if err != nil {
			return status.Errorf(codes.Internal, "encoding generation config: %v", err)
		}
		env = append(env, &v1alpha1.EnvVar{Name: "AX_GENERATION_CONFIG", Value: string(raw)})
	}

	taskName := SessionTaskName(sessionID)
	task := &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     taskName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.TaskSpec{
			Profile:   &v1alpha1.Profile{Image: s.image},
			Commands:  []string{defaultAgentBinary},
			Workspace: wsRef,
			Gateway:   gwRef,
			Env:       env,
			SessionId: sessionID,
		},
	}
	if _, err := s.tasks.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: task}); err != nil {
		return fmt.Errorf("creating task for session %s: %w", sessionID, err)
	}
	if _, err := s.tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: taskName}); err != nil {
		_, _ = s.tasks.DeleteTask(context.WithoutCancel(ctx), &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: taskName})
		return fmt.Errorf("resuming task for session %s: %w", sessionID, err)
	}

	rec := &store.SessionRecord{
		Session: &v1alpha1.Session{
			Id:             sessionID,
			Agent:          agentRef,
			Status:         v1alpha1.Status_STATUS_RUNNING,
			PermissionMode: mode,
			CreateTime:     timestamppb.Now(),
		},
	}
	if err := s.sessions.CreateSession(ctx, rec); err != nil {
		_, _ = s.tasks.DeleteTask(context.WithoutCancel(ctx), &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: taskName})
		return updateError(sessionID, err)
	}
	return nil
}

func (s *TaskServer) ensureDefaultGateway(ctx context.Context, atespace string) error {
	_, err := s.tasks.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: defaultAgentGatewayName})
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
			Name:     defaultAgentGatewayName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{"generativelanguage.googleapis.com"},
					},
				},
			},
		},
	}
	if _, err := s.tasks.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{Gateway: gw}); err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("creating default agent gateway: %w", err)
	}
	return nil
}

func (s *TaskServer) dialSession(ctx context.Context, atespace, id string) (v1alpha1.AgentServiceClient, func(), error) {
	atespace = atespaceOrDefault(atespace)
	if _, err := s.sessions.GetSession(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
	}
	return s.dial(ctx, atespace, SessionTaskName(id))
}

// GetSession implements v1alpha1.AgentServiceServer.
func (s *TaskServer) GetSession(ctx context.Context, req *v1alpha1.GetSessionRequest) (*v1alpha1.Session, error) {
	if err := invalid(apivalidation.Validate_GetSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	client, closeFn, err := s.dialSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.GetSession(ctx, req)
}

// StreamEvents implements v1alpha1.AgentServiceServer.
func (s *TaskServer) StreamEvents(req *v1alpha1.StreamEventsRequest, stream grpc.ServerStreamingServer[v1alpha1.Event]) error {
	ctx := stream.Context()
	if err := invalid(apivalidation.Validate_StreamEventsRequest(ctx, createOp, nil, req, nil)); err != nil {
		return err
	}
	if req.GetSinceSeq() < 0 {
		return status.Error(codes.InvalidArgument, "since_seq: must be non-negative")
	}
	client, closeFn, err := s.dialSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return err
	}
	defer closeFn()

	upstream, err := client.StreamEvents(ctx, req)
	if err != nil {
		return err
	}
	for {
		ev, err := upstream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
}

// Cancel implements v1alpha1.AgentServiceServer.
func (s *TaskServer) Cancel(ctx context.Context, req *v1alpha1.CancelRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_CancelRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	client, closeFn, err := s.dialSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.Cancel(ctx, req)
}

// AnswerPermission implements v1alpha1.AgentServiceServer.
func (s *TaskServer) AnswerPermission(ctx context.Context, req *v1alpha1.AnswerPermissionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_AnswerPermissionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	client, closeFn, err := s.dialSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.AnswerPermission(ctx, req)
}

// CompactSession implements v1alpha1.AgentServiceServer.
func (s *TaskServer) CompactSession(ctx context.Context, req *v1alpha1.CompactSessionRequest) (*v1alpha1.CompactionResponse, error) {
	if err := invalid(apivalidation.Validate_CompactSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	client, closeFn, err := s.dialSession(ctx, req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return client.CompactSession(ctx, req)
}

// DeleteSession implements v1alpha1.AgentServiceServer. It closes the session
// in its Task, deletes the Task, and removes the session record.
func (s *TaskServer) DeleteSession(ctx context.Context, req *v1alpha1.DeleteSessionRequest) (*emptypb.Empty, error) {
	if err := invalid(apivalidation.Validate_DeleteSessionRequest(ctx, createOp, nil, req, nil)); err != nil {
		return nil, err
	}
	atespace := atespaceOrDefault(req.GetAtespace())
	id := req.GetSessionId()
	if _, err := s.sessions.GetSession(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting session %q: %v", id, err)
	}
	if err := s.deleteSessionAndTask(ctx, atespace, id); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// DeleteAgentSessions deletes every session belonging to agentName in atespace
// along with each session's Task. Intended to be registered with
// server.Server.SetOnDeleteAgent.
func (s *TaskServer) DeleteAgentSessions(ctx context.Context, atespace, agentName string) error {
	atespace = atespaceOrDefault(atespace)
	recs, err := s.sessions.ListSessions(ctx, atespace, agentName, v1alpha1.Status_STATUS_UNSPECIFIED)
	if err != nil {
		return fmt.Errorf("listing sessions for agent %s/%s: %w", atespace, agentName, err)
	}
	for _, rec := range recs {
		if err := s.deleteSessionAndTask(ctx, atespace, rec.Session.GetId()); err != nil {
			return err
		}
	}
	return nil
}

func (s *TaskServer) deleteSessionAndTask(ctx context.Context, atespace, id string) error {
	taskName := SessionTaskName(id)
	// Best-effort close inside the Task so active StreamEvents clients receive STATUS_CLOSED.
	notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if client, closeFn, err := s.dial(notifyCtx, atespace, taskName); err == nil {
		_, _ = client.DeleteSession(notifyCtx, &v1alpha1.DeleteSessionRequest{Atespace: atespace, SessionId: id})
		closeFn()
	}
	cancel()

	if _, err := s.tasks.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: taskName}); err != nil && status.Code(err) != codes.NotFound {
		slog.Warn("deleting session task", "atespace", atespace, "task", taskName, "error", err)
		return fmt.Errorf("deleting task %s/%s: %w", atespace, taskName, err)
	}
	if err := s.sessions.DeleteSession(ctx, atespace, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("deleting session %s/%s: %w", atespace, id, err)
	}
	return nil
}
