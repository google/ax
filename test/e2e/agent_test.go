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

package e2e_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/ax/internal/defaultagent"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The fixture image runs ax-server uniharness with a local agy ACP peer.
// No API key or provider access is needed.
func newAgentSession(t *testing.T, ctx context.Context) string {
	t.Helper()
	gw := uniqueName("agent")
	env.deleteOnCleanup(t, defaultAtespace, "gateway", gw)
	env.create(t, defaultAtespace, renderYAML(t, gatewayCRUDManifest, map[string]string{
		"Name": gw, "Atespace": defaultAtespace, "Host": "unused.example.com",
	}))
	session, err := env.AgentClient.CreateSession(ctx, &v1alpha1.CreateSessionRequest{
		Agent: "agy", Model: "test-model", Gateway: &v1alpha1.GatewayRef{Name: gw},
		Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: "1", Memory: "1Gi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := session.GetId()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := env.AgentClient.DeleteSession(cleanup, &v1alpha1.DeleteSessionRequest{SessionId: id}); err != nil {
			t.Errorf("DeleteSession: %v", err)
		}
	})
	task := env.getTask(t, defaultAtespace, defaultagent.SessionTaskName(id))
	assertState(t, task, v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	limits := task.GetSpec().GetProfile().GetResources().GetLimits()
	if limits.GetCpu() != "1" || limits.GetMemory() != "1Gi" {
		t.Fatalf("session limits: %v", limits)
	}
	return id
}

func agentSend(t *testing.T, ctx context.Context, id, text string) {
	t.Helper()
	_, err := env.AgentClient.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		SessionId: id,
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: text}},
	})
	if err != nil {
		t.Fatalf("SendEvents(%q): %v", text, err)
	}
}

// Follow just one operation, resuming from the last public sequence.
func agentEvents(t *testing.T, ctx context.Context, id string, since int64, untilOutput bool) ([]*v1alpha1.Event, int64) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := env.AgentClient.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: id, SinceSeq: since})
	if err != nil {
		t.Fatal(err)
	}
	var events []*v1alpha1.Event
	for {
		ev, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream after seq %d: %v", since, err)
		}
		if ev.Seq != since+1 {
			t.Fatalf("seq %d after %d", ev.Seq, since)
		}
		events = append(events, ev)
		since = ev.Seq
		if ev.GetState().GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE || (untilOutput && ev.GetOutput() != nil) {
			return events, since
		}
	}
}

func checkAgentTurn(t *testing.T, ctx context.Context, id, text string, since int64) int64 {
	t.Helper()
	agentSend(t, ctx, id, text)
	events, last := agentEvents(t, ctx, id, since, false)
	if len(events) != 4 || events[0].GetState().GetState() != v1alpha1.SessionState_SESSION_STATE_RUNNING ||
		events[1].GetInput().GetText() != text || events[2].GetOutput().GetText() != "test-model:"+text ||
		events[3].GetState().GetError() != "" {
		t.Fatalf("unexpected %q turn: %v", text, events)
	}
	assertState(t, env.getTask(t, defaultAtespace, defaultagent.SessionTaskName(id)), v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	return last
}

func TestE2E_AgentCompaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	id := newAgentSession(t, ctx)
	seq := checkAgentTurn(t, ctx, id, "before", 0)
	resp, err := env.AgentClient.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: id})
	if err != nil || resp.GetError() != "" {
		t.Fatalf("CompactSession: %v, %v", resp, err)
	}
	events, seq := agentEvents(t, ctx, id, seq, false)
	if len(events) != 2 || events[0].GetState().GetState() != v1alpha1.SessionState_SESSION_STATE_RUNNING ||
		!events[0].GetState().GetCompaction() || !events[1].GetState().GetCompaction() || events[1].GetState().GetError() != "" {
		t.Fatalf("unexpected compaction: %v", events)
	}
	checkAgentTurn(t, ctx, id, "after", seq)
}

func TestE2E_AgentInterruptedInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	id := newAgentSession(t, ctx)
	agentSend(t, ctx, id, "block")
	events, seq := agentEvents(t, ctx, id, 0, true)
	if events[len(events)-1].GetOutput().GetText() != "started" {
		t.Fatalf("input did not start: %v", events)
	}
	if _, err := env.AgentClient.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: id}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("busy compaction: %v", err)
	}
	name := defaultagent.SessionTaskName(id)
	assertState(t, env.getTask(t, defaultAtespace, name), v1alpha1.TaskState_TASK_STATE_RUNNING)
	env.mustRunAX(t, defaultAtespace, "suspend", "task", name)
	events, seq = agentEvents(t, ctx, id, seq, false)
	if events[len(events)-1].GetState().GetError() == "" {
		t.Fatalf("missing interruption error: %v", events)
	}
	assertState(t, env.getTask(t, defaultAtespace, name), v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	checkAgentTurn(t, ctx, id, "restored", seq)
}

func TestE2E_AgentAtespace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	id := uuid.NewString()
	space := uniqueName("unsupported")
	if _, err := env.AgentClient.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Atespace: space, SessionId: id}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("non-default atespace: %v", err)
	}
	if _, err := env.AXClient.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: space, Name: defaultagent.SessionTaskName(id)}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetTask after rejection: %v", err)
	}
}

// Cross the router's five-minute timeout without slowing down every PR run.
func TestE2E_AgentLongInput(t *testing.T) {
	if os.Getenv("AX_E2E_LONG") != "true" {
		t.Skip("set AX_E2E_LONG=true to exercise the router timeout")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	id := newAgentSession(t, ctx)
	seq := checkAgentTurn(t, ctx, id, "long", 0)
	checkAgentTurn(t, ctx, id, "next", seq)
}
