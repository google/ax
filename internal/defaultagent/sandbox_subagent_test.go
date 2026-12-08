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
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/types/known/structpb"
)

type fakeTaskLifecycle struct {
	mu           sync.Mutex
	ensuredTasks []*v1alpha1.Task
	suspended    []string
	deleted      []string
	execReqs     []*runnerexec.Request
	execFn       func(taskName string, req *runnerexec.Request) (*controller.ExecResult, error)
}

func (f *fakeTaskLifecycle) EnsureAndResumeTask(_ context.Context, task *v1alpha1.Task) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensuredTasks = append(f.ensuredTasks, task)
	return nil
}

func (f *fakeTaskLifecycle) SuspendTask(_ context.Context, atespace, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended = append(f.suspended, atespace+"/"+name)
	return nil
}

func (f *fakeTaskLifecycle) DeleteTask(_ context.Context, atespace, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, atespace+"/"+name)
	return nil
}

func (f *fakeTaskLifecycle) ExecInTask(_ context.Context, _, name string, req *runnerexec.Request, _ func(runnerexec.Chunk)) (*controller.ExecResult, error) {
	f.mu.Lock()
	f.execReqs = append(f.execReqs, req)
	fn := f.execFn
	f.mu.Unlock()
	return fn(name, req)
}

func TestSandboxedAgent_MultiTurnHistoryAndAutoSuspend(t *testing.T) {
	ctx := context.Background()
	st := memory.NewStore()

	cfg, err := structpb.NewStruct(map[string]any{
		"bootstrapCommands": []any{"/usr/local/bin/ka-placeholder-proxy"},
		"bootstrapReadyURL": "http://127.0.0.1:16443/version",
		"instructions":      []any{"Focus on namespace demo."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(ctx, &v1alpha1.Model{
		Metadata: &v1alpha1.ObjectMeta{Name: "flash", Atespace: "default"},
		Spec:     &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-3-flash-preview"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAgent(ctx, &v1alpha1.Agent{
		Metadata: &v1alpha1.ObjectMeta{Name: "k8s-cluster-sre", Atespace: "default"},
		Spec: &v1alpha1.AgentSpec{
			DisplayName: "K8s Cluster SRE",
			Description: "Triages unhealthy Kubernetes workloads.",
			Model:       &v1alpha1.ModelRef{Name: "flash"},
			Gateway:     &v1alpha1.GatewayRef{Name: "cluster-gw"},
			Profile: &v1alpha1.Profile{
				Image: "localhost:5001/cluster-agent@sha256:aaa",
				Security: &v1alpha1.SecuritySpec{
					DropAllCapabilities: true,
					RunAsNonRoot:        true,
				},
				ImageVolumes: []*v1alpha1.ImageVolume{{
					Name:      "persona",
					Image:     "localhost:5001/persona@sha256:bbb",
					MountPath: "/etc/kube-agents/persona",
				}},
			},
			Commands:    []string{"core-agent-harness", "--model", "gemini-3-flash-preview", "--persona-dir", "/etc/kube-agents/persona"},
			Env:         []*v1alpha1.EnvVar{{Name: "KUBECONFIG", Value: "/etc/kube-agents/kubeconfig"}},
			Limits:      &v1alpha1.AgentLimits{MaxTurns: 15, ActiveDeadlineSeconds: 180},
			Config:      cfg,
			AutoSuspend: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	turn := 0
	tl := &fakeTaskLifecycle{
		execFn: func(_ string, req *runnerexec.Request) (*controller.ExecResult, error) {
			turn++
			var env harnessEnvelope
			if err := json.Unmarshal([]byte(req.Stdin), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			if req.WaitURL != "http://127.0.0.1:16443/version" {
				t.Errorf("WaitURL = %q, want http://127.0.0.1:16443/version", req.WaitURL)
			}
			if env.MaxTurns != 15 {
				t.Errorf("MaxTurns = %d, want 15", env.MaxTurns)
			}
			if turn == 1 {
				if len(env.History) != 0 {
					t.Errorf("turn 1 history len = %d, want 0", len(env.History))
				}
				return &controller.ExecResult{
					Stdout: strings.Join([]string{
						`{"type":"init","session":"` + env.Session + `","model":"gemini-3-flash-preview"}`,
						`{"type":"tool_call","id":"c1","tool":"bash","input":{"command":"kubectl get pods -n demo"}}`,
						`{"type":"tool_result","id":"c1","tool":"bash","text":"{\"stdout\":\"oom-pod OOMKilled\"}"}`,
						`{"type":"text","text":"Found oom-pod in OOMKilled state."}`,
						`{"type":"event","event":{"id":"ev1","author":"user","content":{"role":"user","parts":[{"text":"triage"}]}}}`,
						`{"type":"event","event":{"id":"ev2","author":"core_agent","content":{"role":"model","parts":[{"text":"Found oom-pod in OOMKilled state."}]}}}`,
						`{"type":"result","text":"Found oom-pod in OOMKilled state.","usage":{"input":1000,"output":50,"cached":200}}`,
					}, "\n") + "\n",
				}, nil
			}
			if len(env.History) != 2 {
				t.Errorf("turn 2 history len = %d, want 2", len(env.History))
			}
			return &controller.ExecResult{
				Stdout: strings.Join([]string{
					`{"type":"init","session":"` + env.Session + `","model":"gemini-3-flash-preview"}`,
					`{"type":"text","text":"Raise memory limit on oom-pod."}`,
					`{"type":"event","event":{"id":"ev3","author":"core_agent","content":{"role":"model","parts":[{"text":"Raise memory limit on oom-pod."}]}}}`,
					`{"type":"result","text":"Raise memory limit on oom-pod.","usage":{"input":1200,"output":30,"cached":900}}`,
				}, "\n") + "\n",
			}, nil
		},
	}

	s := NewServer(&StoreResolver{Store: st}, st, WithTaskLifecycle(tl))
	s.pollInterval = 5 * time.Millisecond
	t.Cleanup(s.wg.Wait)

	// Turn 1
	sess1 := sendToEnd(t, s, &v1alpha1.SendRequest{
		Agent: &v1alpha1.AgentRef{Name: "k8s-cluster-sre"},
		Input: &v1alpha1.InputEvent{Text: "Triage demo"},
	})
	if sess1.GetTaskName() == "" {
		t.Fatal("expected backing TaskName to be set on sandboxed session")
	}
	if got := sess1.GetLastResult().GetOutput(); got != "Found oom-pod in OOMKilled state." {
		t.Fatalf("turn 1 output = %q", got)
	}
	if len(tl.suspended) != 1 || tl.suspended[0] != "default/"+sess1.GetTaskName() {
		t.Fatalf("suspended after turn 1 = %v", tl.suspended)
	}
	if len(tl.ensuredTasks) != 1 || len(tl.ensuredTasks[0].GetSpec().GetProfile().GetImageVolumes()) != 1 {
		t.Fatalf("backing task missing image_volumes: %+v", tl.ensuredTasks)
	}
	if !tl.ensuredTasks[0].GetSpec().GetProfile().GetSecurity().GetDropAllCapabilities() {
		t.Fatal("backing task missing security.drop_all_capabilities")
	}
	if got := tl.ensuredTasks[0].GetSpec().GetCommands(); len(got) != 1 || got[0] != "/usr/local/bin/ka-placeholder-proxy" {
		t.Fatalf("backing task bootstrap commands = %v", got)
	}

	// Turn 2 on same session
	sess2 := sendToEnd(t, s, &v1alpha1.SendRequest{
		Agent:     &v1alpha1.AgentRef{Name: "k8s-cluster-sre"},
		SessionId: sess1.GetId(),
		Input:     &v1alpha1.InputEvent{Text: "What is the fix?"},
	})
	if got := sess2.GetLastResult().GetOutput(); got != "Raise memory limit on oom-pod." {
		t.Fatalf("turn 2 output = %q", got)
	}
	if len(tl.suspended) != 2 {
		t.Fatalf("suspended count after turn 2 = %d, want 2", len(tl.suspended))
	}

	// DeleteSession cleans up backing Task.
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: sess1.GetId()}); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if len(tl.deleted) != 1 || tl.deleted[0] != "default/"+sess1.GetTaskName() {
		t.Fatalf("deleted tasks = %v, want [%s]", tl.deleted, "default/"+sess1.GetTaskName())
	}
}

func TestComposableSubAgentDelegation(t *testing.T) {
	ctx := context.Background()
	st := memory.NewStore()

	for _, m := range []*v1alpha1.Model{
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "flash", Atespace: "default"},
			Spec:     &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-3-flash-preview"},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "test-model", Atespace: "default"},
			Spec:     &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-test"},
		},
	} {
		if err := st.SaveModel(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	// Child agent: sandboxed K8s SRE with cluster gateway and zero-secret boundary.
	if err := st.SaveAgent(ctx, &v1alpha1.Agent{
		Metadata: &v1alpha1.ObjectMeta{Name: "k8s-cluster-sre", Atespace: "default"},
		Spec: &v1alpha1.AgentSpec{
			DisplayName: "K8s Cluster SRE",
			Description: "Inspects live Kubernetes clusters via read-only kubectl.",
			Model:       &v1alpha1.ModelRef{Name: "flash"},
			Gateway:     &v1alpha1.GatewayRef{Name: "cluster-gw"},
			Profile:     &v1alpha1.Profile{Image: "localhost:5001/cluster-agent@sha256:aaa"},
			AutoSuspend: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Parent agent: in-process orchestrator with ZERO cluster gateway, allowed to call k8s-cluster-sre.
	if err := st.SaveAgent(ctx, &v1alpha1.Agent{
		Metadata: &v1alpha1.ObjectMeta{Name: "platform-lead", Atespace: "default"},
		Spec: &v1alpha1.AgentSpec{
			DisplayName: "Platform Lead",
			Description: "Orchestrates specialized sub-agents.",
			Model:       &v1alpha1.ModelRef{Name: "test-model"},
			SubAgents:   []*v1alpha1.AgentRef{{Name: "k8s-cluster-sre"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	tl := &fakeTaskLifecycle{
		execFn: func(_ string, req *runnerexec.Request) (*controller.ExecResult, error) {
			var env harnessEnvelope
			_ = json.Unmarshal([]byte(req.Stdin), &env)
			return &controller.ExecResult{
				Stdout: `{"type":"init","session":"s1","model":"gemini-3-flash-preview"}` + "\n" +
					`{"type":"result","text":"orders-svc has selector mismatch (app=orders-v2 vs app=orders-v1)","usage":{"input":100,"output":20}}` + "\n",
			}, nil
		},
	}

	geminiCalls := 0
	g := &fakeGemini{
		t: t,
		respond: func(body map[string]any) (int, string) {
			geminiCalls++
			if geminiCalls == 1 {
				// Verify call_agent tool was declared to Gemini.
				tools, _ := body["tools"].([]any)
				if len(tools) != 1 {
					t.Errorf("expected 1 tool declaration, got %v", body["tools"])
				}
				return http.StatusOK, `{
					"id": "int-1",
					"status": "requires_action",
					"steps": [
						{"type": "function_call", "id": "fc-1", "name": "call_agent", "arguments": {"agent_name": "k8s-cluster-sre", "prompt": "Check demo services"}}
					],
					"usage": {"total_input_tokens": 50, "total_output_tokens": 20, "total_tokens": 70}
				}`
			}
			// Verify function_result carried the sandboxed child's report back to Gemini.
			raw, _ := json.Marshal(body["input"])
			if !strings.Contains(string(raw), "selector mismatch") {
				t.Errorf("continuation input missing sub-agent output: %s", string(raw))
			}
			return http.StatusOK, `{
				"id": "int-2",
				"status": "completed",
				"steps": [
					{"type": "model_output", "content": [{"type": "text", "text": "Summary from k8s-cluster-sre: fix orders-svc selector to app=orders-v1."}]}
				],
				"usage": {"total_input_tokens": 120, "total_output_tokens": 30, "total_tokens": 150}
			}`
		},
	}

	resolver := &StoreResolver{
		Store: st,
		Secret: func(_ context.Context, _, _, _ string) (string, error) {
			return "parent-key", nil
		},
	}
	s := NewServer(resolver, st,
		WithBaseURL("https://gemini.test"),
		WithHTTPClient(&http.Client{Transport: g}),
		WithTaskLifecycle(tl),
	)
	s.pollInterval = 5 * time.Millisecond
	t.Cleanup(s.wg.Wait)

	sess := sendToEnd(t, s, &v1alpha1.SendRequest{
		Agent: &v1alpha1.AgentRef{Name: "platform-lead"},
		Input: &v1alpha1.InputEvent{Text: "Why is demo broken?"},
	})
	if sess.GetLastResult().GetStatus() != v1alpha1.Status_STATUS_COMPLETED {
		t.Fatalf("status = %s, err = %s", sess.GetLastResult().GetStatus(), sess.GetLastResult().GetError())
	}
	if !strings.Contains(sess.GetLastResult().GetOutput(), "orders-svc selector") {
		t.Fatalf("unexpected synthesized output: %q", sess.GetLastResult().GetOutput())
	}
	if geminiCalls != 2 {
		t.Errorf("geminiCalls = %d, want 2", geminiCalls)
	}
	if len(tl.ensuredTasks) != 1 || len(tl.suspended) != 1 {
		t.Errorf("child sandbox lifecycle: ensured=%d suspended=%d, want 1/1", len(tl.ensuredTasks), len(tl.suspended))
	}
	rec := getRecord(t, s, sess.GetId())
	var sawToolUse, sawToolResult bool
	for _, ev := range rec.Events {
		if tu := ev.GetToolUse(); tu != nil && tu.GetTool() == "call_agent" {
			sawToolUse = true
		}
		if tr := ev.GetToolResult(); tr != nil && tr.GetTool() == "call_agent" {
			sawToolResult = true
		}
	}
	if !sawToolUse || !sawToolResult {
		t.Errorf("expected call_agent ToolUse and ToolResult events, got sawToolUse=%v sawToolResult=%v", sawToolUse, sawToolResult)
	}
}
