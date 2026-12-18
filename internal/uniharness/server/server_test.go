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

package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type echoHarness struct{}

func (echoHarness) Name() string            { return "echo" }
func (echoHarness) DisplayName() string     { return "Echo" }
func (echoHarness) Binary() (string, error) { return "/bin/echo", nil }
func (echoHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	emit(harness.Event{Type: harness.EventSession, NativeID: "n1"})
	emit(harness.Event{Type: harness.EventToolUse, CallID: "call-1", Tool: "shell", Text: "echo " + req.Prompt})
	emit(harness.Event{Type: harness.EventToolDone, CallID: "call-1", Tool: "shell", IsError: req.Prompt == "tool-err"})
	emit(harness.Event{Type: harness.EventText, Text: req.Prompt})
	emit(harness.Event{Type: harness.EventResult, Text: req.Prompt})
	return harness.Result{
		NativeSessionID: "n1",
		Text:            req.Prompt,
		Usage:           &harness.Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5},
	}, nil
}
func (echoHarness) Compact(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	return harness.Result{
		NativeSessionID: req.NativeSessionID,
		Usage:           &harness.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
	}, nil
}

type modeEchoHarness struct{}

func (modeEchoHarness) Name() string            { return "mode" }
func (modeEchoHarness) DisplayName() string     { return "Mode" }
func (modeEchoHarness) Binary() (string, error) { return "/bin/echo", nil }
func (modeEchoHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	out := string(req.PermissionMode)
	emit(harness.Event{Type: harness.EventText, Text: out})
	return harness.Result{NativeSessionID: "n1", Text: out}, nil
}
func (modeEchoHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

type blockingHarness struct {
	started chan struct{}
	release chan struct{}
}

func (blockingHarness) Name() string            { return "block" }
func (blockingHarness) DisplayName() string     { return "Block" }
func (blockingHarness) Binary() (string, error) { return "/bin/true", nil }
func (b blockingHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return harness.Result{NativeSessionID: "n1", Text: "done"}, nil
	case <-ctx.Done():
		return harness.Result{}, ctx.Err()
	}
}
func (blockingHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

type askHarness struct{}

func (askHarness) Name() string            { return "ask" }
func (askHarness) DisplayName() string     { return "Ask" }
func (askHarness) Binary() (string, error) { return "/bin/true", nil }
func (askHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	dec := req.Approve(ctx, harness.PermissionRequest{
		Tool:  "Bash",
		Title: "echo hi",
		Input: json.RawMessage(`{"command":"echo hi"}`),
	})
	if !dec.Allow {
		return harness.Result{NativeSessionID: "n1", Text: "denied: " + dec.Message}, nil
	}
	emit(harness.Event{Type: harness.EventText, Text: "allowed"})
	return harness.Result{NativeSessionID: "n1", Text: "allowed"}, nil
}
func (askHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

func newTestServerWithHarness(t *testing.T, h harness.Harness, cfg Config) (v1alpha1.AgentServiceClient, healthpb.HealthClient) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := session.NewManager(session.Config{WorkDir: t.TempDir(), Logger: log}, harness.NewRegistry(h))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agent = h.Name()
	cfg.Logger = log
	s, err := New(mgr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn := serve(t, s, mgr)
	return v1alpha1.NewAgentServiceClient(conn), healthpb.NewHealthClient(conn)
}

// serve runs s on a loopback listener and returns a client connection to it.
func serve(t *testing.T, s *Server, mgr *session.Manager) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.GRPCServer().Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		s.GRPCServer().Stop()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		mgr.Shutdown()
		s.GRPCServer().Stop()
	})
	return conn
}

func recvUntil(t *testing.T, stream grpc.ServerStreamingClient[v1alpha1.Event], stop func(*v1alpha1.Event) bool) []*v1alpha1.Event {
	t.Helper()
	var out []*v1alpha1.Event
	for {
		ev, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream.Recv after %d events: %v", len(out), err)
		}
		out = append(out, ev)
		if stop(ev) {
			return out
		}
	}
}

func isIdle(ev *v1alpha1.Event) bool {
	return ev.GetState().GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE
}

func TestCreateSendGetStreamAndDelete(t *testing.T) {
	client, _ := newTestServerWithHarness(t, echoHarness{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !isUUID(created.GetId()) {
		t.Fatalf("id = %q, want UUID", created.GetId())
	}
	if created.GetAtespace() != "default" {
		t.Fatalf("atespace = %q, want default", created.GetAtespace())
	}
	if created.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE {
		t.Fatalf("state = %v, want SESSION_STATE_IDLE", created.GetState())
	}

	sess, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId:      created.GetId(),
		Event:          &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "tool-err"}},
		PermissionMode: v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.GetState() != v1alpha1.SessionState_SESSION_STATE_RUNNING {
		t.Fatalf("state = %v, want SESSION_STATE_RUNNING", sess.GetState())
	}

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	evs := recvUntil(t, stream, isIdle)
	if len(evs) != 6 {
		t.Fatalf("got %d events (%v), want 6", len(evs), evs)
	}
	for i, ev := range evs {
		if ev.GetSeq() != int64(i+1) {
			t.Fatalf("event %d seq = %d, want %d", i, ev.GetSeq(), i+1)
		}
	}
	if evs[0].GetState().GetState() != v1alpha1.SessionState_SESSION_STATE_RUNNING {
		t.Errorf("evs[0] = %v, want SESSION_STATE_RUNNING", evs[0])
	}
	if evs[1].GetInput().GetText() != "tool-err" {
		t.Errorf("evs[1] = %v, want input tool-err", evs[1])
	}
	if tu := evs[2].GetToolUse(); tu.GetCallId() != "1:call-1" || tu.GetTool() != "shell" {
		t.Errorf("evs[2] = %v, want tool_use 1:call-1/shell", evs[2])
	}
	if tr := evs[3].GetToolResult(); tr.GetCallId() != "1:call-1" || tr.GetTool() != "shell" || !tr.GetIsError() {
		t.Errorf("evs[3] = %v, want tool_result 1:call-1/shell is_error=true", evs[3])
	}
	if evs[4].GetOutput().GetText() != "tool-err" {
		t.Errorf("evs[4] = %v, want output tool-err", evs[4])
	}
	if st := evs[5].GetState(); st.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || st.GetError() != "" || st.GetUsage().GetTotalTokens() != 5 {
		t.Errorf("evs[5] = %v, want idle with total_tokens=5", evs[5])
	}

	// Resume strictly after seq 4.
	resumed, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: created.GetId(), SinceSeq: 4})
	if err != nil {
		t.Fatal(err)
	}
	tail := recvUntil(t, resumed, isIdle)
	if len(tail) != 2 || tail[0].GetSeq() != 5 || tail[1].GetSeq() != 6 {
		t.Fatalf("tail = %v, want seq 5 and 6", tail)
	}

	got, err := client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: created.GetId()})
	if err != nil || got.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE {
		t.Fatalf("GetSession = %v, %v; want SESSION_STATE_IDLE", got, err)
	}

	if _, err := client.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: created.GetId()}); err != nil {
		t.Fatal(err)
	}
	closed := recvUntil(t, stream, func(ev *v1alpha1.Event) bool {
		return ev.GetState().GetState() == v1alpha1.SessionState_SESSION_STATE_CLOSED
	})
	if closed[len(closed)-1].GetSeq() != 7 {
		t.Fatalf("closed seq = %d, want 7", closed[len(closed)-1].GetSeq())
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("after SESSION_STATE_CLOSED recv = %v, want EOF", err)
	}
	if _, err := client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: created.GetId()}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetSession after delete = %v, want NotFound", err)
	}
}

func TestValidationAndPerInputPermissionMode(t *testing.T) {
	client, _ := newTestServerWithHarness(t, modeEchoHarness{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const id = "5f0c9d4e-2b1a-4c3d-9e8f-0a1b2c3d4e5f"
	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId: id,
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hi"}},
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("Send to missing session = %v, want NotFound", err)
	}

	sess, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Atespace: "default", SessionId: id})
	if err != nil || sess.GetId() != id {
		t.Fatalf("CreateSession = %v, %v", sess, err)
	}
	if _, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: id}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate CreateSession = %v, want AlreadyExists", err)
	}

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: id})
	if err != nil {
		t.Fatal(err)
	}
	// First turn uses ACCEPT_EDITS; second omits permission_mode and resets to ASK.
	for _, tc := range []struct {
		mode v1alpha1.PermissionMode
		want string
	}{
		{v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS, "accept_edits"},
		{v1alpha1.PermissionMode_PERMISSION_MODE_UNSPECIFIED, "ask"},
	} {
		if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
			SessionId:      id,
			Event:          &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "go"}},
			PermissionMode: tc.mode,
		}); err != nil {
			t.Fatal(err)
		}
		evs := recvUntil(t, stream, isIdle)
		if got := evs[2].GetOutput().GetText(); got != tc.want {
			t.Fatalf("mode %v produced %q, want %q", tc.mode, got, tc.want)
		}
	}

	for name, call := range map[string]func() error{
		"create-non-uuid": func() error {
			_, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: "not-a-uuid"})
			return err
		},
		"create-other-atespace": func() error {
			_, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Atespace: "other"})
			return err
		},
		"send-missing-session-id": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hi"}}})
			return err
		},
		"send-non-uuid": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: "not-a-uuid", Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hi"}}})
			return err
		},
		"send-other-atespace": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{Atespace: "other", SessionId: id, Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hi"}}})
			return err
		},
		"missing-input": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: id})
			return err
		},
		"blank-input": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: id, Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "  "}}})
			return err
		},
		"disallowed-bypass": func() error {
			_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
				SessionId:      id,
				Event:          &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hi"}},
				PermissionMode: v1alpha1.PermissionMode_PERMISSION_MODE_BYPASS,
			})
			return err
		},
		"negative-since": func() error {
			s, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: id, SinceSeq: -1})
			if err != nil {
				return err
			}
			_, err = s.Recv()
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", name, err)
		}
	}
}

func TestPermissionFlow(t *testing.T) {
	client, _ := newTestServerWithHarness(t, askHarness{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: created.GetId(), Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "run it"}}}); err != nil {
		t.Fatal(err)
	}
	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	evs := recvUntil(t, stream, func(ev *v1alpha1.Event) bool {
		return ev.GetPermissionRequest() != nil
	})
	pr := evs[len(evs)-1].GetPermissionRequest().GetRequest()
	if pr.GetTool() != "Bash" || pr.GetInput().AsMap()["command"] != "echo hi" {
		t.Fatalf("permission request = %v", pr)
	}

	got, err := client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: created.GetId()})
	if err != nil || len(got.GetPendingPermissions()) != 1 || got.GetPendingPermissions()[0].GetId() != pr.GetId() {
		t.Fatalf("pending permissions = %v, err = %v", got.GetPendingPermissions(), err)
	}

	if _, err := client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: created.GetId(), Id: pr.GetId()}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unspecified decision = %v, want InvalidArgument", err)
	}
	if _, err := client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{
		SessionId: created.GetId(),
		Id:        "missing",
		Decision:  v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown permission id = %v, want NotFound", err)
	}
	if _, err := client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{
		SessionId: created.GetId(),
		Id:        pr.GetId(),
		Decision:  v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW,
	}); err != nil {
		t.Fatal(err)
	}

	rest := recvUntil(t, stream, isIdle)
	if rest[0].GetPermissionResponse().GetDecision() != v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW {
		t.Fatalf("expected permission response ALLOW, got %v", rest[0])
	}
	if rest[1].GetOutput().GetText() != "allowed" {
		t.Fatalf("expected output allowed, got %v", rest[1])
	}
}

func TestBusyAndCancel(t *testing.T) {
	bh := blockingHarness{started: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(bh.release)
	client, _ := newTestServerWithHarness(t, bh, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: created.GetId(), Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "work"}}}); err != nil {
		t.Fatal(err)
	}
	<-bh.started

	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId: created.GetId(),
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "second"}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("busy send = %v, want FailedPrecondition", err)
	}

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: created.GetId()}); err != nil {
		t.Fatal(err)
	}
	evs := recvUntil(t, stream, isIdle)
	last := evs[len(evs)-1].GetState()
	if last.GetError() != "canceled" {
		t.Fatalf("terminal idle state = %v, want error=canceled", last)
	}

	if _, err := client.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: created.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("idle cancel = %v, want FailedPrecondition", err)
	}
}

func TestCompactSession(t *testing.T) {
	client, _ := newTestServerWithHarness(t, echoHarness{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: created.GetId(), Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hello"}}}); err != nil {
		t.Fatal(err)
	}
	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	recvUntil(t, stream, isIdle)

	resp, err := client.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || resp.GetError() != "" || resp.GetUsage().GetTotalTokens() != 12 {
		t.Fatalf("compaction = %v", resp)
	}
	evs := recvUntil(t, stream, isIdle)
	if len(evs) != 2 {
		t.Fatalf("got %d compaction events (%v), want 2", len(evs), evs)
	}
	if !evs[0].GetState().GetCompaction() || !evs[1].GetState().GetCompaction() || evs[1].GetState().GetUsage().GetTotalTokens() != 12 {
		t.Fatalf("compaction events = %v", evs)
	}
}

func TestGRPCHealth(t *testing.T) {
	_, hc := newTestServerWithHarness(t, echoHarness{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, svc := range []string{"", v1alpha1.AgentService_ServiceDesc.ServiceName} {
		resp, err := hc.Check(ctx, &healthpb.HealthCheckRequest{Service: svc})
		if err != nil || resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Fatalf("health(%q) = %v, %v", svc, resp, err)
		}
	}
}

type namedEchoHarness struct{ name string }

func (h namedEchoHarness) Name() string            { return h.name }
func (h namedEchoHarness) DisplayName() string     { return strings.ToUpper(h.name) }
func (h namedEchoHarness) Binary() (string, error) { return "/bin/echo", nil }
func (h namedEchoHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	emit(harness.Event{Type: harness.EventText, Text: h.name + ":" + string(req.PermissionMode) + ":" + req.Prompt})
	return harness.Result{NativeSessionID: h.name + "-1", Text: h.name + ":" + req.Prompt}, nil
}
func (h namedEchoHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

func TestAgentSelection(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := harness.NewRegistry(namedEchoHarness{"agy"}, namedEchoHarness{"claude"}, namedEchoHarness{"codex"})
	mgr, err := session.NewManager(session.Config{WorkDir: t.TempDir(), Logger: log}, reg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(mgr, Config{Agent: "agy", Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	client := v1alpha1.NewAgentServiceClient(serve(t, s, mgr))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetId()

	// A duplicate create is rejected.
	if _, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: id}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate create = %v, want AlreadyExists", err)
	}

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: id})
	if err != nil {
		t.Fatal(err)
	}

	// Send via gRPC stays on claude and supports per-turn permission_mode.
	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: id, Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "next"}}}); err != nil {
		t.Fatal(err)
	}
	evs := recvUntil(t, stream, isIdle)
	if evs[2].GetOutput().GetText() != "claude:ask:next" {
		t.Fatalf("output = %q, want claude:ask:next", evs[2].GetOutput().GetText())
	}

	if _, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId:      id,
		Event:          &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "edits"}},
		PermissionMode: v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS,
	}); err != nil {
		t.Fatal(err)
	}
	evs = recvUntil(t, stream, isIdle)
	if !strings.HasPrefix(evs[2].GetOutput().GetText(), "claude:accept_edits:") {
		t.Fatalf("output = %q, want claude:accept_edits prefix", evs[2].GetOutput().GetText())
	}

	// CreateSession rejects unknown agents.
	for name, agent := range map[string]string{
		"blank":   " ",
		"unknown": "gpt",
	} {
		if _, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Agent: agent}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateSession agent %s = %v, want InvalidArgument", name, err)
		}
	}
}
