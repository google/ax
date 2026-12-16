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

package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
)

type toolCallHarness struct{}

func (toolCallHarness) Name() string            { return "fake" }
func (toolCallHarness) DisplayName() string     { return "Fake" }
func (toolCallHarness) Binary() (string, error) { return "/bin/true", nil }
func (toolCallHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	// Reuse the same raw CallID on every run, simulating a restarted CLI with a reset counter.
	emit(harness.Event{Type: harness.EventToolUse, CallID: "call-1", Tool: "shell", Text: req.Prompt})
	emit(harness.Event{Type: harness.EventToolDone, CallID: "call-1", Tool: "shell", IsError: req.Prompt == "fail"})
	return harness.Result{NativeSessionID: "native-1", Text: "ok"}, nil
}
func (toolCallHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

func TestToolCallIDPersistsAndStaysUniqueAcrossRestart(t *testing.T) {
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")

	m1 := persistentManager(t, root, dir, toolCallHarness{})
	p1, err := m1.Input("tools", CreateOptions{Agent: "fake"}, "fail")
	if err != nil {
		t.Fatal(err)
	}
	<-p1.Done()
	m1.Shutdown()

	m2 := persistentManager(t, root, dir, toolCallHarness{})
	t.Cleanup(m2.Shutdown)
	p2, err := m2.Input("tools", CreateOptions{}, "ok")
	if err != nil {
		t.Fatal(err)
	}
	<-p2.Done()

	s, err := m2.Get("tools")
	if err != nil {
		t.Fatal(err)
	}
	replay, _, cancel := s.Subscribe(0)
	cancel()

	var uses, results []StreamEvent
	for _, ev := range replay {
		switch ev.Type {
		case harness.EventToolUse:
			uses = append(uses, ev)
		case harness.EventToolDone:
			results = append(results, ev)
		}
	}
	if len(uses) != 2 || len(results) != 2 {
		t.Fatalf("got %d uses and %d results, want 2 each", len(uses), len(results))
	}
	if uses[0].CallID == "" || uses[0].CallID != results[0].CallID || !results[0].IsError {
		t.Fatalf("first tool call = %+v -> %+v", uses[0], results[0])
	}
	if uses[1].CallID == "" || uses[1].CallID != results[1].CallID || results[1].IsError {
		t.Fatalf("second tool call = %+v -> %+v", uses[1], results[1])
	}
	if uses[0].CallID == uses[1].CallID {
		t.Fatalf("call_id collided across restart: both %q", uses[0].CallID)
	}
}

func persistentManager(t *testing.T, root, dir string, h harness.Harness) *Manager {
	t.Helper()
	m, err := NewManager(Config{WorkDir: root, SessionsDir: dir}, harness.NewRegistry(h))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSessionsSurviveRestart(t *testing.T) {
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")
	f := &fakeHarness{reqs: make(chan harness.Request, 4)}

	m1 := persistentManager(t, root, dir, f)
	env := map[string]string{"API_KEY": "secret"}
	p, err := m1.Input("keep-me", CreateOptions{Agent: "fake", PermissionMode: "accept_edits", Env: env}, "hello")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	<-f.reqs
	m1.Shutdown()

	// Files are private to the user.
	for path, want := range map[string]os.FileMode{
		dir:                           0o700,
		filepath.Join(dir, "keep-me"): 0o700,
		filepath.Join(dir, "keep-me", "session.json"): 0o600,
		filepath.Join(dir, "keep-me", "events.jsonl"): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, fi.Mode().Perm(), want)
		}
	}

	m2 := persistentManager(t, root, dir, f)
	t.Cleanup(m2.Shutdown)
	s, err := m2.Get("keep-me")
	if err != nil {
		t.Fatal(err)
	}
	info := s.Info()
	if info.Status != StatusIdle || info.PermissionMode != "accept_edits" || len(info.Env) != 1 {
		t.Fatalf("restored info = %+v", info)
	}
	// The event log is replayed and continues where it left off.
	replay, _, cancel := s.Subscribe(0)
	cancel()
	if len(replay) == 0 || replay[0].Type != EventStatus || replay[0].Status != "running" {
		t.Fatalf("replay = %+v", replay)
	}
	lastSeq := replay[len(replay)-1].Seq

	// The next input resumes the agent's native session with the same env.
	p2, err := m2.Input("keep-me", CreateOptions{}, "again")
	if err != nil {
		t.Fatal(err)
	}
	<-p2.Done()
	if r := <-f.reqs; r.NativeSessionID != "native-1" || r.Env["API_KEY"] != "secret" {
		t.Fatalf("resumed request = %+v", r)
	}
	replay, _, cancel = s.Subscribe(lastSeq)
	cancel()
	if len(replay) == 0 || replay[0].Seq != lastSeq+1 {
		t.Fatalf("seq did not continue: %+v", replay)
	}

	// Deleting removes the files.
	if err := m2.Delete("keep-me"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep-me")); !os.IsNotExist(err) {
		t.Fatalf("session dir not removed: %v", err)
	}
}

func TestRestartDuringInput(t *testing.T) {
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")
	f := &fakeHarness{block: make(chan struct{})}
	m1 := persistentManager(t, root, dir, f)
	if _, err := m1.Input("busy", CreateOptions{Agent: "fake"}, "long task"); err != nil {
		t.Fatal(err)
	}
	m1.Shutdown() // cancels the running input

	m2 := persistentManager(t, root, dir, f)
	t.Cleanup(m2.Shutdown)
	s, err := m2.Get("busy")
	if err != nil {
		t.Fatal(err)
	}
	if info := s.Info(); info.Status != StatusIdle {
		t.Fatalf("restored info = %+v", info)
	}
	replay, _, cancel := s.Subscribe(0)
	cancel()
	if last := replay[len(replay)-1]; last.Type != EventStatus || last.Status != string(StatusIdle) || last.Error != "canceled" {
		t.Fatalf("last event = %+v, want idle/canceled", last)
	}
}

func TestCrashDuringInputIsMarkedFailed(t *testing.T) {
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")
	st, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// What a crash leaves behind: the input still marked running.
	err = st.save(persisted{ID: "crashed", Agent: "fake", WorkDir: root, PermissionMode: "ask", Running: true, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	m := persistentManager(t, root, dir, &fakeHarness{})
	t.Cleanup(m.Shutdown)
	s, err := m.Get("crashed")
	if err != nil {
		t.Fatal(err)
	}
	replay, _, cancel := s.Subscribe(0)
	cancel()
	if len(replay) != 1 || replay[0].Status != string(StatusIdle) || replay[0].Error != "uniharness restarted" {
		t.Fatalf("replay = %+v, want idle event with uniharness restarted", replay)
	}
}

func TestInvalidPersistedSessionsAreSkipped(t *testing.T) {
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")
	st, _ := newStore(dir)
	now := time.Now().UTC()
	_ = st.save(persisted{ID: "gone-agent", Agent: "nope", WorkDir: root, PermissionMode: "ask", CreatedAt: now})
	_ = st.save(persisted{ID: "other-workdir", Agent: "fake", WorkDir: "/", PermissionMode: "ask", CreatedAt: now})
	_ = os.MkdirAll(filepath.Join(dir, ".hidden"), 0o700)
	_ = os.MkdirAll(filepath.Join(dir, "no-session-json"), 0o700)

	m := persistentManager(t, root, dir, &fakeHarness{})
	t.Cleanup(m.Shutdown)
	if n := len(m.List()); n != 0 {
		t.Fatalf("restored %d invalid sessions", n)
	}
	// Skipped sessions are left on disk.
	if _, err := os.Stat(filepath.Join(dir, "gone-agent", "session.json")); err != nil {
		t.Fatal(err)
	}
}

func TestPersistedPlanModeRestoresAsAsk(t *testing.T) {
	// "plan" was removed; sessions saved with it are restored in ask mode.
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "sessions")
	st, _ := newStore(dir)
	now := time.Now().UTC()
	if err := st.save(persisted{ID: "old", Agent: "fake", WorkDir: root, PermissionMode: "plan", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	m := persistentManager(t, root, dir, &fakeHarness{})
	t.Cleanup(m.Shutdown)
	s, err := m.Get("old")
	if err != nil {
		t.Fatal(err)
	}
	if pm := s.Info().PermissionMode; pm != harness.PermissionAsk {
		t.Fatalf("permission_mode = %q, want ask", pm)
	}
}
