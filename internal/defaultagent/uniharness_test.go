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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/ax/internal/interactions"
	"github.com/google/ax/internal/lock"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	uharness "github.com/google/ax/internal/uniharness/harness"
	userver "github.com/google/ax/internal/uniharness/server"
	usession "github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const testImage = "example.com/ax-uniharness@sha256:0000000000000000000000000000000000000000000000000000000000000000"

type fakeTaskLifecycle struct {
	mu        sync.Mutex
	tasks     map[string]*v1alpha1.Task
	states    map[string]v1alpha1.TaskState
	gateways  map[string]*v1alpha1.Gateway
	resumed   map[string]int
	suspended map[string]int
	deleted   map[string]int
	deleteErr error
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
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	key := req.GetAtespace() + "/" + req.GetName()
	if f.tasks[key] == nil {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	delete(f.tasks, key)
	delete(f.states, key)
	f.deleted[key]++
	return &emptypb.Empty{}, nil
}

func (f *fakeTaskLifecycle) GetGateway(_ context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gw := f.gateways[req.GetAtespace()+"/"+req.GetName()]
	if gw == nil {
		return nil, status.Error(codes.NotFound, "gateway not found")
	}
	return gw, nil
}

func (f *fakeTaskLifecycle) CreateGateway(_ context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gw := req.GetGateway()
	key := gw.GetMetadata().GetAtespace() + "/" + gw.GetMetadata().GetName()
	if f.gateways[key] != nil {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	f.gateways[key] = gw
	return gw, nil
}

type fakeHarness struct {
	name    string
	started chan struct{}
	release chan struct{}
}

func (h *fakeHarness) Name() string            { return h.name }
func (h *fakeHarness) DisplayName() string     { return h.name }
func (h *fakeHarness) Binary() (string, error) { return "/bin/echo", nil }
func (h *fakeHarness) Run(ctx context.Context, req uharness.Request, emit func(uharness.Event)) (uharness.Result, error) {
	if req.Prompt == "block" {
		emit(uharness.Event{Type: uharness.EventText, Text: "started"})
		if h.started != nil {
			select {
			case h.started <- struct{}{}:
			default:
			}
		}
		select {
		case <-h.release:
			return uharness.Result{NativeSessionID: "n1", Text: "done"}, nil
		case <-ctx.Done():
			return uharness.Result{}, ctx.Err()
		}
	}
	if req.Prompt == "fail" {
		return uharness.Result{IsError: true, Text: "bad model"}, nil
	}
	out := h.name + ":" + req.Model + ":" + string(req.PermissionMode) + ":" + req.Prompt
	emit(uharness.Event{Type: uharness.EventSession, NativeID: "n1"})
	emit(uharness.Event{Type: uharness.EventText, Text: out})
	return uharness.Result{
		NativeSessionID: "n1",
		Text:            out,
		Usage:           &uharness.Usage{InputTokens: 2, OutputTokens: 3, TotalTokens: 5},
	}, nil
}
func (h *fakeHarness) Compact(context.Context, uharness.Request, func(uharness.Event)) (uharness.Result, error) {
	return uharness.Result{}, nil
}

type testEnv struct {
	store   *memory.MemoryStore
	locker  *lock.MemoryLocker
	tasks   *fakeTaskLifecycle
	srv     *UniharnessServer
	api     *httptest.Server
	router  *httptest.Server
	harness *fakeHarness
	actors  atomic.Value
}

func newTestEnv(t *testing.T, wrapRouter func(http.Handler) http.Handler) *testEnv {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	agy := &fakeHarness{name: "agy", started: make(chan struct{}, 4), release: make(chan struct{})}
	claude := &fakeHarness{name: "claude"}
	codex := &fakeHarness{name: "codex"}
	mgr, err := usession.NewManager(usession.Config{
		WorkDir:     t.TempDir(),
		AllowBypass: true,
		Logger:      log,
	}, uharness.NewRegistry(agy, claude, codex))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	us, err := userver.New(mgr, userver.Config{
		Agent:          "agy",
		PermissionMode: uharness.PermissionBypass,
		Logger:         log,
	})
	if err != nil {
		t.Fatal(err)
	}

	env := &testEnv{
		store:   memory.NewStore(),
		locker:  lock.NewMemoryLocker(),
		tasks:   newFakeTaskLifecycle(),
		harness: agy,
	}
	var rh http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.actors.Store(r.Header.Get("ate-target-actor"))
		us.Handler().ServeHTTP(w, r)
	})
	if wrapRouter != nil {
		rh = wrapRouter(rh)
	}
	env.router = httptest.NewServer(rh)
	t.Cleanup(env.router.Close)

	env.srv = NewUniharnessServer(env.store, env.tasks, UniharnessOptions{
		Locker:         env.locker,
		Image:          testImage,
		RouterURL:      env.router.URL,
		StartupTimeout: 2 * time.Second,
		LockTimeout:    100 * time.Millisecond,
	})
	env.api = httptest.NewServer(env.srv.Handler())
	t.Cleanup(env.api.Close)
	return env
}

func doReq(t *testing.T, method, url string, body any) (int, []byte) {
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
	return resp.StatusCode, data
}

func TestLifecycleMultiTurnAndDelete(t *testing.T) {
	var failProbes atomic.Int32
	failProbes.Store(2)
	var posts atomic.Int32
	env := newTestEnv(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && failProbes.Add(-1) >= 0 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.Method == http.MethodPost {
				posts.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})

	// Turn 1 (unary, default agent/gateway/resources).
	code, data := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, map[string]any{
		"input":        "hello",
		"agent_config": map[string]any{"type": "antigravity", "model": "m1"},
	})
	if code != http.StatusOK {
		t.Fatalf("turn 1 = %d %s", code, data)
	}
	if posts.Load() != 1 {
		t.Fatalf("expected 1 POST after readiness retries, got %d", posts.Load())
	}
	var ix1 interactions.Interaction
	_ = json.Unmarshal(data, &ix1)
	if ix1.Status != interactions.StatusCompleted || ix1.Steps[0].Content[0].Text != "agy:m1:bypass:hello" {
		t.Fatalf("ix1 = %+v", ix1)
	}
	if len(ix1.Input) != 0 {
		t.Fatalf("expected input omitted on POST, got %s", ix1.Input)
	}

	// Verify backing Task, default Gateway, -allow-bypass, default limits, and suspension.
	rec1, err := env.store.GetInteraction(t.Context(), "default", ix1.ID)
	if err != nil {
		t.Fatal(err)
	}
	taskKey := "default/" + SessionTaskName(rec1.SessionID)
	if got := env.actors.Load(); got != taskKey {
		t.Fatalf("ate-target-actor = %v, want %s", got, taskKey)
	}
	env.tasks.mu.Lock()
	task := env.tasks.tasks[taskKey]
	st := env.tasks.states[taskKey]
	gw := env.tasks.gateways["default/uniharness-gemini"]
	env.tasks.mu.Unlock()
	if task == nil || gw == nil || st != v1alpha1.TaskState_TASK_STATE_SUSPENDED {
		t.Fatalf("task=%v gw=%v state=%v", task != nil, gw != nil, st)
	}
	if !slices.Contains(task.Spec.Commands, "-allow-bypass") {
		t.Fatalf("commands missing -allow-bypass: %v", task.Spec.Commands)
	}
	if lim := task.Spec.Profile.Resources.Limits; lim.Cpu != "2" || lim.Memory != "4Gi" {
		t.Fatalf("default limits = %+v", lim)
	}

	// GET with include_input=true.
	code, data = doReq(t, http.MethodGet, env.api.URL+interactions.BasePath+"/"+ix1.ID+"?include_input=true", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, data)
	}
	var got interactions.Interaction
	_ = json.Unmarshal(data, &got)
	if string(got.Input) != `"hello"` {
		t.Fatalf("input = %s", got.Input)
	}

	// Turn 2 (streaming) reuses the same Task and inherits model.
	sresp, err := http.Post(env.api.URL+interactions.BasePath, "application/json",
		bytes.NewBufferString(`{"previous_interaction_id":"`+ix1.ID+`","input":"again","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(sresp.Body)
		t.Fatalf("turn 2 = %d %s", sresp.StatusCode, b)
	}
	sr := interactions.NewSSEReader(sresp.Body)
	var ix2ID string
	var completed *interactions.SSEInteraction
	for {
		ev, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("SSE: %v", err)
		}
		if ka {
			continue
		}
		if ev.EventType == interactions.EventInteractionCreated {
			ix2ID = ev.Interaction.ID
		}
		if ev.EventType == interactions.EventInteractionCompleted {
			completed = ev.Interaction
		}
	}
	if completed == nil || completed.Status != interactions.StatusCompleted || completed.Steps[0].Content[0].Text != "agy:m1:bypass:again" {
		t.Fatalf("completed = %+v", completed)
	}
	env.tasks.mu.Lock()
	if len(env.tasks.tasks) != 1 || env.tasks.resumed[taskKey] != 2 || env.tasks.suspended[taskKey] != 2 {
		t.Fatalf("tasks=%d resumed=%d suspended=%d", len(env.tasks.tasks), env.tasks.resumed[taskKey], env.tasks.suspended[taskKey])
	}
	env.tasks.mu.Unlock()

	// Branching from ix1 fails with 409; changing agent/model/gateway/resources on ix2 fails with 400.
	if code, _ := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": ix1.ID, "input": "fork",
	}); code != http.StatusConflict {
		t.Fatalf("branch = %d, want 409", code)
	}
	for _, bad := range []map[string]any{
		{"previous_interaction_id": ix2ID, "agent": "claude", "input": "x"},
		{"previous_interaction_id": ix2ID, "agent_config": map[string]any{"type": "dynamic", "model": "m2"}, "input": "x"},
		{"previous_interaction_id": ix2ID, "agent_config": map[string]any{"type": "dynamic", "gateway": map[string]any{"name": "other"}}, "input": "x"},
		{"previous_interaction_id": ix2ID, "agent_config": map[string]any{"type": "dynamic", "resources": map[string]any{"limits": map[string]any{"cpu": "4"}}}, "input": "x"},
	} {
		if code, body := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, bad); code != http.StatusBadRequest {
			t.Fatalf("bad follow-up %v = %d (%s), want 400", bad, code, body)
		}
	}

	// Deleting ix1 keeps the Task because ix2 still references it.
	if code, _ := doReq(t, http.MethodDelete, env.api.URL+interactions.BasePath+"/"+ix1.ID, nil); code != http.StatusOK {
		t.Fatalf("delete ix1 = %d", code)
	}
	env.tasks.mu.Lock()
	if len(env.tasks.tasks) != 1 {
		t.Fatalf("expected task kept after deleting ix1, got %d", len(env.tasks.tasks))
	}
	// If DeleteTask fails on the last interaction, the row stays for retry.
	env.tasks.deleteErr = status.Error(codes.Unavailable, "substrate down")
	env.tasks.mu.Unlock()

	if code, _ := doReq(t, http.MethodDelete, env.api.URL+interactions.BasePath+"/"+ix2ID, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("delete ix2 with failing DeleteTask = %d, want 503", code)
	}
	if _, err := env.store.GetInteraction(t.Context(), "default", ix2ID); err != nil {
		t.Fatalf("ix2 should remain after failed DeleteTask: %v", err)
	}

	env.tasks.mu.Lock()
	env.tasks.deleteErr = nil
	env.tasks.mu.Unlock()
	if code, _ := doReq(t, http.MethodDelete, env.api.URL+interactions.BasePath+"/"+ix2ID, nil); code != http.StatusOK {
		t.Fatalf("retry delete ix2 = %d, want 200", code)
	}
	env.tasks.mu.Lock()
	if len(env.tasks.tasks) != 0 {
		t.Fatalf("expected task deleted, got %d", len(env.tasks.tasks))
	}
	env.tasks.mu.Unlock()
}

func TestEphemeralAndValidation(t *testing.T) {
	env := newTestEnv(t, nil)

	// store=false deletes Task immediately and stores nothing.
	code, data := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, map[string]any{
		"agent": "claude",
		"input": "hi",
		"store": false,
		"agent_config": map[string]any{
			"type":      "dynamic",
			"gateway":   map[string]any{"name": "custom-gw"},
			"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "1Gi"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("store=false = %d %s", code, data)
	}
	var ix interactions.Interaction
	_ = json.Unmarshal(data, &ix)
	env.tasks.mu.Lock()
	remaining := len(env.tasks.tasks)
	gws := len(env.tasks.gateways)
	env.tasks.mu.Unlock()
	if remaining != 0 || gws != 0 {
		t.Fatalf("remaining tasks=%d default gateways=%d, want 0/0", remaining, gws)
	}
	if code, _ := doReq(t, http.MethodGet, env.api.URL+interactions.BasePath+"/"+ix.ID, nil); code != http.StatusNotFound {
		t.Fatalf("get ephemeral = %d, want 404", code)
	}

	// background=true, bad config, and missing image are rejected with 400.
	for _, body := range []map[string]any{
		{"input": "hi", "background": true},
		{"input": "hi", "agent": "unknown"},
		{"input": "hi", "agent": "claude", "agent_config": map[string]any{"type": "antigravity", "model": "m"}},
		{"input": "hi", "agent_config": map[string]any{"type": "dynamic", "model": "--bad"}},
		{"input": "hi", "agent_config": map[string]any{"type": "dynamic", "gateway": map[string]any{"name": "INVALID_NAME"}}},
		{"input": "hi", "agent_config": map[string]any{"type": "dynamic", "resources": map[string]any{"limits": map[string]any{"cpu": "not-a-qty"}}}},
	} {
		if code, resp := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, body); code != http.StatusBadRequest {
			t.Fatalf("body %v = %d (%s), want 400", body, code, resp)
		}
	}

	noImg := httptest.NewServer(NewUniharnessServer(env.store, env.tasks, UniharnessOptions{RouterURL: env.router.URL}).Handler())
	defer noImg.Close()
	if code, _ := doReq(t, http.MethodPost, noImg.URL+interactions.BasePath, map[string]any{"input": "hi"}); code != http.StatusBadRequest {
		t.Fatalf("missing image = %d, want 400", code)
	}
}

func TestCancelAndConcurrentConflict(t *testing.T) {
	env := newTestEnv(t, nil)

	resp, err := http.Post(env.api.URL+interactions.BasePath, "application/json",
		bytes.NewBufferString(`{"input":"block","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	sr := interactions.NewSSEReader(resp.Body)
	ev, _, err := sr.Next()
	if err != nil || ev.EventType != interactions.EventInteractionCreated {
		t.Fatalf("created = %+v, %v", ev, err)
	}
	id := ev.Interaction.ID
	<-env.harness.started

	if code, _ := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": id, "input": "concurrent",
	}); code != http.StatusConflict {
		t.Fatalf("concurrent = %d, want 409", code)
	}
	if code, _ := doReq(t, http.MethodDelete, env.api.URL+interactions.BasePath+"/"+id, nil); code != http.StatusConflict {
		t.Fatalf("delete in_progress = %d, want 409", code)
	}

	code, data := doReq(t, http.MethodPost, env.api.URL+interactions.BasePath+"/"+id+"/cancel", nil)
	if code != http.StatusOK {
		t.Fatalf("cancel = %d %s", code, data)
	}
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
}

func TestUnaryClientDisconnectCleansUp(t *testing.T) {
	env := newTestEnv(t, nil)

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.api.URL+interactions.BasePath,
		bytes.NewBufferString(`{"input":"block"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-env.harness.started
	cancel()
	<-done

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		env.tasks.mu.Lock()
		n := len(env.tasks.tasks)
		env.tasks.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected backing Task deleted after unary client disconnect")
}

func TestInterruptedStreamAndRestore(t *testing.T) {
	// Simulate a sandbox whose first stream drops after sending "started"
	// (while the task is externally suspended), and whose memory snapshot
	// still shows turn 1 in_progress until cancelled on resume.
	id1 := uuid.NewString()
	id2 := uuid.NewString()
	var (
		mu        sync.Mutex
		cancelled bool
		turn      int
	)
	tasks := newFakeTaskLifecycle()
	st := memory.NewStore()
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == interactions.BasePath+"/"+probeUUID:
			interactions.WriteError(w, http.StatusNotFound, "not_found", "not found")
		case r.Method == http.MethodGet && r.URL.Path == interactions.BasePath+"/"+id1:
			status := interactions.StatusInProgress
			if cancelled {
				status = interactions.StatusCancelled
			}
			interactions.WriteJSON(w, http.StatusOK, interactions.Interaction{ID: id1, Status: status})
		case r.Method == http.MethodPost && r.URL.Path == interactions.BasePath+"/"+id1+"/cancel":
			cancelled = true
			interactions.WriteJSON(w, http.StatusOK, interactions.Interaction{ID: id1, Status: interactions.StatusCancelled})
		case r.Method == http.MethodPost && r.URL.Path == interactions.BasePath:
			turn++
			sw := interactions.NewSSEWriter(w)
			if turn == 1 {
				_ = sw.Event(interactions.SSEEvent{
					EventType:   interactions.EventInteractionCreated,
					EventID:     "1",
					Interaction: &interactions.SSEInteraction{ID: id1, Status: interactions.StatusInProgress},
				})
				_ = sw.Event(interactions.SSEEvent{
					EventType: interactions.EventStepStart,
					EventID:   "2",
					Index:     interactions.IntPtr(0),
					Step:      &interactions.Step{Type: interactions.StepModelOutput},
				})
				_ = sw.Event(interactions.SSEEvent{
					EventType: interactions.EventStepDelta,
					EventID:   "3",
					Index:     interactions.IntPtr(0),
					Delta:     &interactions.Delta{Type: interactions.DeltaText, Text: "started"},
				})
				// Externally suspend the task and drop without [DONE].
				actor := r.Header.Get("ate-target-actor")
				tasks.mu.Lock()
				tasks.states[actor] = v1alpha1.TaskState_TASK_STATE_SUSPENDED
				tasks.mu.Unlock()
				return
			}
			_ = sw.Event(interactions.SSEEvent{
				EventType:   interactions.EventInteractionCreated,
				EventID:     "1",
				Interaction: &interactions.SSEInteraction{ID: id2, Status: interactions.StatusInProgress},
			})
			_ = sw.Event(interactions.SSEEvent{
				EventType: interactions.EventInteractionCompleted,
				EventID:   "2",
				Interaction: &interactions.SSEInteraction{
					ID:     id2,
					Status: interactions.StatusCompleted,
					Steps:  []interactions.Step{{Type: interactions.StepModelOutput, Content: []interactions.Content{interactions.TextContent("restored")}}},
				},
			})
			_ = sw.Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer router.Close()

	srv := NewUniharnessServer(st, tasks, UniharnessOptions{Image: testImage, RouterURL: router.URL, StartupTimeout: 2 * time.Second})
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	code, data := doReq(t, http.MethodPost, api.URL+interactions.BasePath, map[string]any{"input": "block"})
	if code != http.StatusOK {
		t.Fatalf("turn 1 = %d %s", code, data)
	}
	var ix1 interactions.Interaction
	_ = json.Unmarshal(data, &ix1)
	if ix1.Status != interactions.StatusFailed || len(ix1.Errors) != 1 || len(ix1.Steps) != 1 || ix1.Steps[0].Content[0].Text != "started" {
		t.Fatalf("ix1 = %+v", ix1)
	}
	rec1, _ := st.GetInteraction(t.Context(), "default", id1)
	taskKey := "default/" + SessionTaskName(rec1.SessionID)
	tasks.mu.Lock()
	if tasks.suspended[taskKey] != 0 {
		t.Fatalf("should not re-suspend already suspended task, got %d", tasks.suspended[taskKey])
	}
	tasks.mu.Unlock()

	code, data = doReq(t, http.MethodPost, api.URL+interactions.BasePath, map[string]any{
		"previous_interaction_id": id1,
		"input":                   "restored",
	})
	if code != http.StatusOK {
		t.Fatalf("turn 2 = %d %s", code, data)
	}
	var ix2 interactions.Interaction
	_ = json.Unmarshal(data, &ix2)
	if ix2.Status != interactions.StatusCompleted || ix2.Steps[0].Content[0].Text != "restored" {
		t.Fatalf("ix2 = %+v", ix2)
	}
	mu.Lock()
	wasCancelled := cancelled
	mu.Unlock()
	if !wasCancelled {
		t.Fatal("expected restored in_progress interaction to be cancelled before turn 2")
	}
}

func TestRejectsSpoofedSandboxInteractionID(t *testing.T) {
	victimID := uuid.NewString()
	st := memory.NewStore()
	if err := st.CreateInteraction(t.Context(), &store.InteractionRecord{
		Atespace:  "default",
		ID:        victimID,
		SessionID: uuid.NewString(),
		Data:      json.RawMessage(`{"id":"` + victimID + `","agent":"agy","status":"completed"}`),
	}); err != nil {
		t.Fatal(err)
	}
	var emitID atomic.Value
	emitID.Store(victimID)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			interactions.WriteError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		sw := interactions.NewSSEWriter(w)
		_ = sw.Event(interactions.SSEEvent{
			EventType:   interactions.EventInteractionCreated,
			EventID:     "1",
			Interaction: &interactions.SSEInteraction{ID: emitID.Load().(string), Agent: "codex", Status: interactions.StatusInProgress},
		})
		_ = sw.Done()
	}))
	defer router.Close()

	tasks := newFakeTaskLifecycle()
	api := httptest.NewServer(NewUniharnessServer(st, tasks, UniharnessOptions{Image: testImage, RouterURL: router.URL}).Handler())
	defer api.Close()

	if code, _ := doReq(t, http.MethodPost, api.URL+interactions.BasePath, map[string]any{"input": "hi"}); code != http.StatusConflict {
		t.Fatalf("colliding ID = %d, want 409", code)
	}
	emitID.Store("../evil")
	if code, _ := doReq(t, http.MethodPost, api.URL+interactions.BasePath, map[string]any{"input": "hi"}); code != http.StatusBadGateway {
		t.Fatalf("non-UUID ID = %d, want 502", code)
	}
	tasks.mu.Lock()
	if len(tasks.tasks) != 0 {
		t.Fatalf("expected failed tasks cleaned up, got %d", len(tasks.tasks))
	}
	tasks.mu.Unlock()
}

func TestRecover(t *testing.T) {
	ctx := t.Context()
	st := memory.NewStore()
	locker := lock.NewMemoryLocker()
	tasks := newFakeTaskLifecycle()

	seed := func(withInteraction bool) (sessionID, ixID string) {
		sessionID = uuid.NewString()
		name := SessionTaskName(sessionID)
		task := &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Atespace: "default", Name: name}}
		if err := st.SaveTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		_, _ = tasks.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: task})
		_, _ = tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: "default", Name: name})
		if withInteraction {
			ixID = uuid.NewString()
			if err := st.CreateInteraction(ctx, &store.InteractionRecord{
				Atespace:  "default",
				ID:        ixID,
				SessionID: sessionID,
				Data:      json.RawMessage(`{"id":"` + ixID + `","agent":"agy","status":"in_progress"}`),
			}); err != nil {
				t.Fatal(err)
			}
		}
		return sessionID, ixID
	}

	strandedSess, strandedIx := seed(true)
	busySess, busyIx := seed(true)
	unrelatedSess, _ := seed(false)

	unlock, err := locker.Lock(ctx, lockKind, "default", busySess)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	srv := NewUniharnessServer(st, tasks, UniharnessOptions{Locker: locker, Image: testImage, RouterURL: "http://127.0.0.1:1"})
	if err := srv.Recover(ctx); err != nil {
		t.Fatal(err)
	}

	rec, err := st.GetInteraction(ctx, "default", strandedIx)
	if err != nil {
		t.Fatal(err)
	}
	var ix interactions.Interaction
	_ = json.Unmarshal(rec.Data, &ix)
	if ix.Status != interactions.StatusFailed {
		t.Fatalf("stranded status = %q, want failed", ix.Status)
	}
	busyRec, _ := st.GetInteraction(ctx, "default", busyIx)
	var bix interactions.Interaction
	_ = json.Unmarshal(busyRec.Data, &bix)
	if bix.Status != interactions.StatusInProgress {
		t.Fatalf("busy status = %q, want in_progress", bix.Status)
	}

	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	if tasks.states["default/"+SessionTaskName(strandedSess)] != v1alpha1.TaskState_TASK_STATE_SUSPENDED {
		t.Error("expected stranded task suspended")
	}
	if tasks.states["default/"+SessionTaskName(busySess)] != v1alpha1.TaskState_TASK_STATE_RUNNING {
		t.Error("expected busy task left running")
	}
	if tasks.states["default/"+SessionTaskName(unrelatedSess)] != v1alpha1.TaskState_TASK_STATE_RUNNING {
		t.Error("expected unrelated task left running")
	}
}
