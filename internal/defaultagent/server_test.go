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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	"google.golang.org/genai"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeGemini is the Gemini Interactions API, as an http.RoundTripper.
type fakeGemini struct {
	t       *testing.T
	respond func(body map[string]any) (int, string)
	// block, if set, holds requests until it is closed or the request is
	// cancelled.
	block chan struct{}

	mu     sync.Mutex
	bodies []map[string]any
	keys   []string
}

func (f *fakeGemini) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.String() != "https://gemini.test/v1beta/interactions" {
		f.t.Errorf("request = %s %s, want POST https://gemini.test/v1beta/interactions", r.Method, r.URL)
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("decoding request: %v", err)
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.keys = append(f.keys, r.Header.Get("x-goog-api-key"))
	f.mu.Unlock()
	if f.block != nil {
		select {
		case <-f.block:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	code, resp := f.respond(body)
	rec := httptest.NewRecorder()
	if json.Valid([]byte(resp)) {
		rec.Header().Set("Content-Type", "application/json")
	}
	rec.WriteHeader(code)
	_, _ = rec.WriteString(resp)
	return rec.Result(), nil
}

func (f *fakeGemini) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies
}

func newTestServer(t *testing.T, respond func(map[string]any) (int, string)) (*Server, *fakeGemini) {
	t.Helper()
	s, g, _ := newTestServerWithStore(t, respond)
	return s, g
}

func newTestServerWithStore(t *testing.T, respond func(map[string]any) (int, string)) (*Server, *fakeGemini, *memory.MemoryStore) {
	t.Helper()
	g := &fakeGemini{t: t, respond: respond}
	st := memory.NewStore()
	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "unused",
		HTTPClient:  &http.Client{Transport: g},
		HTTPOptions: genai.HTTPOptions{BaseURL: "https://gemini.test", APIVersion: geminiAPIVersion},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(st)
	if err != nil {
		t.Fatal(err)
	}
	s.gemini = gc
	s.apiKey = func(_ context.Context, atespace string) (string, error) {
		if atespace == "default" {
			return "key-1", nil
		}
		return "", errors.New("no such secret")
	}
	s.pollInterval = 10 * time.Millisecond
	return s, g, st
}

func reply(code int, body string) func(map[string]any) (int, string) {
	return func(map[string]any) (int, string) { return code, body }
}

func mustJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// newSession creates a session in the default atespace and returns its ID.
func newSession(t *testing.T, s *Server) string {
	t.Helper()
	sess, err := s.CreateSession(context.Background(), &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return sess.GetId()
}

func send(id, input string) *v1alpha1.SendRequest {
	return &v1alpha1.SendRequest{SessionId: id, Input: &v1alpha1.InputEvent{Text: input}}
}

// sendToEnd sends req, waits for its turn to end, and returns the session.
func sendToEnd(t *testing.T, s *Server, req *v1alpha1.SendRequest) *v1alpha1.Session {
	t.Helper()
	sess, err := s.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if sess.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || sess.GetId() == "" {
		t.Errorf("session after Send = %v, want IDLE with an ID", sess)
	}
	return sess
}

// outcome is what a session's events say about its most recent input.
type outcome struct {
	input, output, err string
	usage              *v1alpha1.Usage
	start, finish      bool
}

func (o outcome) GetInput() string          { return o.input }
func (o outcome) GetOutput() string         { return o.output }
func (o outcome) GetError() string          { return o.err }
func (o outcome) GetUsage() *v1alpha1.Usage { return o.usage }

// lastOutcome reads the outcome of the session's most recent input from its
// events: the input event, the output events after it, and the state event
// that ended it.
func lastOutcome(t *testing.T, s *Server, id string) outcome {
	t.Helper()
	var o outcome
	for _, ev := range getRecord(t, s, id).Events {
		switch e := ev.GetType().(type) {
		case *v1alpha1.Event_Input:
			o = outcome{input: e.Input.GetText(), start: ev.GetTime() != nil}
		case *v1alpha1.Event_Output:
			o.output += e.Output.GetText()
		case *v1alpha1.Event_State:
			if st := e.State; st.GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE {
				o.err, o.usage, o.finish = st.GetError(), st.GetUsage(), ev.GetTime() != nil
			}
		}
	}
	return o
}

type testRecord struct {
	Session *v1alpha1.Session
	Events  []*v1alpha1.Event
}

func getRecord(t *testing.T, s *Server, id string) testRecord {
	t.Helper()
	ctx := context.Background()
	rec, err := s.sessions.GetSession(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.sessions.ListSessionEvents(ctx, "default", id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return testRecord{Session: rec.Session, Events: events}
}

// describe returns the events as strings such as "3 output:Hello.", which
// checks their seq, type and main field.
func describe(events []*v1alpha1.Event) []string {
	var out []string
	for _, ev := range events {
		var d string
		switch t := ev.GetType().(type) {
		case *v1alpha1.Event_State:
			d = "state:" + strings.TrimPrefix(t.State.GetState().String(), "SESSION_STATE_")
			if t.State.GetError() != "" {
				d += ":" + t.State.GetError()
			}
		case *v1alpha1.Event_Thinking:
			d = "thinking:" + t.Thinking.GetText()
		case *v1alpha1.Event_Input:
			d = "input:" + t.Input.GetText()
		case *v1alpha1.Event_Output:
			d = "output:" + t.Output.GetText()
		case *v1alpha1.Event_Error:
			d = "error:" + t.Error.GetText()
		default:
			d = fmt.Sprintf("%T", t)
		}
		out = append(out, fmt.Sprintf("%d %s", ev.GetSeq(), d))
	}
	return out
}

func assertEvents(t *testing.T, got []*v1alpha1.Event, want ...string) {
	t.Helper()
	if d := describe(got); !slices.Equal(d, want) {
		t.Errorf("events = %q, want %q", d, want)
	}
}

func TestSend_Completed(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, `{
	  "id": "upstream-1",
	  "status": "completed",
	  "steps": [
	    {"type": "thought", "signature": "sig", "summary": [{"type": "text", "text": "Thinking."}]},
	    {"type": "google_search_call", "id": "gs1", "arguments": {"queries": ["x"]}},
	    {"type": "model_output", "content": [
	      {"type": "image", "data": "cG5n", "mime_type": "image/png"},
	      {"type": "text", "text": "Hello."}
	    ]}
	  ],
	  "usage": {"total_input_tokens": 7, "total_output_tokens": 23, "total_cached_tokens": 2, "total_thought_tokens": 49, "total_tokens": 79}
	}`))
	sess := sendToEnd(t, s, send(newSession(t, s), "Hi."))

	wantBody := mustJSON(t, fmt.Sprintf(`{
	  "model": %q,
	  "store": false,
	  "input": [{"type": "user_input", "content": [{"type": "text", "text": "Hi."}]}]
	}`, model.DefaultModel))
	if got := g.requests(); len(got) != 1 || !reflect.DeepEqual(got[0], wantBody) {
		t.Errorf("Gemini request = %v, want %v", got, wantBody)
	}
	if g.keys[0] != "key-1" {
		t.Errorf("x-goog-api-key = %q, want key-1", g.keys[0])
	}

	if sess.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || sess.GetAtespace() != "default" {
		t.Errorf("session = %v, want IDLE in atespace default", sess)
	}
	res := lastOutcome(t, s, sess.GetId())
	if !res.finish || res.GetInput() != "Hi." || res.GetOutput() != "Hello." || res.GetError() != "" || !res.start || !res.finish {
		t.Errorf("last result = %v, want COMPLETED with output Hello.", res)
	}
	if u := res.GetUsage(); u.GetInputTokens() != 7 || u.GetOutputTokens() != 23 || u.GetCachedTokens() != 2 || u.GetTotalTokens() != 79 {
		t.Errorf("usage = %v, want 7 in, 23 out, 2 cached, 79 total", u)
	}
	rec := getRecord(t, s, sess.GetId())
	assertEvents(t, rec.Events, "1 state:RUNNING", "2 input:Hi.", "3 thinking:Thinking.", "4 output:Hello.", "5 state:IDLE")
	if st := rec.Events[4].GetState(); st.GetUsage().GetTotalTokens() != 79 {
		t.Errorf("completed event = %v, want the usage", st)
	}

	got, err := s.GetSession(context.Background(), &v1alpha1.GetSessionRequest{SessionId: sess.GetId()})
	if err != nil || got.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE {
		t.Errorf("GetSession = %v, %v", got, err)
	}
}

func TestCreateSession(t *testing.T) {
	ctx := context.Background()
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))

	sess, err := s.CreateSession(ctx, &v1alpha1.CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := uuid.Validate(sess.GetId()); err != nil {
		t.Errorf("generated session ID %q: %v", sess.GetId(), err)
	}
	if sess.GetAtespace() != "default" || sess.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || sess.GetCreateTime() == nil {
		t.Errorf("session = %v, want IDLE in atespace default", sess)
	}
	if got, err := s.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: sess.GetId()}); err != nil || got.GetId() != sess.GetId() {
		t.Errorf("GetSession = %v, %v", got, err)
	}
	if events := getRecord(t, s, sess.GetId()).Events; len(events) != 0 {
		t.Errorf("events of a new session = %q, want none", describe(events))
	}
	if len(g.requests()) != 0 {
		t.Error("CreateSession called Gemini")
	}

	// A client-chosen ID can be used once.
	const id = "550e8400-e29b-41d4-a716-446655440002"
	if _, err := s.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: id}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("second CreateSession: error = %v, want AlreadyExists", err)
	}

	// A deleted session is not recreated by Send.
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, send(id, "Hi.")); status.Code(err) != codes.NotFound {
		t.Errorf("Send to a deleted session: error = %v, want NotFound", err)
	}
	if _, err := s.sessions.GetSession(ctx, "default", id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Send recreated a deleted session: %v", err)
	}
}

func TestSend_ContinuesSession(t *testing.T) {
	s, g := newTestServer(t, func(body map[string]any) (int, string) {
		if len(body["input"].([]any)) == 1 {
			return http.StatusOK, `{"status": "completed", "steps": [
			  {"type": "thought", "signature": "sig"},
			  {"type": "model_output", "content": [{"type": "text", "text": "Hi, Jaana."}]}
			]}`
		}
		return http.StatusOK, `{"status": "completed", "steps": [{"type": "model_output", "content": [{"type": "text", "text": "Jaana."}]}]}`
	})
	// The client chooses the session ID when it creates it.
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	if _, err := s.CreateSession(context.Background(), &v1alpha1.CreateSessionRequest{SessionId: sessionID}); err != nil {
		t.Fatal(err)
	}
	first := send(sessionID, "I am Jaana.")
	first.PermissionMode = v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS
	sess := sendToEnd(t, s, first)
	if sess.GetId() != sessionID {
		t.Fatalf("session ID = %q, want %s", sess.GetId(), sessionID)
	}

	// A later input continues the same conversation.
	sess = sendToEnd(t, s, send(sessionID, "Who am I?"))
	if res := lastOutcome(t, s, sess.GetId()); !res.finish || res.GetOutput() != "Jaana." {
		t.Errorf("session = %v, want COMPLETED with output Jaana.", sess)
	}
	// The model gets the whole conversation, with the thought as it sent it.
	want := []any{
		map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "I am Jaana."}}},
		map[string]any{"type": "thought", "signature": "sig"},
		map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "Hi, Jaana."}}},
		map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "Who am I?"}}},
	}
	if got := g.requests()[1]["input"]; !reflect.DeepEqual(got, want) {
		t.Errorf("second Gemini input = %v, want %v", got, want)
	}
	assertEvents(t, getRecord(t, s, sessionID).Events,
		"1 state:RUNNING", "2 input:I am Jaana.", "3 output:Hi, Jaana.", "4 state:IDLE",
		"5 state:RUNNING", "6 input:Who am I?", "7 output:Jaana.", "8 state:IDLE")
}

func TestSend_ContextCanceled(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	id := newSession(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Send(ctx, send(id, "Hi.")); status.Code(err) != codes.Canceled {
		t.Fatalf("Send with canceled context: error = %v, want Canceled", err)
	}
	if events := getRecord(t, s, id).Events; len(events) != 0 {
		t.Errorf("canceled Send persisted events: %q", describe(events))
	}
}

func TestSend_GeminiErrors(t *testing.T) {
	tests := []struct {
		name        string
		code        int
		body        string
		wantContain string
	}{
		{"quota", http.StatusTooManyRequests, `{"error": {"code": 429, "message": "Quota exceeded."}}`, "gemini:"},
		{"bad key", http.StatusForbidden, `{"error": {"message": "API key not valid."}}`, "API key not valid."},
		{"server error", http.StatusInternalServerError, `oops`, "gemini:"},
		{"incomplete status", http.StatusOK, `{"status": "incomplete"}`, `status "incomplete"`},
		{"failed status", http.StatusOK, `{"status": "failed"}`, `status "failed"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, g := newTestServer(t, reply(tt.code, tt.body))
			sess := sendToEnd(t, s, send(newSession(t, s), "Hi."))
			res := lastOutcome(t, s, sess.GetId())
			if sess.GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE || res.GetError() == "" || !strings.Contains(res.GetError(), tt.wantContain) || !res.finish {
				t.Errorf("session = %v (res=%+v), want IDLE/FAILED containing %q", sess, res, tt.wantContain)
			}
			assertEvents(t, getRecord(t, s, sess.GetId()).Events,
				"1 state:RUNNING", "2 input:Hi.", "3 error:"+res.GetError(), "4 state:IDLE:"+res.GetError())

			// The session goes on: the failed input is not part of the
			// conversation.
			g.mu.Lock()
			g.bodies = nil
			g.respond = reply(http.StatusOK, twoStepReply)
			g.mu.Unlock()
			sess = sendToEnd(t, s, send(sess.GetId(), "Again."))
			if res := lastOutcome(t, s, sess.GetId()); !res.finish || res.GetError() != "" {
				t.Errorf("result after a failed input = %v, want COMPLETED", res)
			}
			if got := g.requests()[0]["input"].([]any); len(got) != 1 {
				t.Errorf("Gemini input after a failed input = %v, want only the new input", got)
			}
		})
	}
}

func TestRequestErrors(t *testing.T) {
	ctx := context.Background()
	sendErr := func(req *v1alpha1.SendRequest) func(*Server) error {
		return func(s *Server) error {
			_, err := s.Send(ctx, req)
			return err
		}
	}
	tests := []struct {
		name     string
		call     func(*Server) error
		wantCode codes.Code
		wantMsg  string
	}{
		{"send without id", sendErr(&v1alpha1.SendRequest{Input: &v1alpha1.InputEvent{Text: "Hi."}}), codes.InvalidArgument, "session_id"},
		{"send to unknown", sendErr(send("550e8400-e29b-41d4-a716-446655440001", "Hi.")), codes.NotFound, "not found"},
		{"no input", sendErr(&v1alpha1.SendRequest{SessionId: "s"}), codes.InvalidArgument, "blank"},
		{"empty input", sendErr(send("s", "")), codes.InvalidArgument, "blank"},
		{"blank input", sendErr(send("s", " \n")), codes.InvalidArgument, "blank"},
		{"missing api key", func(s *Server) error {
			sess, err := s.CreateSession(ctx, &v1alpha1.CreateSessionRequest{Atespace: "other"})
			if err != nil {
				return err
			}
			_, err = s.Send(ctx, &v1alpha1.SendRequest{Atespace: "other", SessionId: sess.GetId(), Input: &v1alpha1.InputEvent{Text: "Hi."}})
			return err
		}, codes.FailedPrecondition, "API key"},
		{"create with non-UUID id", func(s *Server) error {
			_, err := s.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: "nope"})
			return err
		}, codes.InvalidArgument, "UUID"},
		{"get unknown", func(s *Server) error {
			_, err := s.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: "nope"})
			return err
		}, codes.NotFound, "nope"},
		{"get without id", func(s *Server) error {
			_, err := s.GetSession(ctx, &v1alpha1.GetSessionRequest{})
			return err
		}, codes.InvalidArgument, "session_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, g := newTestServer(t, reply(http.StatusOK, `{"status": "completed"}`))
			err := tt.call(s)
			if status.Code(err) != tt.wantCode || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want %v containing %q", err, tt.wantCode, tt.wantMsg)
			}
			if len(g.requests()) != 0 {
				t.Error("an invalid request reached Gemini")
			}
		})
	}
}

// TestPermissionsAndCompaction checks the RPCs the default agent has nothing
// to do for: it runs no tools and does not compact.
func TestPermissionsAndCompaction(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	sess := sendToEnd(t, s, send(newSession(t, s), "Hi."))
	if len(sess.GetPendingPermissions()) != 0 {
		t.Errorf("pending permissions = %v, want none", sess.GetPendingPermissions())
	}
	if _, err := s.Cancel(ctx, &v1alpha1.CancelRequest{SessionId: sess.GetId()}); status.Code(err) != codes.Unimplemented {
		t.Errorf("Cancel: error = %v, want Unimplemented", err)
	}
	if _, err := s.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: sess.GetId(), Id: "p1", Decision: v1alpha1.PermissionDecision_PERMISSION_DECISION_DENY}); status.Code(err) != codes.Unimplemented {
		t.Errorf("AnswerPermission: error = %v, want Unimplemented", err)
	}
	if _, err := s.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: sess.GetId()}); status.Code(err) != codes.Unimplemented {
		t.Errorf("CompactSession: error = %v, want Unimplemented", err)
	}
}

// fakeEventStream records the events StreamEvents sends.
type fakeEventStream struct {
	grpc.ServerStream
	ctx context.Context

	mu     sync.Mutex
	events []*v1alpha1.Event
	// sent receives after each Send.
	sent chan struct{}
}

func (f *fakeEventStream) Context() context.Context { return f.ctx }

func (f *fakeEventStream) Send(ev *v1alpha1.Event) error {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
	f.sent <- struct{}{}
	return nil
}

func (f *fakeEventStream) received() []*v1alpha1.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// streamInBackground runs StreamEvents for id until the test ends and
// returns its stream and a channel with its result.
func streamInBackground(t *testing.T, s *Server, id string, since int64) (*fakeEventStream, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	stream := &fakeEventStream{ctx: ctx, sent: make(chan struct{}, 100)}
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- s.StreamEvents(&v1alpha1.StreamEventsRequest{SessionId: id, SinceSeq: since}, stream)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	return stream, done
}

// waitEvents waits until stream sent n events and returns them.
func waitEvents(t *testing.T, stream *fakeEventStream, n int) []*v1alpha1.Event {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for len(stream.received()) < n {
		select {
		case <-stream.sent:
		case <-timeout:
			t.Fatalf("timed out waiting for %d events; got %q", n, describe(stream.received()))
		}
	}
	return stream.received()
}

const twoStepReply = `{"status": "completed", "steps": [
  {"type": "thought", "signature": "sig"},
  {"type": "model_output", "content": [{"type": "text", "text": "Hello."}]}
]}`

func TestStreamEvents_FollowsSession(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	sess := sendToEnd(t, s, send(newSession(t, s), "Hi."))
	stream, _ := streamInBackground(t, s, sess.GetId(), 0)
	assertEvents(t, waitEvents(t, stream, 4), "1 state:RUNNING", "2 input:Hi.", "3 output:Hello.", "4 state:IDLE")

	// The stream stays open while the session is idle, and follows the next
	// input.
	if _, err := s.Send(context.Background(), send(sess.GetId(), "Again.")); err != nil {
		t.Fatal(err)
	}
	if got := waitEvents(t, stream, 8); got[7].GetSeq() != 8 || got[7].GetState().GetState() != v1alpha1.SessionState_SESSION_STATE_IDLE {
		t.Errorf("events = %q, want 8 ending with IDLE", describe(got))
	}
}

func TestStreamEvents_SinceSeq(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	sess := sendToEnd(t, s, send(newSession(t, s), "Hi."))
	stream, _ := streamInBackground(t, s, sess.GetId(), 2)
	assertEvents(t, waitEvents(t, stream, 2), "3 output:Hello.", "4 state:IDLE")
}

func TestStreamEvents_OtherReplica(t *testing.T) {
	a, _, st := newTestServerWithStore(t, reply(http.StatusOK, twoStepReply))
	b, err := NewServer(st)
	if err != nil {
		t.Fatal(err)
	}
	b.pollInterval = 10 * time.Millisecond
	sess := sendToEnd(t, a, send(newSession(t, a), "Hi."))
	stream, _ := streamInBackground(t, b, sess.GetId(), 0)
	assertEvents(t, waitEvents(t, stream, 4), "1 state:RUNNING", "2 input:Hi.", "3 output:Hello.", "4 state:IDLE")
	sendToEnd(t, a, send(sess.GetId(), "Again."))
	if got := waitEvents(t, stream, 8); got[7].GetSeq() != 8 {
		t.Errorf("events = %q, want 8 events on replica b", describe(got))
	}
}

func TestStreamEvents_Errors(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	for _, tt := range []struct {
		name string
		req  *v1alpha1.StreamEventsRequest
		want codes.Code
	}{
		{"no id", &v1alpha1.StreamEventsRequest{}, codes.InvalidArgument},
		{"negative since_seq", &v1alpha1.StreamEventsRequest{SessionId: "s", SinceSeq: -1}, codes.InvalidArgument},
		{"unknown", &v1alpha1.StreamEventsRequest{SessionId: "nope"}, codes.NotFound},
	} {
		stream := &fakeEventStream{ctx: context.Background(), sent: make(chan struct{}, 1)}
		if err := s.StreamEvents(tt.req, stream); status.Code(err) != tt.want {
			t.Errorf("%s: error = %v, want %v", tt.name, err, tt.want)
		}
	}
}

func TestDeleteSession(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))

	done := sendToEnd(t, s, send(newSession(t, s), "Hi."))
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: done.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sessions.GetSession(ctx, "default", done.GetId()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted session: error = %v, want ErrNotFound", err)
	}
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: done.GetId()}); status.Code(err) != codes.NotFound {
		t.Errorf("second delete: error = %v, want NotFound", err)
	}

	// Deleting a watched session ends its stream with CLOSED.
	watched := sendToEnd(t, s, send(newSession(t, s), "Hi."))
	stream, streamDone := streamInBackground(t, s, watched.GetId(), 0)
	waitEvents(t, stream, 4)
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: watched.GetId()}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-streamDone:
		if err != nil {
			t.Errorf("stream of a deleted session: error = %v, want none", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not end after the session was deleted")
	}
	got := stream.received()
	if got[len(got)-1].GetState().GetState() != v1alpha1.SessionState_SESSION_STATE_CLOSED {
		t.Errorf("last event = %q, want CLOSED", describe(got))
	}

	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("delete without id: error = %v, want InvalidArgument", err)
	}
}
