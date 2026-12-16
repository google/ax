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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/ax/internal/interactions"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

// The fixture image runs ax-server uniharness with a local agy ACP peer.
// No API key or provider access is needed.
func newAgentGateway(t *testing.T) string {
	t.Helper()
	gw := uniqueName("agent")
	env.deleteOnCleanup(t, defaultAtespace, "gateway", gw)
	env.apply(t, defaultAtespace, renderYAML(t, gatewayCRUDManifest, map[string]string{
		"Name": gw, "Atespace": defaultAtespace, "Host": "unused.example.com",
	}))
	return gw
}

func agentConfig(gw string) map[string]any {
	return map[string]any{
		"type":      "dynamic",
		"model":     "test-model",
		"gateway":   map[string]string{"name": gw},
		"resources": map[string]any{"limits": map[string]string{"cpu": "1", "memory": "1Gi"}},
	}
}

func doInteraction(t *testing.T, ctx context.Context, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, env.AXServerURL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s %s: %v", method, path, err)
	}
	return resp.StatusCode, data
}

func deleteInteractionOnCleanup(t *testing.T, id string) {
	t.Helper()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		code, data := doInteraction(t, cleanup, http.MethodDelete, interactions.BasePath+"/"+url.PathEscape(id), nil)
		if code != http.StatusOK && code != http.StatusNotFound {
			t.Errorf("DELETE interaction %s: HTTP %d: %s", id, code, data)
		}
	})
}

func tasksForGateway(t *testing.T, ctx context.Context, gw string) []*v1alpha1.Task {
	t.Helper()
	var matched []*v1alpha1.Task
	var token string
	for {
		resp, err := env.AXClient.ListTasks(ctx, &v1alpha1.ListTasksRequest{
			Atespace:  defaultAtespace,
			PageSize:  100,
			PageToken: token,
		})
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		for _, task := range resp.GetTasks() {
			if task.GetSpec().GetGateway().GetName() == gw {
				matched = append(matched, task)
			}
		}
		if resp.GetNextPageToken() == "" {
			return matched
		}
		token = resp.GetNextPageToken()
	}
}

func TestE2E_AgentInteractions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	gw := newAgentGateway(t)

	// background=true is rejected without creating a Task.
	if code, data := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"agent": "agy", "input": "bg", "background": true, "agent_config": agentConfig(gw),
	}); code != http.StatusBadRequest {
		t.Fatalf("background=true: HTTP %d: %s", code, data)
	}
	if tasks := tasksForGateway(t, ctx, gw); len(tasks) != 0 {
		t.Fatalf("unexpected tasks after rejected request: %d", len(tasks))
	}

	// Turn 1 (unary).
	code, data := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"agent": "agy", "input": "before", "agent_config": agentConfig(gw),
	})
	if code != http.StatusOK {
		t.Fatalf("turn 1: HTTP %d: %s", code, data)
	}
	var ix1 interactions.Interaction
	if err := json.Unmarshal(data, &ix1); err != nil {
		t.Fatal(err)
	}
	deleteInteractionOnCleanup(t, ix1.ID)
	if ix1.Status != interactions.StatusCompleted || len(ix1.Steps) != 1 || ix1.Steps[0].Content[0].Text != "test-model:before" {
		t.Fatalf("unexpected turn 1: %+v", ix1)
	}

	tasks := tasksForGateway(t, ctx, gw)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 backing task, got %d", len(tasks))
	}
	taskName := tasks[0].GetMetadata().GetName()
	assertState(t, tasks[0], v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	limits := tasks[0].GetSpec().GetProfile().GetResources().GetLimits()
	if limits.GetCpu() != "1" || limits.GetMemory() != "1Gi" {
		t.Fatalf("task limits: %v", limits)
	}

	// GET omits input by default and includes it with include_input=true.
	code, data = doInteraction(t, ctx, http.MethodGet, interactions.BasePath+"/"+ix1.ID+"?include_input=true", nil)
	if code != http.StatusOK {
		t.Fatalf("GET: HTTP %d: %s", code, data)
	}
	var got interactions.Interaction
	_ = json.Unmarshal(data, &got)
	if string(got.Input) != `"before"` {
		t.Fatalf("GET input = %s", got.Input)
	}

	// Turn 2 (streaming) continues on the same Task.
	body, _ := json.Marshal(map[string]any{
		"previous_interaction_id": ix1.ID,
		"input":                   "after",
		"stream":                  true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.AXServerURL+interactions.BasePath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("turn 2: HTTP %d: %s", resp.StatusCode, raw)
	}
	sr := interactions.NewSSEReader(resp.Body)
	var completed *interactions.SSEInteraction
	for {
		ev, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("turn 2 SSE: %v", err)
		}
		if !ka && ev.EventType == interactions.EventInteractionCompleted {
			completed = ev.Interaction
		}
	}
	if completed == nil || completed.Status != interactions.StatusCompleted ||
		len(completed.Steps) != 1 || completed.Steps[0].Content[0].Text != "test-model:after" {
		t.Fatalf("unexpected turn 2: %+v", completed)
	}
	deleteInteractionOnCleanup(t, completed.ID)

	tasks = tasksForGateway(t, ctx, gw)
	if len(tasks) != 1 || tasks[0].GetMetadata().GetName() != taskName {
		t.Fatalf("expected same single backing task %s, got %v", taskName, tasks)
	}
	assertState(t, tasks[0], v1alpha1.TaskState_TASK_STATE_SUSPENDED)

	// Branching from ix1 is rejected.
	if code, _ := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"previous_interaction_id": ix1.ID, "input": "fork",
	}); code != http.StatusConflict {
		t.Fatalf("branch status = %d, want 409", code)
	}

	// Deleting ix1 keeps the Task; deleting ix2 removes it.
	if code, data := doInteraction(t, ctx, http.MethodDelete, interactions.BasePath+"/"+ix1.ID, nil); code != http.StatusOK {
		t.Fatalf("delete ix1: HTTP %d: %s", code, data)
	}
	if tasks := tasksForGateway(t, ctx, gw); len(tasks) != 1 {
		t.Fatalf("expected task kept while ix2 remains, got %d", len(tasks))
	}
	if code, data := doInteraction(t, ctx, http.MethodDelete, interactions.BasePath+"/"+completed.ID, nil); code != http.StatusOK {
		t.Fatalf("delete ix2: HTTP %d: %s", code, data)
	}
	if tasks := tasksForGateway(t, ctx, gw); len(tasks) != 0 {
		t.Fatalf("expected task deleted after last interaction, got %d", len(tasks))
	}
}

func TestE2E_AgentEphemeral(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	gw := newAgentGateway(t)

	code, data := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"agent": "agy", "input": "once", "store": false, "agent_config": agentConfig(gw),
	})
	if code != http.StatusOK {
		t.Fatalf("store=false: HTTP %d: %s", code, data)
	}
	var ix interactions.Interaction
	_ = json.Unmarshal(data, &ix)
	if ix.Status != interactions.StatusCompleted || len(ix.Steps) != 1 || ix.Steps[0].Content[0].Text != "test-model:once" {
		t.Fatalf("unexpected ephemeral interaction: %+v", ix)
	}
	if code, _ := doInteraction(t, ctx, http.MethodGet, interactions.BasePath+"/"+ix.ID, nil); code != http.StatusNotFound {
		t.Fatalf("GET ephemeral = %d, want 404", code)
	}
	if tasks := tasksForGateway(t, ctx, gw); len(tasks) != 0 {
		t.Fatalf("expected ephemeral task deleted, got %d", len(tasks))
	}
}

func TestE2E_AgentInterruptedInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	gw := newAgentGateway(t)

	body, _ := json.Marshal(map[string]any{
		"agent": "agy", "input": "block", "stream": true, "agent_config": agentConfig(gw),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.AXServerURL+interactions.BasePath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("block POST: HTTP %d: %s", resp.StatusCode, raw)
	}

	sr := interactions.NewSSEReader(resp.Body)
	var id1 string
	for {
		ev, ka, err := sr.Next()
		if err != nil {
			t.Fatalf("waiting for started: %v", err)
		}
		if ka {
			continue
		}
		if ev.EventType == interactions.EventInteractionCreated {
			id1 = ev.Interaction.ID
			deleteInteractionOnCleanup(t, id1)
		}
		if ev.EventType == interactions.EventStepDelta && ev.Delta != nil && ev.Delta.Text == "started" {
			break
		}
	}

	if code, _ := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"previous_interaction_id": id1, "input": "busy",
	}); code != http.StatusConflict {
		t.Fatalf("busy turn = %d, want 409", code)
	}

	tasks := tasksForGateway(t, ctx, gw)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 backing task, got %d", len(tasks))
	}
	name := tasks[0].GetMetadata().GetName()
	assertState(t, tasks[0], v1alpha1.TaskState_TASK_STATE_RUNNING)
	env.mustRunAX(t, defaultAtespace, "suspend", "task", name)

	var (
		sawErr bool
		final  *interactions.SSEInteraction
	)
	for {
		ev, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("draining interrupted stream: %v", err)
		}
		if ka {
			continue
		}
		if ev.EventType == interactions.EventError {
			sawErr = true
		}
		if ev.EventType == interactions.EventInteractionCompleted {
			final = ev.Interaction
		}
	}
	if !sawErr || final == nil || final.Status != interactions.StatusFailed {
		t.Fatalf("expected interrupted failure, sawErr=%v final=%+v", sawErr, final)
	}
	assertState(t, env.getTask(t, defaultAtespace, name), v1alpha1.TaskState_TASK_STATE_SUSPENDED)

	code, data := doInteraction(t, ctx, http.MethodPost, interactions.BasePath, map[string]any{
		"previous_interaction_id": id1, "input": "restored",
	})
	if code != http.StatusOK {
		t.Fatalf("restored turn: HTTP %d: %s", code, data)
	}
	var ix2 interactions.Interaction
	_ = json.Unmarshal(data, &ix2)
	deleteInteractionOnCleanup(t, ix2.ID)
	if ix2.Status != interactions.StatusCompleted || len(ix2.Steps) != 1 || ix2.Steps[0].Content[0].Text != "test-model:restored" {
		t.Fatalf("unexpected restored turn: %+v", ix2)
	}
	assertState(t, env.getTask(t, defaultAtespace, name), v1alpha1.TaskState_TASK_STATE_SUSPENDED)
}
