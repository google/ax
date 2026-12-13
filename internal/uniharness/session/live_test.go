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
	"sync"
	"testing"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
)

// liveHarness is a harness.Live fake. Its processes count their inputs and
// record how they were started.
type liveHarness struct {
	fakeHarness
	mu     sync.Mutex
	starts []harness.Request
	procs  []*fakeProc
}

func (h *liveHarness) Start(req harness.Request) (harness.Process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := &fakeProc{exited: make(chan struct{}), hanging: make(chan struct{}, 1)}
	h.starts = append(h.starts, req)
	h.procs = append(h.procs, p)
	return p, nil
}

func (h *liveHarness) snapshot() ([]harness.Request, []*fakeProc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]harness.Request(nil), h.starts...), append([]*fakeProc(nil), h.procs...)
}

type fakeProc struct {
	mu          sync.Mutex
	inputs      int
	compactions int
	once        sync.Once
	exited      chan struct{}
	hanging     chan struct{} // receives when a "hang" input arrives
}

func (p *fakeProc) Send(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	if req.Prompt == "hang" {
		p.hanging <- struct{}{}
		<-ctx.Done()
		p.Close() // like the real thing: a canceled input stops the process
		return harness.Result{}, ctx.Err()
	}
	p.mu.Lock()
	p.inputs++
	n := p.inputs
	p.mu.Unlock()
	emit(harness.Event{Type: harness.EventSession, NativeID: "native-1"})
	text := req.Prompt
	if n > 1 {
		text += " (reused)"
	}
	return harness.Result{NativeSessionID: "native-1", Text: text}, nil
}

func (p *fakeProc) Compact(ctx context.Context, req harness.Request, emit func(harness.Event)) (harness.Result, error) {
	p.mu.Lock()
	p.compactions++
	p.mu.Unlock()
	return harness.Result{NativeSessionID: req.NativeSessionID}, nil
}

func (p *fakeProc) Exited() <-chan struct{} { return p.exited }
func (p *fakeProc) Close()                  { p.once.Do(func() { close(p.exited) }) }

func (p *fakeProc) closed() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func send(t *testing.T, m *Manager, id, input string) Result {
	t.Helper()
	p, err := m.Send(id, input)
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	return p.Result()
}

func waitClosed(t *testing.T, p *fakeProc) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("agent process was not stopped")
	}
}

func TestLiveProcessReused(t *testing.T) {
	h := &liveHarness{}
	m, _ := newTestManager(t, h)
	s, err := m.Create(CreateOptions{Agent: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if r := send(t, m, s.ID(), "one"); r.Output != "one" {
		t.Fatalf("result = %+v", r)
	}
	if r := send(t, m, s.ID(), "two"); r.Output != "two (reused)" {
		t.Fatalf("result = %+v, want the same process", r)
	}
	starts, procs := h.snapshot()
	if len(starts) != 1 || starts[0].NativeSessionID != "" {
		t.Fatalf("starts = %+v, want one fresh start", starts)
	}

	// A canceled input stops the process; the next input starts a new one
	// that resumes the conversation.
	p, err := m.Send(s.ID(), "hang")
	if err != nil {
		t.Fatal(err)
	}
	<-procs[0].hanging
	if err := m.Cancel(s.ID()); err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if r := send(t, m, s.ID(), "three"); r.Output != "three" {
		t.Fatalf("result = %+v, want a new process", r)
	}
	starts, procs = h.snapshot()
	if len(starts) != 2 || starts[1].NativeSessionID != "native-1" || !procs[0].closed() {
		t.Fatalf("starts = %+v", starts)
	}

	// Deleting the session stops its process.
	if err := m.Delete(s.ID()); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, procs[1])
}

func TestLiveProcessIdleStop(t *testing.T) {
	h := &liveHarness{}
	m, _ := newTestManager(t, h)
	s, _ := m.Create(CreateOptions{Agent: "fake"})
	send(t, m, s.ID(), "one")
	_, procs := h.snapshot()

	m.reapIdle(time.Now()) // recently used: kept
	if procs[0].closed() {
		t.Fatal("process stopped too early")
	}
	m.reapIdle(time.Now().Add(m.cfg.AgentIdleTimeout + time.Second))
	waitClosed(t, procs[0])
	if _, err := m.Get(s.ID()); err != nil {
		t.Fatal("the session itself must stay")
	}
	if r := send(t, m, s.ID(), "two"); r.Output != "two" {
		t.Fatalf("result = %+v, want a new process", r)
	}
	if starts, _ := h.snapshot(); len(starts) != 2 || starts[1].NativeSessionID != "native-1" {
		t.Fatalf("starts = %+v", starts)
	}
}

func TestShutdownStopsLiveProcesses(t *testing.T) {
	h := &liveHarness{}
	m, _ := newTestManager(t, h)
	s, _ := m.Create(CreateOptions{Agent: "fake"})
	send(t, m, s.ID(), "one")
	m.Shutdown()
	_, procs := h.snapshot()
	if !procs[0].closed() {
		t.Fatal("process survived Shutdown")
	}
}

// A compaction goes to the session's running agent process, which holds the
// conversation.
func TestLiveProcessCompact(t *testing.T) {
	h := &liveHarness{}
	m, _ := newTestManager(t, h)
	s, _ := m.Create(CreateOptions{Agent: "fake"})
	send(t, m, s.ID(), "one")
	p, err := m.Compact(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	_, procs := h.snapshot()
	if len(procs) != 1 || procs[0].compactions != 1 || procs[0].closed() {
		t.Fatalf("processes = %d, want one that compacted and stays", len(procs))
	}
	if r := send(t, m, s.ID(), "two"); r.Output != "two (reused)" {
		t.Fatalf("result = %+v, want the same process", r)
	}
}

// Changing permission_mode stops the running live process and launches a new
// one that resumes the same native conversation under the new mode.
func TestLiveProcessPermissionModeChange(t *testing.T) {
	h := &liveHarness{}
	m, _ := newTestManager(t, h)
	p, err := m.Input("", CreateOptions{Agent: "fake", PermissionMode: string(harness.PermissionAsk)}, "one")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	id := p.Session().ID()

	// Escalating to bypass while AllowBypass is false fails without touching the process.
	if _, err := m.Input(id, CreateOptions{PermissionMode: string(harness.PermissionBypass)}, "nope"); err == nil {
		t.Fatal("expected bypass change to be rejected when AllowBypass is false")
	}
	_, procs := h.snapshot()
	if len(procs) != 1 || procs[0].closed() {
		t.Fatalf("rejected permission change disturbed process: %d closed=%v", len(procs), procs[0].closed())
	}

	p, err = m.Input(id, CreateOptions{PermissionMode: string(harness.PermissionAcceptEdits)}, "two")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	starts, procs := h.snapshot()
	if len(starts) != 2 || starts[1].PermissionMode != harness.PermissionAcceptEdits || starts[1].NativeSessionID != "native-1" {
		t.Fatalf("starts = %+v", starts)
	}
	waitClosed(t, procs[0])
	if got := p.Session().Info().PermissionMode; got != harness.PermissionAcceptEdits {
		t.Fatalf("session permission_mode = %q, want accept_edits", got)
	}
}
