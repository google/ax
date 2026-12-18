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
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	uharness "github.com/google/ax/internal/uniharness/harness"
	userver "github.com/google/ax/internal/uniharness/server"
	usession "github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type fakeTaskLifecycle struct {
	mu        sync.Mutex
	tasks     map[string]*v1alpha1.Task
	states    map[string]v1alpha1.TaskState
	gateways  map[string]*v1alpha1.Gateway
	resumed   map[string]int
	suspended map[string]int
	deleted   map[string]int
}

func newFakeTaskLifecycle() *fakeTaskLifecycle {
	return &fakeTaskLifecycle{
		tasks:     make(map[string]*v1alpha1.Task),
		states:    make(map[string]v1alpha1.TaskState),
		gateways:  make(map[string]*v1alpha1.Gateway),
		resumed:   make(map[string]int),
		suspended: make(map[string]int),
		deleted:   make(map[string]int),
	}
}

func (f *fakeTaskLifecycle) CreateTask(_ context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := req.GetTask()
	key := t.GetMetadata().GetAtespace() + "/" + t.GetMetadata().GetName()
	f.tasks[key] = t
	f.states[key] = v1alpha1.TaskState_TASK_STATE_SUSPENDED
	return t, nil
}

func (f *fakeTaskLifecycle) GetTask(_ context.Context, req *v1alpha1.GetTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	if f.tasks[key] == nil {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	return &v1alpha1.Task{Status: &v1alpha1.TaskStatus{State: f.states[key]}}, nil
}

func (f *fakeTaskLifecycle) ResumeTask(_ context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	f.states[key] = v1alpha1.TaskState_TASK_STATE_RUNNING
	f.resumed[key]++
	return f.tasks[key], nil
}

func (f *fakeTaskLifecycle) SuspendTask(_ context.Context, req *v1alpha1.SuspendTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	f.states[key] = v1alpha1.TaskState_TASK_STATE_SUSPENDED
	f.suspended[key]++
	return f.tasks[key], nil
}

func (f *fakeTaskLifecycle) DeleteTask(_ context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	delete(f.tasks, key)
	f.deleted[key]++
	return &emptypb.Empty{}, nil
}

func (f *fakeTaskLifecycle) GetGateway(_ context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	gw, ok := f.gateways[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	return gw, nil
}

func (f *fakeTaskLifecycle) CreateGateway(_ context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gw := req.GetGateway()
	key := gw.GetMetadata().GetAtespace() + "/" + gw.GetMetadata().GetName()
	f.gateways[key] = gw
	return gw, nil
}

type stubHarness struct{}

func (stubHarness) Name() string            { return "stub" }
func (stubHarness) DisplayName() string     { return "Stub" }
func (stubHarness) Binary() (string, error) { return "/bin/true", nil }
func (stubHarness) Run(ctx context.Context, req uharness.Request, emit func(uharness.Event)) (uharness.Result, error) {
	if req.Prompt == "block" {
		<-ctx.Done()
		return uharness.Result{}, ctx.Err()
	}
	out := "echo:" + req.Prompt
	if req.Model != "" {
		out += ":" + req.Model
	}
	emit(uharness.Event{Type: uharness.EventText, Text: out})
	return uharness.Result{NativeSessionID: "stub-cli-session", Text: out}, nil
}
func (stubHarness) Compact(ctx context.Context, req uharness.Request, _ func(uharness.Event)) (uharness.Result, error) {
	if req.Model == "blocking-compact" {
		<-ctx.Done()
		return uharness.Result{}, ctx.Err()
	}
	return uharness.Result{NativeSessionID: "stub-cli-session"}, nil
}

func startTestUniharness(t *testing.T) string {
	t.Helper()
	reg := uharness.NewRegistry(stubHarness{})
	mgr, err := usession.NewManager(usession.Config{WorkDir: t.TempDir()}, reg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	api, err := userver.New(mgr, userver.Config{Agent: "stub"})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = api.GRPCServer().Serve(lis) }()
	t.Cleanup(api.GRPCServer().Stop)
	return lis.Addr().String()
}

func newTestServer(t *testing.T) (*UniharnessServer, *fakeTaskLifecycle) {
	t.Helper()
	addr := startTestUniharness(t)
	st := memory.NewStore()
	tasks := newFakeTaskLifecycle()
	srv := NewUniharnessServer(st, tasks, UniharnessOptions{
		Image:        "localhost:5001/uniharness@sha256:0000000000000000000000000000000000000000000000000000000000000000",
		PollInterval: 20 * time.Millisecond,
		DialActor: func(_ context.Context, _, _ string) (v1alpha1.AgentServiceClient, func(), error) {
			conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				return nil, nil, err
			}
			return v1alpha1.NewAgentServiceClient(conn), func() { _ = conn.Close() }, nil
		},
	})
	t.Cleanup(srv.Close)
	return srv, tasks
}

func TestUniharnessServer_Lifecycle(t *testing.T) {
	srv, tasks := newTestServer(t)

	ctx := context.Background()
	sess, err := srv.CreateSession(ctx, &v1alpha1.CreateSessionRequest{
		Gateway: &v1alpha1.GatewayRef{Name: "custom-gw"},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	taskKey := "default/" + SessionTaskName(sess.GetId())
	if tasks.tasks[taskKey] == nil {
		t.Fatalf("expected Task %s to be created", taskKey)
	}
	if got := tasks.tasks[taskKey].GetSpec().GetGateway().GetName(); got != "custom-gw" {
		t.Fatalf("task gateway = %q, want custom-gw", got)
	}
	if tasks.gateways["default/"+supportedAgents[defaultAgentName].gatewayName] != nil {
		t.Fatalf("did not expect default gateway to be created when CreateSession specifies gateway")
	}
	if tasks.resumed[taskKey] != 0 {
		t.Fatalf("CreateSession should not resume Task yet, resumed=%d", tasks.resumed[taskKey])
	}

	// First Send resumes the Task, persists events, and suspends once idle.
	if _, err := srv.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId: sess.GetId(),
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "hello"}},
	}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	events := idleEvents(t, srv, sess.Id)
	var sawOutput bool
	for _, ev := range events {
		if ev.GetOutput().GetText() == "echo:hello" {
			sawOutput = true
		}
	}
	if !sawOutput {
		t.Fatalf("expected persisted output event echo:hello, got %v", events)
	}

	// Second Send resumes the suspended Task again.
	if _, err := srv.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId: sess.GetId(),
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "again"}},
	}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	if tasks.resumed[taskKey] != 2 {
		t.Errorf("resumed = %d, want 2", tasks.resumed[taskKey])
	}
	idleEvents(t, srv, sess.Id)
	if tasks.suspended[taskKey] != 2 {
		t.Fatalf("suspended = %d, want 2", tasks.suspended[taskKey])
	}

	// DeleteSession deletes the backing Task and removes the session.
	if _, err := srv.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: sess.GetId()}); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if tasks.deleted[taskKey] != 1 {
		t.Errorf("deleted = %d, want 1", tasks.deleted[taskKey])
	}
	if tasks.tasks[taskKey] != nil {
		t.Errorf("expected task %s to be deleted", taskKey)
	}
	if _, err := srv.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: sess.GetId()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetSession after delete = %v, want NotFound", err)
	}
}

func TestUniharnessServer_Agents(t *testing.T) {
	st := memory.NewStore()
	tasks := newFakeTaskLifecycle()
	srv := NewUniharnessServer(st, tasks, UniharnessOptions{
		Image: "localhost:5001/uniharness@sha256:0000000000000000000000000000000000000000000000000000000000000000",
	})
	defer srv.Close()

	ctx := context.Background()
	cases := []struct {
		reqAgent    string
		wantAgent   string
		wantEnv     string
		wantGateway string
	}{
		{reqAgent: "", wantAgent: "agy", wantEnv: "GEMINI_API_KEY", wantGateway: "uniharness-gemini"},
		{reqAgent: "agy", wantAgent: "agy", wantEnv: "GEMINI_API_KEY", wantGateway: "uniharness-gemini"},
		{reqAgent: "claude", wantAgent: "claude", wantEnv: "ANTHROPIC_API_KEY", wantGateway: "uniharness-anthropic"},
		{reqAgent: "codex", wantAgent: "codex", wantEnv: "OPENAI_API_KEY", wantGateway: "uniharness-openai"},
	}
	for _, tc := range cases {
		sess, err := srv.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Agent: tc.reqAgent})
		if err != nil {
			t.Fatalf("CreateSession(agent=%q): %v", tc.reqAgent, err)
		}
		taskKey := "default/" + SessionTaskName(sess.GetId())
		task := tasks.tasks[taskKey]
		if task == nil {
			t.Fatalf("agent=%q: task not created", tc.reqAgent)
		}
		if got := task.GetSpec().GetGateway().GetName(); got != tc.wantGateway {
			t.Errorf("agent=%q: gateway = %q, want %q", tc.reqAgent, got, tc.wantGateway)
		}
		if len(task.GetSpec().GetEnv()) != 1 || task.GetSpec().GetEnv()[0].GetName() != tc.wantEnv {
			t.Errorf("agent=%q: env = %v, want %s", tc.reqAgent, task.GetSpec().GetEnv(), tc.wantEnv)
		}
		var sawAgentFlag bool
		cmds := task.GetSpec().GetCommands()
		for i := 0; i+1 < len(cmds); i++ {
			if cmds[i] == "-agent" && cmds[i+1] == tc.wantAgent {
				sawAgentFlag = true
			}
		}
		if !sawAgentFlag {
			t.Errorf("agent=%q: commands %v missing -agent %s", tc.reqAgent, cmds, tc.wantAgent)
		}
	}

	if _, err := srv.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Agent: "unknown"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateSession(agent=unknown) = %v, want InvalidArgument", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func testSession(t *testing.T, srv *UniharnessServer, req *v1alpha1.CreateSessionRequest) string {
	t.Helper()
	sess, err := srv.CreateSession(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return sess.Id
}

func sendInput(t *testing.T, srv *UniharnessServer, id, text string) {
	t.Helper()
	if _, err := srv.SendEvents(t.Context(), &v1alpha1.SendEventsRequest{SessionId: id, Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: text}}}); err != nil {
		t.Fatal(err)
	}
}

func idleEvents(t *testing.T, srv *UniharnessServer, id string) []*v1alpha1.Event {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool {
		rec, err := srv.store.GetSession(t.Context(), "default", id)
		return err == nil && rec.Session.State == v1alpha1.SessionState_SESSION_STATE_IDLE
	}, "session to become idle")
	events, err := srv.store.ListSessionEvents(t.Context(), "default", id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestSessionOptions(t *testing.T) {
	srv, tasks := newTestServer(t)
	for _, req := range []*v1alpha1.CreateSessionRequest{
		{Atespace: "other"}, {Atespace: "other", Gateway: &v1alpha1.GatewayRef{Name: "custom"}},
		{Model: "--invalid"}, {Model: "bad id"},
		{Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: "-1"}}},
		{Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Memory: "0"}}},
	} {
		if _, err := srv.CreateSession(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateSession(%v): %v", req, err)
		}
	}
	if len(tasks.tasks)+len(tasks.gateways) != 0 {
		t.Fatal("invalid requests created resources")
	}
	for _, tc := range []struct{ cpu, mem, wantCPU, wantMem string }{
		{"", "", "2", "4Gi"}, {"500m", "", "500m", "4Gi"}, {"", "8Gi", "2", "8Gi"}, {"1", "2Gi", "1", "2Gi"},
	} {
		req := &v1alpha1.CreateSessionRequest{Model: "test-model"}
		if tc.cpu != "" || tc.mem != "" {
			req.Resources = &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: tc.cpu, Memory: tc.mem}}
		}
		id := testSession(t, srv, req)
		limits := tasks.tasks["default/"+SessionTaskName(id)].Spec.Profile.GetResources().GetLimits()
		if limits.GetCpu() != tc.wantCPU || limits.GetMemory() != tc.wantMem {
			t.Fatalf("limits=%v, want %s/%s", limits, tc.wantCPU, tc.wantMem)
		}
		sendInput(t, srv, id, "check")
		events := idleEvents(t, srv, id)
		if len(events) != 4 || events[2].GetOutput().GetText() != "echo:check:test-model" {
			t.Fatalf("model not forwarded: %v", events)
		}
	}
}

func TestCompactThenSend(t *testing.T) {
	srv, tasks := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	sendInput(t, srv, id, "first")
	idleEvents(t, srv, id)
	if _, err := srv.CompactSession(t.Context(), &v1alpha1.CompactSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	sendInput(t, srv, id, "second")
	events := idleEvents(t, srv, id)
	if len(events) != 10 || !events[4].GetState().GetCompaction() || !events[5].GetState().GetCompaction() || events[8].GetOutput().GetText() != "echo:second" {
		t.Fatalf("events: %v", events)
	}
	if got := tasks.suspended["default/"+SessionTaskName(id)]; got != 3 {
		t.Fatalf("suspends=%d, want 3", got)
	}
}

func TestBusyCompaction(t *testing.T) {
	srv, tasks := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	sendInput(t, srv, id, "block")
	if _, err := srv.CompactSession(t.Context(), &v1alpha1.CompactSessionRequest{SessionId: id}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("compact: %v", err)
	}
	key := "default/" + SessionTaskName(id)
	if tasks.resumed[key] != 1 || tasks.suspended[key] != 0 {
		t.Fatal("compaction touched the active task")
	}
	if _, err := srv.CancelSession(t.Context(), &v1alpha1.CancelSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	idleEvents(t, srv, id)
}

type resetClient struct {
	v1alpha1.AgentServiceClient
	reset func() error
}
type resetStream struct {
	grpc.ServerStreamingClient[v1alpha1.Event]
	reset    func() error
	received bool
}

func (c resetClient) StreamEvents(ctx context.Context, req *v1alpha1.StreamEventsRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[v1alpha1.Event], error) {
	stream, err := c.AgentServiceClient.StreamEvents(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	return &resetStream{ServerStreamingClient: stream, reset: c.reset}, nil
}

func (s *resetStream) Recv() (*v1alpha1.Event, error) {
	if s.received {
		if err := s.reset(); err != nil {
			return nil, err
		}
	}
	s.received = true
	return s.ServerStreamingClient.Recv()
}

func resetOnce(srv *UniharnessServer, reset func() error) {
	dial := srv.dial
	var broken atomic.Bool
	srv.dial = func(ctx context.Context, space, name string) (v1alpha1.AgentServiceClient, func(), error) {
		client, closeFn, err := dial(ctx, space, name)
		return resetClient{client, func() error {
			if broken.CompareAndSwap(false, true) {
				return reset()
			}
			return nil
		}}, closeFn, err
	}
}

func TestStreamReconnect(t *testing.T) {
	for _, err := range []error{io.EOF, status.Error(codes.Unavailable, "reset")} {
		t.Run(err.Error(), func(t *testing.T) {
			srv, _ := newTestServer(t)
			resetOnce(srv, func() error { return err })
			id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
			sendInput(t, srv, id, "first")
			events := idleEvents(t, srv, id)
			if len(events) != 4 || events[2].GetOutput().GetText() != "echo:first" {
				t.Fatalf("events after reset: %v", events)
			}
			sendInput(t, srv, id, "second")
			if got := idleEvents(t, srv, id); len(got) != 8 {
				t.Fatalf("second turn: %v", got)
			}
		})
	}
}

func TestInterruptedTask(t *testing.T) {
	srv, tasks := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	key := "default/" + SessionTaskName(id)
	resetOnce(srv, func() error {
		tasks.mu.Lock()
		tasks.states[key] = v1alpha1.TaskState_TASK_STATE_SUSPENDED
		tasks.mu.Unlock()
		return io.EOF
	})
	sendInput(t, srv, id, "block")
	events := idleEvents(t, srv, id)
	if len(events) != 2 || events[1].GetState().GetError() == "" || tasks.resumed[key] != 1 {
		t.Fatalf("interruption: %v", events)
	}
	sendInput(t, srv, id, "next")
	events = idleEvents(t, srv, id)
	if len(events) != 6 || events[4].GetOutput().GetText() != "echo:next" {
		t.Fatalf("next turn: %v", events)
	}
}

func TestRecoverUsesLiveTaskState(t *testing.T) {
	srv, tasks := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	key := "default/" + SessionTaskName(id)
	if err := srv.store.SaveTask(t.Context(), tasks.tasks[key]); err != nil {
		t.Fatal(err)
	}
	tasks.states[key] = v1alpha1.TaskState_TASK_STATE_RUNNING
	if err := srv.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tasks.suspended[key] != 1 {
		t.Fatal("did not suspend live task for idle session")
	}
}

func TestRunningCompaction(t *testing.T) {
	srv, _ := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{Model: "blocking-compact"})
	sendInput(t, srv, id, "first")
	idleEvents(t, srv, id)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := srv.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: id})
		done <- err
	}()
	waitFor(t, 3*time.Second, func() bool {
		evs, _ := srv.store.ListSessionEvents(ctx, "default", id, 4)
		return len(evs) == 1 && evs[0].GetState().GetCompaction()
	}, "compaction start event")
	if _, err := srv.SendEvents(ctx, &v1alpha1.SendEventsRequest{SessionId: id, Event: &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: "overlap"}}}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("overlapping send: %v", err)
	}
	if _, err := srv.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	events := idleEvents(t, srv, id)
	if len(events) != 6 || !events[5].GetState().GetCompaction() || events[5].GetState().GetError() == "" {
		t.Fatalf("events: %v", events)
	}
}

// failOutputStore loses one write before or immediately after commit.
type failOutputStore struct {
	store.Store
	committed bool
	failed    atomic.Bool
}

func (s *failOutputStore) UpdateSession(ctx context.Context, rec *store.SessionRecord, events []*v1alpha1.Event, state []byte) error {
	if len(events) == 1 && events[0].GetOutput() != nil && s.failed.CompareAndSwap(false, true) {
		if s.committed {
			copyRec := *rec
			if err := s.Store.UpdateSession(ctx, &copyRec, events, state); err != nil {
				return err
			}
		}
		return io.ErrUnexpectedEOF
	}
	return s.Store.UpdateSession(ctx, rec, events, state)
}

func TestReconnectAfterStoreError(t *testing.T) {
	for _, committed := range []bool{false, true} {
		srv, _ := newTestServer(t)
		st := &failOutputStore{Store: srv.store, committed: committed}
		srv.store = st
		id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
		sendInput(t, srv, id, "test")
		events := idleEvents(t, srv, id)
		if !st.failed.Load() || len(events) != 4 || events[2].GetOutput().GetText() != "echo:test" {
			t.Fatalf("committed=%v, events=%v", committed, events)
		}
	}
}

func TestRecoverRunningWithIndependentCursor(t *testing.T) {
	srv, tasks := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	ctx := t.Context()
	key := "default/" + SessionTaskName(id)
	if err := srv.store.SaveTask(ctx, tasks.tasks[key]); err != nil {
		t.Fatal(err)
	}
	// A local event has no counterpart in the harness log.
	rec, err := srv.store.GetSession(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.UpdateSession(ctx, rec, []*v1alpha1.Event{{Type: &v1alpha1.Event_Error{Error: &v1alpha1.ErrorEvent{Text: "local"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	sendInput(t, srv, id, "block")
	waitFor(t, time.Second, func() bool {
		events, _ := srv.store.ListSessionEvents(ctx, "default", id, 0)
		return len(events) == 3
	}, "input persisted")
	srv.Close()
	if _, err := srv.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	restarted := NewUniharnessServer(srv.store, tasks, UniharnessOptions{DialActor: srv.dial, Image: srv.image})
	defer restarted.Close()
	if err := restarted.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	events := idleEvents(t, restarted, id)
	if len(events) != 4 || events[3].GetState().GetError() != "canceled" {
		t.Fatalf("replayed events: %v", events)
	}
	sess, err := restarted.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: id})
	if err != nil || sess.GetLastSeq() != 4 {
		t.Fatalf("session: %v, %v", sess, err)
	}
}

func TestRejectedCompaction(t *testing.T) {
	srv, _ := newTestServer(t)
	id := testSession(t, srv, &v1alpha1.CreateSessionRequest{})
	if _, err := srv.CompactSession(t.Context(), &v1alpha1.CompactSessionRequest{SessionId: id}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("compact empty session: %v", err)
	}
	sendInput(t, srv, id, "first")
	if events := idleEvents(t, srv, id); len(events) != 4 || events[2].GetOutput().GetText() != "echo:first" {
		t.Fatalf("events: %v", events)
	}
}
