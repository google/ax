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
	"net/http"
	"sync"
	"testing"

	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type fakeTaskLifecycle struct {
	mu       sync.Mutex
	tasks    map[string]*v1alpha1.Task
	resumed  map[string]int
	deleted  []string
	gateways map[string]*v1alpha1.Gateway
}

func newFakeTaskLifecycle() *fakeTaskLifecycle {
	return &fakeTaskLifecycle{
		tasks:    make(map[string]*v1alpha1.Task),
		resumed:  make(map[string]int),
		gateways: make(map[string]*v1alpha1.Gateway),
	}
}

func (f *fakeTaskLifecycle) CreateTask(_ context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetTask().GetMetadata().GetAtespace() + "/" + req.GetTask().GetMetadata().GetName()
	f.tasks[key] = req.GetTask()
	return req.GetTask(), nil
}

func (f *fakeTaskLifecycle) ResumeTask(_ context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	f.resumed[key]++
	return f.tasks[key], nil
}

func (f *fakeTaskLifecycle) DeleteTask(_ context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	if _, ok := f.tasks[key]; !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	delete(f.tasks, key)
	f.deleted = append(f.deleted, key)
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
	key := req.GetGateway().GetMetadata().GetAtespace() + "/" + req.GetGateway().GetMetadata().GetName()
	f.gateways[key] = req.GetGateway()
	return req.GetGateway(), nil
}

func TestTaskServer_PerSessionTaskAndCleanup(t *testing.T) {
	ctx := context.Background()
	st := memory.NewStore()
	if err := st.SaveAgent(ctx, &v1alpha1.Agent{
		Metadata: &v1alpha1.ObjectMeta{Name: "bot", Atespace: "default"},
		Spec: &v1alpha1.AgentSpec{
			Model:   &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-4-hydrogen"},
			Gateway: &v1alpha1.GatewayRef{Name: "bot-gw"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Start an in-process backend defaultagent.Server to stand in for the Task's ax-default-agent.
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, twoStepReply)}
	backendSrv := NewServer(staticResolver{
		"default/bot": {Model: "gemini-4-hydrogen", APIKey: "k"},
		"default/":    {Model: "gemini-4-hydrogen", APIKey: "k"},
	}, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcSrv := grpc.NewServer()
	v1alpha1.RegisterAgentServiceServer(grpcSrv, backendSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	fakeTasks := newFakeTaskLifecycle()
	ts := NewTaskServer(
		&StoreResolver{Store: st, Secret: func(context.Context, string, string, string) (string, error) { return "test-key", nil }},
		st,
		fakeTasks,
		TaskServerOptions{
			Image: "localhost:5001/ax-default-agent@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			DialActor: func(_ context.Context, _, _ string) (v1alpha1.AgentServiceClient, func(), error) {
				conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return nil, nil, err
				}
				return v1alpha1.NewAgentServiceClient(conn), func() { _ = conn.Close() }, nil
			},
		},
	)

	// Two sessions for "bot" get two distinct Tasks.
	s1, err := ts.Send(ctx, &v1alpha1.SendRequest{
		Agent: &v1alpha1.AgentRef{Name: "bot"},
		Input: &v1alpha1.InputEvent{Text: "Hello 1"},
	})
	if err != nil {
		t.Fatalf("Send s1: %v", err)
	}
	s2, err := ts.Send(ctx, &v1alpha1.SendRequest{
		Agent: &v1alpha1.AgentRef{Name: "bot"},
		Input: &v1alpha1.InputEvent{Text: "Hello 2"},
	})
	if err != nil {
		t.Fatalf("Send s2: %v", err)
	}
	if s1.GetId() == s2.GetId() {
		t.Fatalf("expected distinct session IDs, both were %q", s1.GetId())
	}

	task1Key := "default/" + SessionTaskName(s1.GetId())
	task2Key := "default/" + SessionTaskName(s2.GetId())
	if fakeTasks.tasks[task1Key] == nil || fakeTasks.tasks[task2Key] == nil {
		t.Fatalf("expected tasks %s and %s to be created, got %v", task1Key, task2Key, fakeTasks.tasks)
	}
	if got := fakeTasks.tasks[task1Key].GetSpec().GetGateway().GetName(); got != "bot-gw" {
		t.Errorf("task1 gateway = %q, want bot-gw", got)
	}

	// Default unnamed agent auto-creates ax-default-agent-gw and its own Task.
	sDef, err := ts.Send(ctx, &v1alpha1.SendRequest{
		Input: &v1alpha1.InputEvent{Text: "Hello default"},
	})
	if err != nil {
		t.Fatalf("Send default: %v", err)
	}
	taskDefKey := "default/" + SessionTaskName(sDef.GetId())
	if fakeTasks.gateways["default/"+defaultAgentGatewayName] == nil {
		t.Errorf("expected default gateway %s to be created", defaultAgentGatewayName)
	}
	if got := fakeTasks.tasks[taskDefKey].GetSpec().GetGateway().GetName(); got != defaultAgentGatewayName {
		t.Errorf("default agent task gateway = %q, want %s", got, defaultAgentGatewayName)
	}

	// DeleteSession deletes that session's Task.
	if _, err := ts.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: s1.GetId()}); err != nil {
		t.Fatalf("DeleteSession s1: %v", err)
	}
	if fakeTasks.tasks[task1Key] != nil {
		t.Errorf("expected task %s to be deleted after DeleteSession", task1Key)
	}
	if fakeTasks.tasks[task2Key] == nil {
		t.Errorf("expected task %s to remain after deleting s1", task2Key)
	}

	// DeleteAgentSessions deletes all remaining Tasks for "bot" (s2) but leaves default agent's Task untouched.
	if err := ts.DeleteAgentSessions(ctx, "default", "bot"); err != nil {
		t.Fatalf("DeleteAgentSessions: %v", err)
	}
	if fakeTasks.tasks[task2Key] != nil {
		t.Errorf("expected task %s to be deleted after DeleteAgentSessions", task2Key)
	}
	if fakeTasks.tasks[taskDefKey] == nil {
		t.Errorf("expected default agent task %s to remain untouched", taskDefKey)
	}
}
