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
	"net"
	"sync"
	"testing"
	"time"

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
	gateways  map[string]*v1alpha1.Gateway
	resumed   map[string]int
	suspended map[string]int
	deleted   map[string]int
}

func newFakeTaskLifecycle() *fakeTaskLifecycle {
	return &fakeTaskLifecycle{
		tasks:     make(map[string]*v1alpha1.Task),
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
	return t, nil
}

func (f *fakeTaskLifecycle) ResumeTask(_ context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	f.resumed[key]++
	return f.tasks[key], nil
}

func (f *fakeTaskLifecycle) SuspendTask(_ context.Context, req *v1alpha1.SuspendTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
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
func (stubHarness) Run(_ context.Context, req uharness.Request, emit func(uharness.Event)) (uharness.Result, error) {
	out := "echo:" + req.Prompt
	emit(uharness.Event{Type: uharness.EventText, Text: out})
	return uharness.Result{NativeSessionID: "stub-cli-session", Text: out}, nil
}
func (stubHarness) Compact(_ context.Context, _ uharness.Request, _ func(uharness.Event)) (uharness.Result, error) {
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
	api, err := userver.New(mgr, userver.Config{Agent: "stub", DisallowUI: true})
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

func TestUniharnessServer_Lifecycle(t *testing.T) {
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
	defer srv.Close()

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
	if _, err := srv.Send(ctx, &v1alpha1.SendRequest{
		SessionId: sess.GetId(),
		Input:     &v1alpha1.InputEvent{Text: "hello"},
	}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		tasks.mu.Lock()
		defer tasks.mu.Unlock()
		return tasks.suspended[taskKey] >= 1
	}, "task to suspend after going idle")

	events, err := st.ListSessionEvents(ctx, "default", sess.GetId(), 0)
	if err != nil {
		t.Fatalf("ListSessionEvents: %v", err)
	}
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
	if _, err := srv.Send(ctx, &v1alpha1.SendRequest{
		SessionId: sess.GetId(),
		Input:     &v1alpha1.InputEvent{Text: "again"},
	}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	if tasks.resumed[taskKey] != 2 {
		t.Errorf("resumed = %d, want 2", tasks.resumed[taskKey])
	}
	waitFor(t, 5*time.Second, func() bool {
		tasks.mu.Lock()
		defer tasks.mu.Unlock()
		return tasks.suspended[taskKey] >= 2
	}, "task to suspend after second turn")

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
