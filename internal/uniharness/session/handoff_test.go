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
	"errors"
	"strings"
	"testing"

	"github.com/google/ax/internal/uniharness/harness"
)

// otherHarness is a second fakeHarness, registered as "other".
type otherHarness struct{ *fakeHarness }

func (otherHarness) Name() string        { return "other" }
func (otherHarness) DisplayName() string { return "Other" }

func newSwitchManager(t *testing.T, hs ...harness.Harness) *Manager {
	t.Helper()
	m, err := NewManager(Config{WorkDir: t.TempDir()}, harness.NewRegistry(hs...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return m
}

func TestSwitchAgent(t *testing.T) {
	fake := &fakeHarness{reqs: make(chan harness.Request, 8)}
	other := otherHarness{&fakeHarness{reqs: make(chan harness.Request, 8)}}
	m := newSwitchManager(t, fake, other)

	p, err := m.Input("", CreateOptions{Agent: "fake", Model: "m1"}, "first question")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	<-fake.reqs
	s := p.Session()
	id := s.ID()

	// An unknown agent is rejected and changes nothing.
	if _, err := m.Input(id, CreateOptions{Agent: "nope"}, "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown agent err = %v, want ErrInvalid", err)
	}
	if got := s.Info().Agent; got != "fake" {
		t.Fatalf("agent = %q after a rejected switch", got)
	}

	// Another agent takes over: it starts a conversation of its own and is
	// given the session's history with the input.
	p, err = m.Input(id, CreateOptions{Agent: "other", Model: "m2"}, "second question")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	req := <-other.reqs
	for _, want := range []string{"User: first question", "Assistant (fake):", "echo: first question"} {
		if !strings.Contains(req.Prompt, want) {
			t.Errorf("hand-off prompt lacks %q:\n%s", want, req.Prompt)
		}
	}
	if !strings.HasSuffix(req.Prompt, "second question") {
		t.Errorf("hand-off prompt must end with the input:\n%s", req.Prompt)
	}
	if req.NativeSessionID != "" || req.Model != "m2" {
		t.Errorf("request = native %q model %q, want a new conversation with m2", req.NativeSessionID, req.Model)
	}
	if in := s.Info(); in.Agent != "other" || in.Model != "m2" {
		t.Errorf("info = agent %q model %q", in.Agent, in.Model)
	}
	// Clients see the input, not the transcript.
	if got := p.Result().Input; got != "second question" {
		t.Errorf("result input = %q", got)
	}
	replay, _, cancel := s.Subscribe(0)
	cancel()
	var agents []string
	var curAgent string
	for _, e := range replay {
		if e.Type == EventStatus && e.Status == string(StatusRunning) {
			curAgent = e.Agent
		} else if e.Type == EventInput {
			agents = append(agents, curAgent+":"+e.Text)
		}
	}
	if got := strings.Join(agents, ","); got != "fake:first question,other:second question" {
		t.Errorf("running events = %s", got)
	}

	// The next input resumes the new agent's own conversation.
	p, err = m.Input(id, CreateOptions{Agent: "other"}, "third question")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if req := <-other.reqs; req.Prompt != "third question" || req.NativeSessionID != "native-1" {
		t.Errorf("follow-up request = prompt %q native %q", req.Prompt, req.NativeSessionID)
	}

	// Switching back hands over everything again; the model falls back to
	// the agent's default when none is sent.
	p, err = m.Input(id, CreateOptions{Agent: "fake"}, "fourth question")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	req = <-fake.reqs
	for _, want := range []string{"User: first question", "User: second question", "Assistant (other):", "User: third question"} {
		if !strings.Contains(req.Prompt, want) {
			t.Errorf("second hand-off prompt lacks %q:\n%s", want, req.Prompt)
		}
	}
	if req.NativeSessionID != "" || req.Model != "" {
		t.Errorf("request = native %q model %q, want a new conversation with the default model", req.NativeSessionID, req.Model)
	}
}

func TestSwitchAgentWhilePermissionWaiting(t *testing.T) {
	m := newSwitchManager(t, askingHarness{}, &fakeHarness{})
	p, err := m.Input("", CreateOptions{Agent: "asker"}, "do it")
	if err != nil {
		t.Fatal(err)
	}
	s := p.Session()
	pp := waitPending(t, s)

	_, err = m.Input(s.ID(), CreateOptions{Agent: "fake"}, "x")
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "permission request is waiting") {
		t.Fatalf("switch while a permission waits: err = %v", err)
	}
	if got := s.Info().Agent; got != "asker" {
		t.Fatalf("agent = %q, want asker", got)
	}
	if err := m.Respond(s.ID(), pp.RequestID, true, ""); err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if got := p.Result().Output; got != "allowed" {
		t.Fatalf("output = %q", got)
	}
}

func TestTranscript(t *testing.T) {
	ev := func(typ harness.EventType, status, text string) StreamEvent {
		return StreamEvent{Status: status, Event: harness.Event{Type: typ, Text: text}}
	}
	events := []StreamEvent{
		ev(harness.EventText, "", "tail of an input that is no longer retained"),
		ev(EventStatus, "idle", "old answer"),
		ev(EventStatus, "running", ""),
		ev(EventInput, "", "one"),
		{Event: harness.Event{Type: harness.EventToolUse, Tool: "Bash", Text: "go test ./..."}},
		ev(harness.EventText, "", "partial "),
		ev(harness.EventText, "", "answer"),
		{Status: "idle", Error: "canceled", Event: harness.Event{Type: EventStatus}},
		ev(EventStatus, "running", ""),
		ev(EventInput, "", "two"),
		ev(harness.EventText, "", "second answer"),
		ev(EventStatus, "idle", ""),
	}
	want := "User: one\n\nAssistant:\n[tool Bash go test ./...]\npartial answer\n[canceled by the user]\n\n" +
		"User: two\n\nAssistant:\nsecond answer\n\n"
	if got := transcript(events, MaxHandoffBytes); got != want {
		t.Errorf("transcript =\n%q\nwant\n%q", got, want)
	}
	// Too long: the oldest input goes first.
	got := transcript(events, 60)
	if want := "[earlier conversation omitted]\n\nUser: two\n\nAssistant:\nsecond answer\n\n"; got != want {
		t.Errorf("short transcript =\n%q\nwant\n%q", got, want)
	}
	// A single input that is too long keeps its end.
	if got := transcript(events, 20); !strings.HasSuffix(got, "second answer\n\n") || len(got) > 20+len("[earlier conversation omitted]\n\n") {
		t.Errorf("clipped transcript = %q", got)
	}
	if got := transcript(nil, 100); got != "" {
		t.Errorf("empty transcript = %q", got)
	}
}
