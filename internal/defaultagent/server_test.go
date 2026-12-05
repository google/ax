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

	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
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
	rec.WriteHeader(code)
	_, _ = rec.WriteString(resp)
	return rec.Result(), nil
}

func (f *fakeGemini) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies
}

type staticResolver map[string]*Agent

func (r staticResolver) ResolveAgent(_ context.Context, atespace, name string) (*Agent, error) {
	if a, ok := r[atespace+"/"+name]; ok {
		return a, nil
	}
	return nil, status.Errorf(codes.NotFound, "agent %q not found", name)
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
	agents := staticResolver{"default/bot": {
		Model:             "gemini-test",
		APIKey:            "key-1",
		SystemInstruction: "Review code.",
		GenerationConfig:  map[string]any{"max_output_tokens": 100.0},
	}}
	s := NewServer(agents, st, WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}))
	s.retryBackoff = time.Millisecond
	t.Cleanup(s.wg.Wait)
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

func send(input string) *v1alpha1.SendRequest {
	return &v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Input: &v1alpha1.InputEvent{Text: input}}
}

// sendToEnd sends req, waits for its turn to end, and returns the session.
func sendToEnd(t *testing.T, s *Server, req *v1alpha1.SendRequest) *v1alpha1.Session {
	t.Helper()
	sess, err := s.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res := sess.GetLastResult(); sess.GetStatus() != v1alpha1.Status_STATUS_RUNNING || sess.GetId() == "" || res.GetStatus() != v1alpha1.Status_STATUS_RUNNING || res.GetInput() != req.GetInput().GetText() {
		t.Errorf("session after Send = %v, want RUNNING with an ID and the input", sess)
	}
	s.wg.Wait()
	return getRecord(t, s, sess.GetId()).Session
}

func getRecord(t *testing.T, s *Server, id string) *store.SessionRecord {
	t.Helper()
	rec, err := s.sessions.GetSession(context.Background(), "default", id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// describe returns the events as strings such as "3 output:Hello.", which
// checks their seq, type and main field.
func describe(events []*v1alpha1.Event) []string {
	var out []string
	for _, ev := range events {
		var d string
		switch t := ev.GetType().(type) {
		case *v1alpha1.Event_Status:
			d = "status:" + strings.TrimPrefix(t.Status.GetStatus().String(), "STATUS_")
			if t.Status.GetError() != "" {
				d += ":" + t.Status.GetError()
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
	sess := sendToEnd(t, s, send("Hi."))

	wantBody := mustJSON(t, `{
	  "model": "gemini-test",
	  "store": false,
	  "system_instruction": "Review code.",
	  "input": [{"type": "user_input", "content": [{"type": "text", "text": "Hi."}]}],
	  "generation_config": {"max_output_tokens": 100}
	}`)
	if got := g.requests(); len(got) != 1 || !reflect.DeepEqual(got[0], wantBody) {
		t.Errorf("Gemini request = %v, want %v", got, wantBody)
	}
	if g.keys[0] != "key-1" {
		t.Errorf("x-goog-api-key = %q, want key-1", g.keys[0])
	}

	if sess.GetStatus() != v1alpha1.Status_STATUS_IDLE || sess.GetAgent().GetAtespace() != "default" || sess.GetAgent().GetName() != "bot" || sess.GetPermissionMode() != v1alpha1.PermissionMode_PERMISSION_MODE_ASK {
		t.Errorf("session = %v, want IDLE for default/bot in ask mode", sess)
	}
	res := sess.GetLastResult()
	if res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED || res.GetInput() != "Hi." || res.GetOutput() != "Hello." || res.GetError() != "" || res.GetStartTime() == nil || res.GetFinishTime() == nil {
		t.Errorf("last result = %v, want COMPLETED with output Hello.", res)
	}
	if u := res.GetUsage(); u.GetInputTokens() != 7 || u.GetOutputTokens() != 23 || u.GetCachedTokens() != 2 || u.GetTotalTokens() != 79 {
		t.Errorf("usage = %v, want 7 in, 23 out, 2 cached, 79 total", u)
	}
	rec := getRecord(t, s, sess.GetId())
	assertEvents(t, rec.Events, "1 status:RUNNING", "2 input:Hi.", "3 thinking:Thinking.", "4 output:Hello.", "5 status:COMPLETED", "6 status:IDLE")
	if st := rec.Events[0].GetStatus(); st.GetAgent().GetName() != "bot" {
		t.Errorf("running event = %v, want the agent", st)
	}
	if st := rec.Events[4].GetStatus(); st.GetUsage().GetTotalTokens() != 79 {
		t.Errorf("completed event = %v, want the usage", st)
	}

	got, err := s.GetSession(context.Background(), &v1alpha1.GetSessionRequest{SessionId: sess.GetId()})
	if err != nil || got.GetLastResult().GetOutput() != "Hello." {
		t.Errorf("GetSession = %v, %v", got, err)
	}
}

func TestSend_DefaultAgent(t *testing.T) {
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, `{"status": "completed", "steps": []}`)}
	agents := staticResolver{"default/": {Model: "gemini-default", APIKey: "key-0"}}
	s := NewServer(agents, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}))
	sess := sendToEnd(t, s, &v1alpha1.SendRequest{Input: &v1alpha1.InputEvent{Text: "Hi."}})
	if sess.GetLastResult().GetStatus() != v1alpha1.Status_STATUS_COMPLETED || sess.GetAgent().GetName() != "" || sess.GetAgent().GetAtespace() != "default" {
		t.Errorf("session = %v, want COMPLETED for the default agent", sess)
	}
	if got := g.requests()[0]["model"]; got != "gemini-default" || g.keys[0] != "key-0" {
		t.Errorf("Gemini model = %v with key %q, want the default agent's", got, g.keys[0])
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
	// The client chooses the session ID; the first input creates the session.
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	first := send("I am Jaana.")
	first.SessionId = sessionID
	first.PermissionMode = v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS
	sess := sendToEnd(t, s, first)
	if sess.GetId() != sessionID {
		t.Fatalf("session ID = %q, want %s", sess.GetId(), sessionID)
	}

	ctx := context.Background()
	for name, req := range map[string]*v1alpha1.SendRequest{
		"another agent":           {Agent: &v1alpha1.AgentRef{Name: "other"}, SessionId: sessionID, Input: &v1alpha1.InputEvent{Text: "Hi."}},
		"another permission mode": {SessionId: sessionID, Input: &v1alpha1.InputEvent{Text: "Hi."}, PermissionMode: v1alpha1.PermissionMode_PERMISSION_MODE_BYPASS},
	} {
		if _, err := s.Send(ctx, req); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: error = %v, want FailedPrecondition", name, err)
		}
	}

	// A later input needs neither the agent nor the permission mode.
	sess = sendToEnd(t, s, &v1alpha1.SendRequest{SessionId: sessionID, Input: &v1alpha1.InputEvent{Text: "Who am I?"}})
	if res := sess.GetLastResult(); res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED || res.GetOutput() != "Jaana." || sess.GetPermissionMode() != v1alpha1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS {
		t.Errorf("session = %v, want COMPLETED with output Jaana. in accept_edits mode", sess)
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
		"1 status:RUNNING", "2 input:I am Jaana.", "3 output:Hi, Jaana.", "4 status:COMPLETED", "5 status:IDLE",
		"6 status:RUNNING", "7 input:Who am I?", "8 output:Jaana.", "9 status:COMPLETED", "10 status:IDLE")
}

func TestSend_Busy(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	sess, err := s.Send(context.Background(), send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), &v1alpha1.SendRequest{SessionId: sess.GetId(), Input: &v1alpha1.InputEvent{Text: "And?"}}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "busy") {
		t.Errorf("input to a running session: error = %v, want FailedPrecondition, busy", err)
	}
	close(g.block)
}

func TestSend_Incomplete(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, `{"status": "incomplete", "steps": [
	  {"type": "model_output", "content": [{"type": "text", "text": "Once upon"}]}
	]}`))
	sess := sendToEnd(t, s, send("Hi."))
	if res := sess.GetLastResult(); sess.GetStatus() != v1alpha1.Status_STATUS_IDLE || res.GetStatus() != v1alpha1.Status_STATUS_FAILED || res.GetOutput() != "Once upon" || !strings.Contains(res.GetError(), "output token limit") {
		t.Errorf("session = %v, want IDLE with a FAILED result that keeps the output", sess)
	}
	assertEvents(t, getRecord(t, s, sess.GetId()).Events,
		"1 status:RUNNING", "2 input:Hi.", "3 output:Once upon", "4 status:FAILED:the model stopped at its output token limit", "5 status:IDLE")
}

func TestSend_GeminiErrors(t *testing.T) {
	tests := []struct {
		name      string
		code      int
		body      string
		wantError string
	}{
		{"quota", http.StatusTooManyRequests, `{"error": {"code": 429, "message": "Quota exceeded.", "status": "RESOURCE_EXHAUSTED"}}`, "ResourceExhausted: gemini: Quota exceeded."},
		{"bad key", http.StatusForbidden, `{"error": {"message": "API key not valid."}}`, "PermissionDenied: gemini: API key not valid."},
		{"server error after retries", http.StatusInternalServerError, `oops`, "Unavailable: gemini: oops"},
		{"failed status", http.StatusOK, `{"status": "failed"}`, `Internal: gemini interaction stopped with status "failed"`},
		{"requires action", http.StatusOK, `{"status": "requires_action"}`, `Internal: gemini interaction stopped with status "requires_action"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, g := newTestServer(t, reply(tt.code, tt.body))
			sess := sendToEnd(t, s, send("Hi."))
			if res := sess.GetLastResult(); sess.GetStatus() != v1alpha1.Status_STATUS_IDLE || res.GetStatus() != v1alpha1.Status_STATUS_FAILED || res.GetError() != tt.wantError || res.GetFinishTime() == nil {
				t.Errorf("session = %v, want IDLE with a FAILED result with error %q", sess, tt.wantError)
			}
			assertEvents(t, getRecord(t, s, sess.GetId()).Events,
				"1 status:RUNNING", "2 input:Hi.", "3 error:"+tt.wantError, "4 status:FAILED:"+tt.wantError, "5 status:IDLE")

			// The session goes on: the failed input is not part of the
			// conversation.
			g.mu.Lock()
			g.bodies = nil
			g.respond = reply(http.StatusOK, twoStepReply)
			g.mu.Unlock()
			sess = sendToEnd(t, s, &v1alpha1.SendRequest{SessionId: sess.GetId(), Input: &v1alpha1.InputEvent{Text: "Again."}})
			if res := sess.GetLastResult(); res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED || res.GetError() != "" {
				t.Errorf("result after a failed input = %v, want COMPLETED", res)
			}
			if got := g.requests()[0]["input"].([]any); len(got) != 1 {
				t.Errorf("Gemini input after a failed input = %v, want only the new input", got)
			}
		})
	}
}

func TestCancel(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	ctx := context.Background()
	sess, err := s.Send(ctx, send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cancel(ctx, &v1alpha1.CancelRequest{SessionId: sess.GetId()}); err != nil {
		t.Fatal(err)
	}
	// The canceled turn ends without overwriting the session.
	s.wg.Wait()
	rec := getRecord(t, s, sess.GetId())
	if res := rec.Session.GetLastResult(); rec.Session.GetStatus() != v1alpha1.Status_STATUS_IDLE || res.GetStatus() != v1alpha1.Status_STATUS_CANCELED || res.GetError() != "canceled" {
		t.Errorf("session = %v, want IDLE with a CANCELED result", rec.Session)
	}
	assertEvents(t, rec.Events, "1 status:RUNNING", "2 input:Hi.", "3 status:CANCELED:canceled", "4 status:IDLE")
	if _, err := s.Cancel(ctx, &v1alpha1.CancelRequest{SessionId: sess.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("second cancel: error = %v, want FailedPrecondition", err)
	}

	// The session takes a new input, without the canceled one.
	close(g.block)
	g.mu.Lock()
	g.bodies = nil
	g.mu.Unlock()
	if res := sendToEnd(t, s, &v1alpha1.SendRequest{SessionId: sess.GetId(), Input: &v1alpha1.InputEvent{Text: "Again."}}).GetLastResult(); res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED {
		t.Errorf("result after a canceled input = %v, want COMPLETED", res)
	}
	if got := g.requests()[0]["input"].([]any); len(got) != 1 {
		t.Errorf("Gemini input after a canceled input = %v, want only the new input", got)
	}
}

func TestSend_RetriesUnavailable(t *testing.T) {
	var calls int
	s, g := newTestServer(t, func(map[string]any) (int, string) {
		calls++
		if calls < 3 {
			return http.StatusServiceUnavailable, `{"error": {"message": "High demand."}}`
		}
		return http.StatusOK, `{"status": "completed", "steps": []}`
	})
	sess := sendToEnd(t, s, send("Hi."))
	if sess.GetLastResult().GetStatus() != v1alpha1.Status_STATUS_COMPLETED || len(g.requests()) != 3 {
		t.Errorf("session = %v after %d calls, want COMPLETED after 3", sess, len(g.requests()))
	}
	// Errors other than Unavailable are not retried.
	s, g = newTestServer(t, reply(http.StatusTooManyRequests, `{"error": {"message": "Quota exceeded."}}`))
	sendToEnd(t, s, send("Hi."))
	if len(g.requests()) != 1 {
		t.Errorf("ResourceExhausted was called %d times, want 1", len(g.requests()))
	}
}

func TestSend_TurnTimeout(t *testing.T) {
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, `{"status": "completed"}`), block: make(chan struct{})}
	agents := staticResolver{"default/bot": {Model: "gemini-test", APIKey: "key-1"}}
	s := NewServer(agents, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}), WithTurnTimeout(10*time.Millisecond))
	sess := sendToEnd(t, s, send("Hi."))
	if res := sess.GetLastResult(); res.GetStatus() != v1alpha1.Status_STATUS_FAILED || !strings.HasPrefix(res.GetError(), "DeadlineExceeded") {
		t.Errorf("session = %v, want a FAILED result with DeadlineExceeded", sess)
	}
}

func TestResume(t *testing.T) {
	s, g, st := newTestServerWithStore(t, reply(http.StatusOK, `{"status": "completed", "steps": [
	  {"type": "model_output", "content": [{"type": "text", "text": "Back."}]}
	]}`))
	ctx := context.Background()
	history, err := structpb.NewList([]any{userInput("Earlier."), map[string]any{"type": "model_output"}})
	if err != nil {
		t.Fatal(err)
	}
	// A session that a stopped server left RUNNING, and an idle one.
	for id, st2 := range map[string]v1alpha1.Status{"left": v1alpha1.Status_STATUS_RUNNING, "done": v1alpha1.Status_STATUS_IDLE} {
		if err := st.CreateSession(ctx, &store.SessionRecord{
			Session: &v1alpha1.Session{
				Id:         id,
				Agent:      &v1alpha1.AgentRef{Name: "bot", Atespace: "default"},
				Status:     st2,
				LastResult: &v1alpha1.Result{Status: st2, Input: "Hi."},
			},
			History: history,
			Events:  []*v1alpha1.Event{{Seq: 7, Type: &v1alpha1.Event_Status{Status: &v1alpha1.StatusEvent{Status: v1alpha1.Status_STATUS_RUNNING}}}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	rec := getRecord(t, s, "left")
	if res := rec.Session.GetLastResult(); rec.Session.GetStatus() != v1alpha1.Status_STATUS_IDLE || res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED || res.GetOutput() != "Back." {
		t.Errorf("resumed session = %v, want IDLE with a COMPLETED result", rec.Session)
	}
	assertEvents(t, rec.Events, "7 status:RUNNING", "8 output:Back.", "9 status:COMPLETED", "10 status:IDLE")
	if got := g.requests(); len(got) != 1 || len(got[0]["input"].([]any)) != 3 {
		t.Errorf("Gemini requests = %v, want one with the history and the input", got)
	}
	if rec := getRecord(t, s, "done"); len(rec.Events) != 1 {
		t.Errorf("idle session = %v, want it untouched", rec)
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
		{"no input", sendErr(&v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}}), codes.InvalidArgument, "input"},
		{"empty input", sendErr(send("")), codes.InvalidArgument, "blank"},
		{"blank input", sendErr(send(" \n")), codes.InvalidArgument, "blank"},
		{"NUL in input", sendErr(send("a\x00b")), codes.InvalidArgument, "NUL"},
		{"input too large", sendErr(send(strings.Repeat("a", maxInputBytes+1))), codes.InvalidArgument, "at most"},
		{"bad session id", sendErr(&v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, SessionId: "not-a-uuid", Input: &v1alpha1.InputEvent{Text: "Hi."}}), codes.InvalidArgument, "UUID"},
		{"unknown permission mode", sendErr(&v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Input: &v1alpha1.InputEvent{Text: "Hi."}, PermissionMode: 9}), codes.InvalidArgument, "permission_mode"},
		{"unknown agent", sendErr(&v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "nobody"}, Input: &v1alpha1.InputEvent{Text: "Hi."}}), codes.NotFound, "nobody"},
		{"other atespace", sendErr(&v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: "other"}, Input: &v1alpha1.InputEvent{Text: "Hi."}}), codes.NotFound, "bot"},
		{"get unknown", func(s *Server) error {
			_, err := s.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: "nope"})
			return err
		}, codes.NotFound, "nope"},
		{"get without id", func(s *Server) error {
			_, err := s.GetSession(ctx, &v1alpha1.GetSessionRequest{})
			return err
		}, codes.InvalidArgument, "session_id"},
		{"cancel unknown", func(s *Server) error {
			_, err := s.Cancel(ctx, &v1alpha1.CancelRequest{SessionId: "nope"})
			return err
		}, codes.NotFound, "nope"},
		{"answer permission of an unknown session", func(s *Server) error {
			_, err := s.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: "nope", Id: "p1", Decision: v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW})
			return err
		}, codes.NotFound, "nope"},
		{"answer permission without a decision", func(s *Server) error {
			_, err := s.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: "nope", Id: "p1"})
			return err
		}, codes.InvalidArgument, "decision"},
		{"compact an unknown session", func(s *Server) error {
			_, err := s.CompactSession(ctx, &v1alpha1.CompactSessionRequest{SessionId: "nope"})
			return err
		}, codes.NotFound, "nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, g := newTestServer(t, reply(http.StatusOK, `{"status": "completed"}`))
			err := tt.call(s)
			if status.Code(err) != tt.wantCode || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want %v containing %q", err, tt.wantCode, tt.wantMsg)
			}
			s.wg.Wait()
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
	sess := sendToEnd(t, s, send("Hi."))
	if len(sess.GetPendingPermissions()) != 0 {
		t.Errorf("pending permissions = %v, want none", sess.GetPendingPermissions())
	}
	if _, err := s.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{SessionId: sess.GetId(), Id: "p1", Decision: v1alpha1.PermissionDecision_PERMISSION_DECISION_DENY}); status.Code(err) != codes.NotFound {
		t.Errorf("AnswerPermission: error = %v, want NotFound", err)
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
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	sess, err := s.Send(context.Background(), send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	stream, _ := streamInBackground(t, s, sess.GetId(), 0)
	assertEvents(t, waitEvents(t, stream, 2), "1 status:RUNNING", "2 input:Hi.")
	close(g.block)
	assertEvents(t, waitEvents(t, stream, 5), "1 status:RUNNING", "2 input:Hi.", "3 output:Hello.", "4 status:COMPLETED", "5 status:IDLE")

	// The stream stays open while the session is idle, and follows the next
	// input.
	s.wg.Wait()
	if _, err := s.Send(context.Background(), &v1alpha1.SendRequest{SessionId: sess.GetId(), Input: &v1alpha1.InputEvent{Text: "Again."}}); err != nil {
		t.Fatal(err)
	}
	if got := waitEvents(t, stream, 10); got[9].GetSeq() != 10 || got[9].GetStatus().GetStatus() != v1alpha1.Status_STATUS_IDLE {
		t.Errorf("events = %q, want 10 ending with IDLE", describe(got))
	}
}

func TestStreamEvents_SinceSeq(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	sess := sendToEnd(t, s, send("Hi."))
	stream, _ := streamInBackground(t, s, sess.GetId(), 3)
	assertEvents(t, waitEvents(t, stream, 2), "4 status:COMPLETED", "5 status:IDLE")
}

func TestStreamEvents_Canceled(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	sess, err := s.Send(context.Background(), send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	stream, _ := streamInBackground(t, s, sess.GetId(), 0)
	waitEvents(t, stream, 2)
	if _, err := s.Cancel(context.Background(), &v1alpha1.CancelRequest{SessionId: sess.GetId()}); err != nil {
		t.Fatal(err)
	}
	assertEvents(t, waitEvents(t, stream, 4), "1 status:RUNNING", "2 input:Hi.", "3 status:CANCELED:canceled", "4 status:IDLE")
}

func TestStreamEvents_OtherReplica(t *testing.T) {
	// Replica a processes the input; replica b, sharing the store, streams
	// the session and learns of the change by polling.
	a, g, st := newTestServerWithStore(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	b := NewServer(staticResolver{}, st)
	b.pollInterval = 10 * time.Millisecond
	sess, err := a.Send(context.Background(), send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	stream, _ := streamInBackground(t, b, sess.GetId(), 0)
	waitEvents(t, stream, 2)
	close(g.block)
	assertEvents(t, waitEvents(t, stream, 5), "1 status:RUNNING", "2 input:Hi.", "3 output:Hello.", "4 status:COMPLETED", "5 status:IDLE")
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

func TestRetainedEvents(t *testing.T) {
	rec := &store.SessionRecord{Session: &v1alpha1.Session{}}
	for range maxEvents + 5 {
		publish(rec, nil, &v1alpha1.Event{Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{}}})
	}
	if n, first, last := len(rec.Events), rec.Events[0].GetSeq(), rec.Events[len(rec.Events)-1].GetSeq(); n != maxEvents || first != 6 || last != maxEvents+5 {
		t.Errorf("retained %d events with seq %d to %d, want %d with seq 6 to %d", n, first, last, maxEvents, maxEvents+5)
	}
}

func TestDeleteSession(t *testing.T) {
	ctx := context.Background()
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))

	// An idle session.
	done := sendToEnd(t, s, send("Hi."))
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: done.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sessions.GetSession(ctx, "default", done.GetId()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted session: error = %v, want ErrNotFound", err)
	}
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: done.GetId()}); status.Code(err) != codes.NotFound {
		t.Errorf("second delete: error = %v, want NotFound", err)
	}

	// A running session, followed by a stream: its turn stops, and the
	// stream ends after a CLOSED event.
	g.block = make(chan struct{})
	running, err := s.Send(ctx, send("Hi."))
	if err != nil {
		t.Fatal(err)
	}
	stream, streamDone := streamInBackground(t, s, running.GetId(), 0)
	waitEvents(t, stream, 2)
	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{SessionId: running.GetId()}); err != nil {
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
	assertEvents(t, stream.received(), "1 status:RUNNING", "2 input:Hi.", "3 status:CLOSED")
	s.wg.Wait() // the canceled turn ends
	if _, err := s.sessions.GetSession(ctx, "default", running.GetId()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the canceled turn recreated the session: error = %v", err)
	}

	if _, err := s.DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("delete without id: error = %v, want InvalidArgument", err)
	}
}
