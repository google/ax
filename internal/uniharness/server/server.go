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

// Package server exposes uniharness over the ax.v1alpha1.AgentService gRPC
// API, with an optional embedded web UI and private HTTP/SSE bridge under /ui/.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Version is reported in logs and the embedded web UI.
var Version = "0.1.0-dev"

const (
	defaultAtespace  = "default"
	agentMetadataKey = "x-agent"
	maxBodyBytes     = 2 << 20 // inputs are capped at 1 MiB; leave headroom for framing
)

// Config configures the server.
type Config struct {
	// Agent is the default registered harness name served by AgentService. Required.
	Agent string
	// DisallowUI turns off the web UI and its /ui/api/ bridge.
	DisallowUI bool
	Logger     *slog.Logger
}

// Server implements ax.v1alpha1.AgentServiceServer and optionally serves the
// embedded web UI alongside gRPC via ServeHTTP.
type Server struct {
	v1alpha1.UnimplementedAgentServiceServer

	mgr   *session.Manager
	agent harness.Harness
	log   *slog.Logger
	grpc  *grpc.Server
	ui    http.Handler
}

// New builds the gRPC server and optional UI HTTP handler.
func New(mgr *session.Manager, cfg Config, grpcOpts ...grpc.ServerOption) (*Server, error) {
	if cfg.Agent == "" {
		return nil, errors.New("agent is required")
	}
	h, err := mgr.Registry().Get(cfg.Agent)
	if err != nil {
		return nil, fmt.Errorf("agent %q: %w", cfg.Agent, err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{mgr: mgr, agent: h, log: cfg.Logger}

	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxBodyBytes),
		grpc.ChainUnaryInterceptor(s.unaryInterceptor),
		grpc.ChainStreamInterceptor(s.streamInterceptor),
	}
	opts = append(opts, grpcOpts...)
	s.grpc = grpc.NewServer(opts...)
	v1alpha1.RegisterAgentServiceServer(s.grpc, s)

	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(v1alpha1.AgentService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s.grpc, hs)

	if !cfg.DisallowUI {
		s.ui = s.newUIHandler()
	}
	return s, nil
}

// GRPCServer returns the underlying gRPC server.
func (s *Server) GRPCServer() *grpc.Server { return s.grpc }

// ServeHTTP dispatches HTTP/2 gRPC calls to the gRPC server and all other
// requests to the embedded UI handler when enabled.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 2 && isGRPCContentType(r.Header.Get("Content-Type")) {
		s.grpc.ServeHTTP(w, r)
		return
	}
	if s.ui != nil {
		s.ui.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

func isGRPCContentType(ct string) bool {
	return ct == "application/grpc" ||
		strings.HasPrefix(ct, "application/grpc+") ||
		strings.HasPrefix(ct, "application/grpc;")
}

// ---- AgentService RPCs ------------------------------------------------------

// CreateSession creates a new idle session. Callers may set the incoming gRPC
// metadata header "x-agent" to choose a registered harness instead of the
// server's default.
func (s *Server) CreateSession(ctx context.Context, req *v1alpha1.CreateSessionRequest) (*v1alpha1.Session, error) {
	agent, err := agentFromContext(ctx)
	if err != nil {
		return nil, err
	}
	pb, _, err := s.createSession(req, agent)
	return pb, err
}

func (s *Server) createSession(req *v1alpha1.CreateSessionRequest, agent string) (*v1alpha1.Session, string, error) {
	if _, err := normalizeAtespace(req.GetAtespace()); err != nil {
		return nil, "", err
	}
	id := req.GetSessionId()
	if id != "" && !isUUID(id) {
		return nil, "", status.Error(codes.InvalidArgument, "session_id must be a UUID")
	}
	if agent == "" {
		agent = s.agent.Name()
	}
	sess, err := s.mgr.Create(session.CreateOptions{ID: id, Agent: agent})
	if err != nil {
		return nil, "", s.grpcError(err)
	}
	info := sess.Info()
	return sessionToProto(info), info.Agent, nil
}

// Send sends an input to an existing session and returns the session in
// SESSION_STATE_RUNNING without waiting for the agent. Callers may set the
// incoming gRPC metadata header "x-agent" to switch an idle session to another
// registered harness.
func (s *Server) Send(ctx context.Context, req *v1alpha1.SendRequest) (*v1alpha1.Session, error) {
	agent, err := agentFromContext(ctx)
	if err != nil {
		return nil, err
	}
	pb, _, err := s.send(req, agent)
	return pb, err
}

func agentFromContext(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", nil
	}
	vals := md.Get(agentMetadataKey)
	if len(vals) == 0 {
		return "", nil
	}
	if len(vals) > 1 {
		return "", status.Error(codes.InvalidArgument, "x-agent metadata must appear at most once")
	}
	agent := strings.TrimSpace(vals[0])
	if agent == "" {
		return "", status.Error(codes.InvalidArgument, "x-agent metadata must not be blank")
	}
	return agent, nil
}

func (s *Server) send(req *v1alpha1.SendRequest, agent string) (*v1alpha1.Session, string, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, "", err
	}
	if req.GetInput() == nil {
		return nil, "", status.Error(codes.InvalidArgument, "input is required")
	}
	pm, err := permissionModeFromProto(req.GetPermissionMode())
	if err != nil {
		return nil, "", err
	}
	p, err := s.mgr.SendWithOptions(id, session.CreateOptions{
		Agent:          agent,
		PermissionMode: pm,
	}, req.GetInput().GetText())
	if err != nil {
		return nil, "", s.grpcError(err)
	}
	info := p.Session().Info()
	pb := sessionToProto(info)
	pb.State = v1alpha1.SessionState_SESSION_STATE_RUNNING
	return pb, info.Agent, nil
}

// GetSession returns the current state of a session.
func (s *Server) GetSession(ctx context.Context, req *v1alpha1.GetSessionRequest) (*v1alpha1.Session, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	sess, err := s.mgr.Get(id)
	if err != nil {
		return nil, s.grpcError(err)
	}
	return sessionToProto(sess.Info()), nil
}

// StreamEvents replays retained session events with seq > since_seq and then
// streams new events until SESSION_STATE_CLOSED.
func (s *Server) StreamEvents(req *v1alpha1.StreamEventsRequest, stream grpc.ServerStreamingServer[v1alpha1.Event]) error {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return err
	}
	since := req.GetSinceSeq()
	if since < 0 {
		return status.Error(codes.InvalidArgument, "since_seq must be a non-negative integer")
	}
	sess, err := s.mgr.Get(id)
	if err != nil {
		return s.grpcError(err)
	}
	replay, ch, cancel := sess.Subscribe(since)
	defer cancel()

	send := func(ev session.StreamEvent) (closed bool, err error) {
		pb, ok := eventToProto(ev)
		if !ok {
			return false, nil
		}
		if err := stream.Send(pb); err != nil {
			return false, err
		}
		return ev.Type == session.EventStatus && ev.Status == string(session.StatusClosed), nil
	}

	for _, ev := range replay {
		closed, err := send(ev)
		if err != nil {
			return err
		}
		if closed {
			return nil
		}
	}
	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case ev, ok := <-ch:
			if !ok {
				if sess.Info().Status == session.StatusClosed {
					return nil
				}
				if _, err := s.mgr.Get(id); err != nil {
					return status.Error(codes.Unavailable, "server shutting down")
				}
				return status.Error(codes.ResourceExhausted, "event stream lagged behind; reconnect with since_seq")
			}
			closed, err := send(ev)
			if err != nil {
				return err
			}
			if closed {
				return nil
			}
		}
	}
}

// Cancel interrupts the input or compaction currently running in a session.
func (s *Server) Cancel(ctx context.Context, req *v1alpha1.CancelRequest) (*emptypb.Empty, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	if err := s.mgr.Cancel(id); err != nil {
		return nil, s.grpcError(err)
	}
	return &emptypb.Empty{}, nil
}

// AnswerPermission approves or denies a pending permission request.
func (s *Server) AnswerPermission(ctx context.Context, req *v1alpha1.AnswerPermissionRequest) (*emptypb.Empty, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	var allow bool
	switch req.GetDecision() {
	case v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW:
		allow = true
	case v1alpha1.PermissionDecision_PERMISSION_DECISION_DENY:
		allow = false
	default:
		return nil, status.Error(codes.InvalidArgument, "decision must be ALLOW or DENY")
	}
	if err := s.mgr.Respond(id, req.GetId(), allow, req.GetMessage()); err != nil {
		return nil, s.grpcError(err)
	}
	return &emptypb.Empty{}, nil
}

// CompactSession asks the session's agent to compact its conversation and
// waits until the compaction finishes.
func (s *Server) CompactSession(ctx context.Context, req *v1alpha1.CompactSessionRequest) (*v1alpha1.CompactionResponse, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	p, err := s.mgr.Compact(id)
	if err != nil {
		return nil, s.grpcError(err)
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	res := p.Result()
	if res.Status == session.ResultFailed && res.Output != "" {
		res.Error = res.Output
	}
	state := v1alpha1.SessionState_SESSION_STATE_IDLE
	if p.Session().Info().Status == session.StatusClosed {
		state = v1alpha1.SessionState_SESSION_STATE_CLOSED
	}
	resp := &v1alpha1.CompactionResponse{
		State:     state,
		Usage:     usageToProto(res.Usage),
		Error:     res.Error,
		StartTime: timestamppb.New(res.StartedAt),
	}
	if res.FinishedAt != nil {
		resp.FinishTime = timestamppb.New(*res.FinishedAt)
	}
	return resp, nil
}

// DeleteSession closes and removes a session.
func (s *Server) DeleteSession(ctx context.Context, req *v1alpha1.DeleteSessionRequest) (*emptypb.Empty, error) {
	id, err := validateSessionRef(req.GetAtespace(), req.GetSessionId())
	if err != nil {
		return nil, err
	}
	if err := s.mgr.Delete(id); err != nil {
		return nil, s.grpcError(err)
	}
	return &emptypb.Empty{}, nil
}

// ---- interceptors -----------------------------------------------------------

func (s *Server) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	start := time.Now()
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("panic in rpc", "method", info.FullMethod, "panic", v)
			err = status.Error(codes.Internal, "internal server error")
		}
		// Never log request payloads: they contain inputs.
		s.log.Info("grpc", "method", info.FullMethod, "code", status.Code(err).String(), "dur", time.Since(start).Round(time.Millisecond))
	}()
	return handler(ctx, req)
}

func (s *Server) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	start := time.Now()
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("panic in stream rpc", "method", info.FullMethod, "panic", v)
			err = status.Error(codes.Internal, "internal server error")
		}
		s.log.Info("grpc", "method", info.FullMethod, "code", status.Code(err).String(), "dur", time.Since(start).Round(time.Millisecond))
	}()
	return handler(srv, ss)
}

// ---- conversion and validation ----------------------------------------------

func validateSessionRef(atespace, id string) (string, error) {
	if _, err := normalizeAtespace(atespace); err != nil {
		return "", err
	}
	if id == "" {
		return "", status.Error(codes.InvalidArgument, "session_id is required")
	}
	if !isUUID(id) {
		return "", status.Error(codes.InvalidArgument, "session_id must be a UUID")
	}
	return id, nil
}

func normalizeAtespace(atespace string) (string, error) {
	if atespace == "" || atespace == defaultAtespace {
		return defaultAtespace, nil
	}
	return "", status.Errorf(codes.InvalidArgument, "atespace %q is not supported (only %q is allowed)", atespace, defaultAtespace)
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func permissionModeFromProto(m v1alpha1.PermissionMode) (string, error) {
	switch m {
	case v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED, v1alpha1.PermissionMode_PERMISSION_MODE_ASK:
		return string(harness.PermissionAsk), nil
	case v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS:
		return string(harness.PermissionAcceptEdits), nil
	case v1alpha1.PermissionMode_PERMISSION_MODE_BYPASS:
		return string(harness.PermissionBypass), nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "invalid permission_mode %v", m)
	}
}

func sessionStateToProto(st string) v1alpha1.SessionState {
	switch st {
	case string(session.StatusIdle):
		return v1alpha1.SessionState_SESSION_STATE_IDLE
	case string(session.StatusRunning):
		return v1alpha1.SessionState_SESSION_STATE_RUNNING
	case string(session.StatusClosed):
		return v1alpha1.SessionState_SESSION_STATE_CLOSED
	default:
		return v1alpha1.SessionState_SESSION_STATE_UNSPECIFIED
	}
}

func usageToProto(u *harness.Usage) *v1alpha1.Usage {
	if u == nil || *u == (harness.Usage{}) {
		return nil
	}
	return &v1alpha1.Usage{
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		CachedTokens: u.CachedTokens,
		TotalTokens:  u.TotalTokens,
	}
}

func rawJSONToStruct(raw json.RawMessage) *structpb.Struct {
	if len(raw) == 0 {
		return nil
	}
	var st structpb.Struct
	if err := st.UnmarshalJSON(raw); err != nil {
		return nil
	}
	return &st
}

func sessionToProto(in session.Info) *v1alpha1.Session {
	pb := &v1alpha1.Session{
		Id:         in.ID,
		Atespace:   defaultAtespace,
		State:      sessionStateToProto(string(in.Status)),
		CreateTime: timestamppb.New(in.CreatedAt),
		UpdateTime: timestamppb.New(in.UpdatedAt),
	}
	for _, pp := range in.PendingPermissions {
		pb.PendingPermissions = append(pb.PendingPermissions, &v1alpha1.PermissionRequest{
			Id:         pp.RequestID,
			Tool:       pp.Tool,
			Title:      pp.Title,
			Input:      rawJSONToStruct(pp.Input),
			CreateTime: timestamppb.New(pp.CreatedAt),
		})
	}
	return pb
}

func eventToProto(ev session.StreamEvent) (*v1alpha1.Event, bool) {
	pb := &v1alpha1.Event{
		Seq:  ev.Seq,
		Time: timestamppb.New(ev.Time),
	}
	switch ev.Type {
	case session.EventStatus:
		pb.Type = &v1alpha1.Event_State{State: &v1alpha1.SessionStateEvent{
			State:      sessionStateToProto(ev.Status),
			Compaction: ev.Compaction,
			Error:      ev.Error,
			Usage:      usageToProto(ev.Usage),
		}}
	case session.EventInput:
		pb.Type = &v1alpha1.Event_Input{Input: &v1alpha1.InputEvent{Text: ev.Text}}
	case harness.EventText:
		pb.Type = &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: ev.Text}}
	case harness.EventThinking:
		pb.Type = &v1alpha1.Event_Thinking{Thinking: &v1alpha1.ThinkingEvent{Text: ev.Text}}
	case harness.EventToolUse:
		pb.Type = &v1alpha1.Event_ToolUse{ToolUse: &v1alpha1.ToolUseEvent{
			CallId: ev.CallID,
			Tool:   ev.Tool,
			Text:   ev.Text,
		}}
	case harness.EventToolDone:
		pb.Type = &v1alpha1.Event_ToolResult{ToolResult: &v1alpha1.ToolResultEvent{
			CallId:  ev.CallID,
			Tool:    ev.Tool,
			IsError: ev.IsError,
		}}
	case harness.EventError:
		pb.Type = &v1alpha1.Event_Error{Error: &v1alpha1.ErrorEvent{Text: ev.Text}}
	case session.EventPermissionRequest:
		pb.Type = &v1alpha1.Event_PermissionRequest{PermissionRequest: &v1alpha1.PermissionRequestEvent{
			Request: &v1alpha1.PermissionRequest{
				Id:         ev.RequestID,
				Tool:       ev.Tool,
				Title:      ev.Text,
				Input:      rawJSONToStruct(ev.Input),
				CreateTime: timestamppb.New(ev.Time),
			},
		}}
	case session.EventPermissionResponse:
		dec := v1alpha1.PermissionDecision_PERMISSION_DECISION_DENY
		if ev.Status == "allowed" {
			dec = v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW
		}
		pb.Type = &v1alpha1.Event_PermissionResponse{PermissionResponse: &v1alpha1.PermissionResponseEvent{
			Id:       ev.RequestID,
			Tool:     ev.Tool,
			Decision: dec,
			Message:  ev.Text,
		}}
	default:
		return nil, false
	}
	return pb, true
}

func (s *Server) grpcError(err error) error {
	switch {
	case errors.Is(err, session.ErrNotFound):
		return status.Error(codes.NotFound, "session not found")
	case errors.Is(err, session.ErrNoPermission):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, session.ErrExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, session.ErrBusy), errors.Is(err, session.ErrNotRunning), errors.Is(err, session.ErrClosed):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, session.ErrConflict):
		return status.Error(codes.FailedPrecondition, strings.TrimPrefix(err.Error(), "conflict: "))
	case errors.Is(err, session.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		s.log.Error("unexpected error", "err", err)
		return status.Error(codes.Internal, "internal server error")
	}
}
