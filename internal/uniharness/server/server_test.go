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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/ax/internal/interactions"
	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/session"
)

type echoHarness struct{ name string }

func (e echoHarness) Name() string {
	if e.name != "" {
		return e.name
	}
	return "echo"
}
func (echoHarness) DisplayName() string     { return "Echo" }
func (echoHarness) Binary() (string, error) { return "/bin/echo", nil }
func (echoHarness) Run(_ context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	if req.Prompt == "fail" {
		return harness.Result{IsError: true, Text: "boom"}, nil
	}
	emit(harness.Event{Type: harness.EventSession, NativeID: "n1"})
	emit(harness.Event{Type: harness.EventThinking, Text: "think-"})
	emit(harness.Event{Type: harness.EventThinking, Text: "done"})
	emit(harness.Event{Type: harness.EventToolUse, CallID: "call-1", Tool: "shell", Text: "echo " + req.Prompt})
	emit(harness.Event{Type: harness.EventToolDone, CallID: "call-1", Tool: "shell", IsError: req.Prompt == "tool-err"})
	emit(harness.Event{Type: harness.EventText, Text: "out:"})
	emit(harness.Event{Type: harness.EventText, Text: req.Prompt})
	return harness.Result{
		NativeSessionID: "n1",
		Text:            "out:" + req.Prompt,
		Usage:           &harness.Usage{InputTokens: 3, OutputTokens: 2, CachedTokens: 1, TotalTokens: 5},
	}, nil
}
func (echoHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

type modeEchoHarness struct{}

func (modeEchoHarness) Name() string            { return "mode" }
func (modeEchoHarness) DisplayName() string     { return "Mode" }
func (modeEchoHarness) Binary() (string, error) { return "/bin/echo", nil }
func (modeEchoHarness) Run(_ context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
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
func (b blockingHarness) Run(ctx context.Context, _ harness.Request, emit func(harness.Event)) (harness.Result, error) {
	emit(harness.Event{Type: harness.EventText, Text: "started"})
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

func newTestServer(t *testing.T, hs []harness.Harness, allowBypass bool, cfg Config, sessionsDir string) (*httptest.Server, *session.Manager) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := session.NewManager(session.Config{
		WorkDir:     t.TempDir(),
		AllowBypass: allowBypass,
		SessionsDir: sessionsDir,
		Logger:      log,
	}, harness.NewRegistry(hs...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if cfg.Agent == "" {
		cfg.Agent = hs[0].Name()
	}
	cfg.Logger = log
	srv, err := New(mgr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mgr
}

func doJSON(t *testing.T, method, url string, body any) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestUnaryChainGetAndDelete(t *testing.T) {
	ts, mgr := newTestServer(t, []harness.Harness{echoHarness{}}, false, Config{}, "")

	resp, data := doJSON(t, http.MethodGet, ts.URL+"/healthz", nil)
	if resp.StatusCode != http.StatusOK || string(data) != "ok\n" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, data)
	}

	// Turn 1
	resp, data = doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{
		"input": "hello",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create 1 = %d %s", resp.StatusCode, data)
	}
	var ix1 interactions.Interaction
	if err := json.Unmarshal(data, &ix1); err != nil {
		t.Fatal(err)
	}
	if ix1.Status != interactions.StatusCompleted || ix1.Agent != "echo" || len(ix1.Input) != 0 {
		t.Fatalf("ix1 = %+v", ix1)
	}
	if len(ix1.Steps) != 4 ||
		ix1.Steps[0].Type != interactions.StepThought || ix1.Steps[0].Summary[0].Text != "think-done" ||
		ix1.Steps[1].Type != interactions.StepFunctionCall || ix1.Steps[1].Name != "shell" ||
		ix1.Steps[2].Type != interactions.StepFunctionResult || ix1.Steps[2].CallID != ix1.Steps[1].ID ||
		ix1.Steps[3].Type != interactions.StepModelOutput || ix1.Steps[3].Content[0].Text != "out:hello" {
		t.Fatalf("unexpected steps: %+v", ix1.Steps)
	}
	if ix1.Usage == nil || ix1.Usage.TotalTokens != 5 || ix1.Usage.TotalCachedTokens != 1 {
		t.Fatalf("unexpected usage: %+v", ix1.Usage)
	}

	// GET omits input unless include_input=true.
	resp, data = doJSON(t, http.MethodGet, ts.URL+interactions.BasePath+"/"+ix1.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get = %d %s", resp.StatusCode, data)
	}
	var got interactions.Interaction
	_ = json.Unmarshal(data, &got)
	if len(got.Input) != 0 {
		t.Fatalf("expected input omitted, got %s", got.Input)
	}
	resp, data = doJSON(t, http.MethodGet, ts.URL+interactions.BasePath+"/"+ix1.ID+"?include_input=true", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get include_input = %d %s", resp.StatusCode, data)
	}
	_ = json.Unmarshal(data, &got)
	if string(got.Input) != `"hello"` {
		t.Fatalf("input = %s, want %q", got.Input, "hello")
	}

	// Turn 2 continues ix1 in the same session.
	resp, data = doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": ix1.ID,
		"input":                   "world",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create 2 = %d %s", resp.StatusCode, data)
	}
	var ix2 interactions.Interaction
	_ = json.Unmarshal(data, &ix2)
	if ix2.PreviousInteractionID != ix1.ID || len(mgr.List()) != 1 {
		t.Fatalf("ix2 = %+v, sessions = %d", ix2, len(mgr.List()))
	}

	// Branching from ix1 is rejected.
	resp, _ = doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": ix1.ID,
		"input":                   "branch",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("branch status = %d, want 409", resp.StatusCode)
	}

	// Deleting ix2 (head) keeps the session while ix1 remains, and does not promote ix1.
	resp, _ = doJSON(t, http.MethodDelete, ts.URL+interactions.BasePath+"/"+ix2.ID, nil)
	if resp.StatusCode != http.StatusOK || len(mgr.List()) != 1 {
		t.Fatalf("delete ix2 = %d, sessions = %d", resp.StatusCode, len(mgr.List()))
	}
	resp, _ = doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": ix1.ID,
		"input":                   "after-delete",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("branch after deleting head = %d, want 409", resp.StatusCode)
	}

	// Deleting ix1 removes the underlying session.
	resp, _ = doJSON(t, http.MethodDelete, ts.URL+interactions.BasePath+"/"+ix1.ID, nil)
	if resp.StatusCode != http.StatusOK || len(mgr.List()) != 0 {
		t.Fatalf("delete ix1 = %d, sessions = %d", resp.StatusCode, len(mgr.List()))
	}
}

func TestStreamingAndFailure(t *testing.T) {
	ts, _ := newTestServer(t, []harness.Harness{echoHarness{}}, false, Config{}, "")

	body := bytes.NewBufferString(`{"input":"hi","stream":true}`)
	resp, err := http.Post(ts.URL+interactions.BasePath, "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream resp = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sr := interactions.NewSSEReader(resp.Body)
	var types []string
	var completed *interactions.SSEInteraction
	for {
		ev, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ka {
			continue
		}
		types = append(types, ev.EventType)
		if ev.EventType == interactions.EventInteractionCompleted {
			completed = ev.Interaction
		}
	}
	if len(types) == 0 || types[0] != interactions.EventInteractionCreated || types[len(types)-1] != interactions.EventInteractionCompleted {
		t.Fatalf("event types = %v", types)
	}
	if completed == nil || completed.Status != interactions.StatusCompleted || len(completed.Steps) != 4 {
		t.Fatalf("completed = %+v", completed)
	}

	// Failed turn records errors and status=failed.
	resp2, data := doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{"input": "fail"})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("fail status = %d %s", resp2.StatusCode, data)
	}
	var failed interactions.Interaction
	_ = json.Unmarshal(data, &failed)
	if failed.Status != interactions.StatusFailed || len(failed.Errors) != 1 || failed.Errors[0].Message != "boom" {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestStoreFalseAndValidation(t *testing.T) {
	ts, mgr := newTestServer(t, []harness.Harness{echoHarness{}, echoHarness{name: "agy"}}, false, Config{}, "")

	resp, data := doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{
		"input": "ephemeral",
		"store": false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("store=false = %d %s", resp.StatusCode, data)
	}
	var ix interactions.Interaction
	_ = json.Unmarshal(data, &ix)
	if len(mgr.List()) != 0 {
		t.Fatalf("expected ephemeral session deleted, got %d", len(mgr.List()))
	}
	resp, _ = doJSON(t, http.MethodGet, ts.URL+interactions.BasePath+"/"+ix.ID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get ephemeral = %d, want 404", resp.StatusCode)
	}

	for _, tc := range []struct {
		name string
		body map[string]any
		want int
	}{
		{"background true", map[string]any{"input": "hi", "background": true}, http.StatusBadRequest},
		{"top-level model", map[string]any{"input": "hi", "model": "m"}, http.StatusBadRequest},
		{"blank input", map[string]any{"input": "   "}, http.StatusBadRequest},
		{"unknown agent", map[string]any{"input": "hi", "agent": "nope"}, http.StatusBadRequest},
		{"store false with prev", map[string]any{"input": "hi", "store": false, "previous_interaction_id": ix.ID}, http.StatusBadRequest},
		{"gateway on uniharness", map[string]any{"input": "hi", "agent_config": map[string]any{"type": "dynamic", "gateway": map[string]any{"name": "gw"}}}, http.StatusBadRequest},
		{"antigravity config on non-agy", map[string]any{"input": "hi", "agent": "echo", "agent_config": map[string]any{"type": "antigravity", "model": "m"}}, http.StatusBadRequest},
		{"antigravity config on agy", map[string]any{"input": "hi", "agent": "agy", "agent_config": map[string]any{"type": "antigravity", "model": "m"}}, http.StatusOK},
		{"missing prev", map[string]any{"input": "hi", "previous_interaction_id": "not-a-uuid"}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, tc.body)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d (%s), want %d", resp.StatusCode, body, tc.want)
			}
		})
	}

	resp, _ = doJSON(t, http.MethodGet, ts.URL+interactions.BasePath+"/550e8400-e29b-41d4-a716-446655440000?stream=true", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("get stream=true = %d, want 400", resp.StatusCode)
	}
}

func TestCancelAndKeepalive(t *testing.T) {
	bh := blockingHarness{started: make(chan struct{}, 1), release: make(chan struct{})}
	ts, _ := newTestServer(t, []harness.Harness{bh}, false, Config{KeepaliveInterval: 20 * time.Millisecond}, "")

	resp, err := http.Post(ts.URL+interactions.BasePath, "application/json", bytes.NewBufferString(`{"input":"wait","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	sr := interactions.NewSSEReader(resp.Body)
	ev, _, err := sr.Next()
	if err != nil || ev.EventType != interactions.EventInteractionCreated {
		t.Fatalf("first event = %+v, %v", ev, err)
	}
	id := ev.Interaction.ID
	<-bh.started

	// Wait for at least one keepalive frame.
	sawKeepalive := false
	for !sawKeepalive {
		_, ka, err := sr.Next()
		if err != nil {
			t.Fatalf("waiting for keepalive: %v", err)
		}
		sawKeepalive = ka
	}

	// Deleting while in progress fails with 409.
	delResp, _ := doJSON(t, http.MethodDelete, ts.URL+interactions.BasePath+"/"+id, nil)
	if delResp.StatusCode != http.StatusConflict {
		t.Fatalf("delete in_progress = %d, want 409", delResp.StatusCode)
	}

	// Cancel stops the interaction and returns status=cancelled.
	cResp, cData := doJSON(t, http.MethodPost, ts.URL+interactions.BasePath+"/"+id+"/cancel", nil)
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d %s", cResp.StatusCode, cData)
	}
	var cancelled interactions.Interaction
	_ = json.Unmarshal(cData, &cancelled)
	if cancelled.Status != interactions.StatusCancelled {
		t.Fatalf("cancelled = %+v", cancelled)
	}

	// Stream finishes cleanly with interaction.completed (cancelled).
	var final *interactions.SSEInteraction
	for {
		ev, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if !ka && ev.EventType == interactions.EventInteractionCompleted {
			final = ev.Interaction
		}
	}
	if final == nil || final.Status != interactions.StatusCancelled {
		t.Fatalf("final = %+v", final)
	}

	// Cancelling again returns 409.
	cResp, _ = doJSON(t, http.MethodPost, ts.URL+interactions.BasePath+"/"+id+"/cancel", nil)
	if cResp.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel = %d, want 409", cResp.StatusCode)
	}
}

func TestPermissionModeAndPersistence(t *testing.T) {
	ts, _ := newTestServer(t, []harness.Harness{modeEchoHarness{}}, true, Config{PermissionMode: harness.PermissionBypass}, "")
	resp, data := doJSON(t, http.MethodPost, ts.URL+interactions.BasePath, map[string]any{"input": "go"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bypass = %d %s", resp.StatusCode, data)
	}
	var ix interactions.Interaction
	_ = json.Unmarshal(data, &ix)
	if len(ix.Steps) != 1 || ix.Steps[0].Content[0].Text != "bypass" {
		t.Fatalf("mode = %+v, want bypass", ix.Steps)
	}

	// PermissionAsk is rejected at construction time.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := session.NewManager(session.Config{WorkDir: t.TempDir(), Logger: log}, harness.NewRegistry(echoHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()
	if _, err := New(mgr, Config{Agent: "echo", PermissionMode: harness.PermissionAsk}); err == nil {
		t.Fatal("expected error for PermissionAsk")
	}

	// Persistence across restart, including marking in_progress as failed.
	dir := t.TempDir()
	workDir := t.TempDir()
	sessDir := filepath.Join(dir, "sessions")
	ixDir := filepath.Join(dir, "interactions")
	m1, err := session.NewManager(session.Config{WorkDir: workDir, SessionsDir: sessDir, Logger: log}, harness.NewRegistry(echoHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	s1, err := New(m1, Config{Agent: "echo", InteractionsDir: ixDir, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ts1 := httptest.NewServer(s1.Handler())
	resp, data = doJSON(t, http.MethodPost, ts1.URL+interactions.BasePath, map[string]any{"input": "one"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create = %d %s", resp.StatusCode, data)
	}
	var saved interactions.Interaction
	_ = json.Unmarshal(data, &saved)
	// Seed a crashed in_progress record.
	crashedID := "550e8400-e29b-41d4-a716-446655440001"
	if err := s1.store.save(&record{
		SessionID:   "gone",
		Head:        true,
		Interaction: interactions.Interaction{ID: crashedID, Status: interactions.StatusInProgress},
	}); err != nil {
		t.Fatal(err)
	}
	ts1.Close()
	m1.Shutdown()

	m2, err := session.NewManager(session.Config{WorkDir: workDir, SessionsDir: sessDir, Logger: log}, harness.NewRegistry(echoHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Shutdown()
	s2, err := New(m2, Config{Agent: "echo", InteractionsDir: ixDir, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(s2.Handler())
	defer ts2.Close()

	resp, data = doJSON(t, http.MethodGet, ts2.URL+interactions.BasePath+"/"+crashedID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get crashed = %d %s", resp.StatusCode, data)
	}
	var crashed interactions.Interaction
	_ = json.Unmarshal(data, &crashed)
	if crashed.Status != interactions.StatusFailed {
		t.Fatalf("crashed status = %q, want failed", crashed.Status)
	}

	resp, data = doJSON(t, http.MethodPost, ts2.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": saved.ID,
		"input":                   "two",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("continue after restart = %d %s", resp.StatusCode, data)
	}
}
