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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
)

// fakeHarness echoes the input back, optionally blocking until released.
type fakeHarness struct {
	block    chan struct{}
	reqs     chan harness.Request
	compacts chan harness.Request
}

func (f *fakeHarness) Compact(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	if f.compacts != nil {
		f.compacts <- req
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return harness.Result{}, ctx.Err()
		}
	}
	return harness.Result{NativeSessionID: req.NativeSessionID}, nil
}

func (f *fakeHarness) Name() string            { return "fake" }
func (f *fakeHarness) DisplayName() string     { return "Fake" }
func (f *fakeHarness) Binary() (string, error) { return "/bin/true", nil }
func (f *fakeHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	if f.reqs != nil {
		f.reqs <- req
	}
	emit(harness.Event{Type: harness.EventSession, NativeID: "native-1"})
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return harness.Result{}, ctx.Err()
		}
	}
	emit(harness.Event{Type: harness.EventText, Text: "echo: " + req.Prompt})
	return harness.Result{NativeSessionID: "native-1", Text: "echo: " + req.Prompt}, nil
}

func newTestManager(t *testing.T, h harness.Harness) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	m, err := NewManager(Config{WorkDir: root}, harness.NewRegistry(h))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	real, _ := filepath.EvalSymlinks(root)
	return m, real
}

func TestSessionLifecycle(t *testing.T) {
	f := &fakeHarness{reqs: make(chan harness.Request, 4)}
	m, root := newTestManager(t, f)

	s, err := m.Create(CreateOptions{Agent: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Info().WorkDir != root {
		t.Fatalf("workdir = %q, want %q", s.Info().WorkDir, root)
	}

	p1, err := m.Send(s.ID(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	<-p1.Done()
	if r := <-f.reqs; r.NativeSessionID != "" {
		t.Fatalf("first input req = %+v", r)
	}
	if got := p1.Result(); got.Status != ResultCompleted || got.Output != "echo: hello" || got.SessionID != s.ID() {
		t.Fatalf("result = %+v", got)
	}
	if lr := s.Info().LastResult; lr == nil || lr.Input != "hello" {
		t.Fatalf("last_result = %+v", lr)
	}

	// The second input must resume the native session.
	p2, _ := m.Send(s.ID(), "again")
	<-p2.Done()
	if r := <-f.reqs; r.NativeSessionID != "native-1" {
		t.Fatalf("second input req = %+v", r)
	}

	replay, _, cancel := s.Subscribe(0)
	cancel()
	var seq []string
	for _, ev := range replay {
		if ev.Type == EventStatus {
			seq = append(seq, string(ev.Type)+":"+ev.Status)
		}
	}
	one := "status:running status:idle"
	want := one + " " + one // two inputs
	if got := strings.Join(seq, " "); got != want {
		t.Fatalf("status sequence\n got  %s\n want %s", got, want)
	}
	if err := m.Delete(s.ID()); err != nil {
		t.Fatal(err)
	}
	replay, _, cancel = s.Subscribe(0)
	cancel()
	if last := replay[len(replay)-1]; last.Type != EventStatus || last.Status != "closed" {
		t.Fatalf("last event = %+v, want status closed", last)
	}
	if _, err := m.Get(s.ID()); err != ErrNotFound {
		t.Fatalf("err = %v", err)
	}
}

func TestBusyAndCancel(t *testing.T) {
	f := &fakeHarness{block: make(chan struct{})}
	m, _ := newTestManager(t, f)
	s, _ := m.Create(CreateOptions{Agent: "fake"})
	p1, err := m.Send(s.ID(), "long")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Send(s.ID(), "second"); err != ErrBusy {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if err := m.Cancel(s.ID()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p1.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("input not canceled")
	}
	if got := p1.Result(); got.Status != ResultCanceled {
		t.Fatalf("status = %s", got.Status)
	}
	if s.Info().Status != StatusIdle {
		t.Fatal("session should be idle after cancel")
	}
}

// Sessions work in the server's workdir, with symlinks resolved.
func TestWorkDir(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(Config{WorkDir: link}, harness.NewRegistry(&fakeHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	want, _ := filepath.EvalSymlinks(real)
	s, err := m.Create(CreateOptions{Agent: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if m.WorkDir() != want || s.Info().WorkDir != want {
		t.Fatalf("workdir = %q (session %q), want %q", m.WorkDir(), s.Info().WorkDir, want)
	}

	file := filepath.Join(real, "file")
	_ = os.WriteFile(file, nil, 0o600)
	for _, dir := range []string{filepath.Join(real, "missing"), file} {
		if _, err := NewManager(Config{WorkDir: dir}, harness.NewRegistry(&fakeHarness{})); err == nil {
			t.Errorf("NewManager with workdir %q succeeded", dir)
		}
	}
}

func TestCreateValidation(t *testing.T) {
	m, _ := newTestManager(t, &fakeHarness{})
	bad := []CreateOptions{
		{Agent: "nope"},
		{Agent: "fake", PermissionMode: "bypass"}, // not allowed by config
		{Agent: "fake", PermissionMode: "yolo"},
		{Agent: "fake", Model: "--dangerously-skip-permissions"},
		{Agent: "fake", Model: "a b"},
	}
	for _, o := range bad {
		if _, err := m.Create(o); err == nil {
			t.Errorf("Create(%+v) succeeded, want error", o)
		}
	}
	if _, err := m.Create(CreateOptions{Agent: "fake", Model: "claude-sonnet-4.5"}); err != nil {
		t.Fatal(err)
	}
}

func TestMCPServers(t *testing.T) {
	f := &fakeHarness{reqs: make(chan harness.Request, 1)}
	m, _ := newTestManager(t, f)
	remote := map[string]harness.MCPServer{"remote": {URL: "https://mcp.example.com/mcp", Headers: map[string]string{"Authorization": "Bearer secret"}}}
	stdio := map[string]harness.MCPServer{"fs": {Command: "npx"}}

	if _, err := m.Create(CreateOptions{Agent: "fake", MCPServers: stdio}); err == nil {
		t.Fatal("stdio MCP must be rejected by default")
	}
	s, err := m.Create(CreateOptions{Agent: "fake", MCPServers: remote})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Info().MCPServers; len(got) != 1 || got[0] != "remote" {
		t.Fatalf("info mcp_servers = %v", got)
	}
	e, _ := m.Send(s.ID(), "hi")
	<-e.Done()
	if r := <-f.reqs; r.MCPServers["remote"].Headers["Authorization"] != "Bearer secret" {
		t.Fatalf("mcp servers not passed to harness: %+v", r.MCPServers)
	}
}

func TestSessionIDs(t *testing.T) {
	m, _ := newTestManager(t, &fakeHarness{})
	uuidRE := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	a, err := m.Create(CreateOptions{Agent: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.Create(CreateOptions{Agent: "fake"})
	if !uuidRE.MatchString(a.ID()) || a.ID() == b.ID() {
		t.Fatalf("generated ids %q, %q are not distinct v4 UUIDs", a.ID(), b.ID())
	}

	c, err := m.Create(CreateOptions{ID: "my-session_1.0", Agent: "fake"})
	if err != nil || c.ID() != "my-session_1.0" {
		t.Fatalf("custom id: %v %v", c, err)
	}
	if _, err := m.Create(CreateOptions{ID: "my-session_1.0", Agent: "fake"}); err != ErrExists {
		t.Fatalf("duplicate id err = %v, want ErrExists", err)
	}
	for _, bad := range []string{"-x", ".x", "a/b", "a b", "../x", strings.Repeat("a", 129)} {
		if _, err := m.Create(CreateOptions{ID: bad, Agent: "fake"}); err == nil {
			t.Errorf("id %q accepted", bad)
		}
	}
	// Ids are reusable after the session is deleted.
	_ = m.Delete("my-session_1.0")
	if _, err := m.Create(CreateOptions{ID: "my-session_1.0", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
}

func TestInputCreatesSession(t *testing.T) {
	m, _ := newTestManager(t, &fakeHarness{})

	// No id: a new session with a generated id.
	p, err := m.Input("", CreateOptions{Agent: "fake"}, "hello")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	id := p.Session().ID()
	if got := p.Result(); got.SessionID != id || got.Output != "echo: hello" {
		t.Fatalf("result = %+v", got)
	}
	// Same id, no config: goes to the existing session.
	p2, err := m.Input(id, CreateOptions{}, "again")
	if err != nil || p2.Session() != p.Session() {
		t.Fatalf("follow-up: %v", err)
	}
	<-p2.Done()
	// Matching config is fine, a different one is a conflict.
	if p3, err := m.Input(id, CreateOptions{Agent: "fake", PermissionMode: "ask"}, "x"); err != nil {
		t.Fatalf("matching config: %v", err)
	} else {
		<-p3.Done()
	}
	if _, err := m.Input(id, CreateOptions{Model: "other"}, "x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed config err = %v, want ErrConflict", err)
	}
	// Unknown id without a harness cannot start a session.
	if _, err := m.Input("new-one", CreateOptions{}, "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing harness err = %v", err)
	}
	if _, err := m.Get("new-one"); err != ErrNotFound {
		t.Fatal("session created without a harness")
	}
}

func TestInputConcurrentFirstInputs(t *testing.T) {
	m, _ := newTestManager(t, &fakeHarness{block: make(chan struct{})})
	var wg sync.WaitGroup
	var created, busy atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Input("shared", CreateOptions{Agent: "fake"}, "hi")
			switch {
			case err == nil:
				created.Add(1)
			case errors.Is(err, ErrBusy):
				busy.Add(1)
			default:
				t.Errorf("unexpected err %v", err)
			}
		}()
	}
	wg.Wait()
	if created.Load() != 1 || busy.Load() != 7 || len(m.List()) != 1 {
		t.Fatalf("created=%d busy=%d sessions=%d", created.Load(), busy.Load(), len(m.List()))
	}
}

// askingHarness asks for permission once per input and reports the answer.
type askingHarness struct{}

func (askingHarness) Name() string            { return "asker" }
func (askingHarness) DisplayName() string     { return "Asker" }
func (askingHarness) Binary() (string, error) { return "/bin/true", nil }
func (askingHarness) Compact(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	return harness.Result{NativeSessionID: req.NativeSessionID}, nil
}
func (askingHarness) Run(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	d := req.Approve(ctx, harness.PermissionRequest{Tool: "Bash", Title: "rm -rf build", Input: json.RawMessage(`{"command":"rm -rf build"}`)})
	if ctx.Err() != nil {
		return harness.Result{}, ctx.Err()
	}
	if d.Allow {
		return harness.Result{Text: "allowed"}, nil
	}
	return harness.Result{Text: "denied: " + d.Message}, nil
}

func waitPending(t *testing.T, s *Session) PermissionInfo {
	t.Helper()
	for i := 0; i < 500; i++ {
		if pp := s.Info().PendingPermissions; len(pp) == 1 {
			return pp[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no pending permission request")
	return PermissionInfo{}
}

func TestPermissionApprovals(t *testing.T) {
	root := t.TempDir()
	m, err := NewManager(Config{WorkDir: root}, harness.NewRegistry(askingHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)

	for _, allow := range []bool{true, false} {
		p, err := m.Input("", CreateOptions{Agent: "asker", PermissionMode: "ask"}, "clean up")
		if err != nil {
			t.Fatal(err)
		}
		s := p.Session()
		pi := waitPending(t, s)
		if pi.Tool != "Bash" || pi.Title != "rm -rf build" || string(pi.Input) != `{"command":"rm -rf build"}` {
			t.Fatalf("pending = %+v", pi)
		}
		if err := m.Respond(s.ID(), "unknown", true, ""); !errors.Is(err, ErrNoPermission) {
			t.Fatalf("unknown request err = %v", err)
		}
		if err := m.Respond(s.ID(), pi.RequestID, allow, "not now"); err != nil {
			t.Fatal(err)
		}
		<-p.Done()
		want := "denied: not now"
		if allow {
			want = "allowed"
		}
		if got := p.Result().Output; got != want {
			t.Fatalf("output = %q, want %q", got, want)
		}
		if len(s.Info().PendingPermissions) != 0 {
			t.Fatal("pending permission not cleared")
		}
		// Answering twice is an error.
		if err := m.Respond(s.ID(), pi.RequestID, true, ""); !errors.Is(err, ErrNoPermission) {
			t.Fatalf("second answer err = %v", err)
		}
		replay, _, cancel := s.Subscribe(0)
		cancel()
		var seq []string
		for _, ev := range replay {
			if ev.Type == EventPermissionRequest || ev.Type == EventPermissionResponse {
				if ev.RequestID != pi.RequestID {
					t.Fatalf("event id = %q", ev.RequestID)
				}
				seq = append(seq, string(ev.Type)+":"+ev.Status)
			}
		}
		wantSeq := "permission_request:pending permission_response:denied"
		if allow {
			wantSeq = "permission_request:pending permission_response:allowed"
		}
		if got := strings.Join(seq, " "); got != wantSeq {
			t.Fatalf("events = %s, want %s", got, wantSeq)
		}
	}
}

func TestPermissionDeniedOnCancel(t *testing.T) {
	m, err := NewManager(Config{WorkDir: t.TempDir()}, harness.NewRegistry(askingHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	p, err := m.Input("", CreateOptions{Agent: "asker", PermissionMode: "ask"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	waitPending(t, p.Session())
	if err := m.Cancel(p.Session().ID()); err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if p.Result().Status != ResultCanceled || len(p.Session().Info().PendingPermissions) != 0 {
		t.Fatalf("result = %+v, pending = %v", p.Result(), p.Session().Info().PendingPermissions)
	}
}

func TestSessionEnv(t *testing.T) {
	f := &fakeHarness{reqs: make(chan harness.Request, 2)}
	m, _ := newTestManager(t, f)
	env := map[string]string{"ANTHROPIC_API_KEY": "sk-secret", "DEBUG": "1"}
	p, err := m.Input("envy", CreateOptions{Agent: "fake", Env: env}, "hi")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if r := <-f.reqs; r.Env["ANTHROPIC_API_KEY"] != "sk-secret" || r.Env["DEBUG"] != "1" {
		t.Fatalf("env not passed to harness: %v", r.Env)
	}
	if got := p.Session().Info().Env; strings.Join(got, ",") != "ANTHROPIC_API_KEY,DEBUG" {
		t.Fatalf("info env = %v, want names only", got)
	}
	// Repeating the same env is fine; a different one is a conflict.
	if p2, err := m.Input("envy", CreateOptions{Env: env}, "again"); err != nil {
		t.Fatal(err)
	} else {
		<-p2.Done()
		<-f.reqs
	}
	if _, err := m.Input("envy", CreateOptions{Env: map[string]string{"DEBUG": "2"}}, "x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed env err = %v", err)
	}
	if _, err := m.Input("", CreateOptions{Agent: "fake", Env: map[string]string{"LD_PRELOAD": "/x.so"}}, "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blocked env err = %v", err)
	}
}

func TestClosedIsLastEvent(t *testing.T) {
	m, err := NewManager(Config{WorkDir: t.TempDir()}, harness.NewRegistry(askingHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	p, err := m.Input("", CreateOptions{Agent: "asker", PermissionMode: "ask"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	s := p.Session()
	waitPending(t, s) // the input is blocked on a permission request
	if err := m.Delete(s.ID()); err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	replay, _, cancel := s.Subscribe(0)
	cancel()
	last := replay[len(replay)-1]
	if last.Type != EventStatus || last.Status != "closed" {
		t.Fatalf("last event = %s %s, want status closed", last.Type, last.Status)
	}
	if p.Result().Status != ResultCanceled {
		t.Fatalf("result = %+v", p.Result())
	}
}

func TestCompact(t *testing.T) {
	f := &fakeHarness{compacts: make(chan harness.Request, 1)}
	m, _ := newTestManager(t, f)
	s, _ := m.Create(CreateOptions{Agent: "fake"})

	// The agent has no conversation before its first input.
	if _, err := m.Compact(s.ID()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("compact before the first input: err = %v, want ErrInvalid", err)
	}
	if _, err := m.Compact("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("compact of an unknown session: err = %v", err)
	}
	send(t, m, s.ID(), "hi")

	p, err := m.Compact(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if r := p.Result(); r.Status != ResultCompleted {
		t.Fatalf("compaction = %+v", r)
	}
	if r := <-f.compacts; r.NativeSessionID != "native-1" {
		t.Fatalf("request = %+v, want a compaction of native-1", r)
	}
	// The compaction is not an input: last_result and the transcript keep
	// the conversation, and its status events are marked.
	info := s.Info()
	if info.Status != StatusIdle || info.LastResult == nil || info.LastResult.Input != "hi" {
		t.Fatalf("info = %+v", info)
	}
	events, _, cancel := s.Subscribe(0)
	cancel()
	var marked []string
	for _, e := range events {
		if e.Compaction {
			marked = append(marked, e.Status)
		}
	}
	if strings.Join(marked, ",") != "running,idle" {
		t.Fatalf("compaction events = %v", marked)
	}
	if tr := transcript(events, MaxHandoffBytes); strings.Count(tr, "User:") != 1 || !strings.Contains(tr, "User: hi") {
		t.Fatalf("transcript = %q", tr)
	}
}

func TestCompactBusy(t *testing.T) {
	f := &fakeHarness{block: make(chan struct{})}
	m, _ := newTestManager(t, f)
	s, _ := m.Create(CreateOptions{Agent: "fake"})
	p, _ := m.Send(s.ID(), "hi")
	if _, err := m.Compact(s.ID()); !errors.Is(err, ErrBusy) {
		t.Fatalf("compact while running: err = %v, want ErrBusy", err)
	}
	close(f.block)
	<-p.Done()

	// A running compaction keeps inputs out, and can be canceled.
	f.block = make(chan struct{})
	c, err := m.Compact(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Send(s.ID(), "again"); !errors.Is(err, ErrBusy) {
		t.Fatalf("input during a compaction: err = %v, want ErrBusy", err)
	}
	if err := m.Cancel(s.ID()); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if r := c.Result(); r.Status != ResultCanceled {
		t.Fatalf("canceled compaction = %+v", r)
	}
}
