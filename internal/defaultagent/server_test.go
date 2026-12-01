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
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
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

func userText(s string) *v1alpha1.Step {
	return &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: s}}},
	}}}
}

func mustJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// runToEnd creates a run for req, waits for its turn to end, and returns it.
func runToEnd(t *testing.T, s *Server, req *v1alpha1.CreateRunRequest) (*v1alpha1.Run, error) {
	t.Helper()
	run, err := s.CreateRun(context.Background(), req)
	if err != nil {
		return nil, err
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_RUNNING || run.GetId() == "" || run.GetStepCount() != 0 {
		t.Errorf("created run = %v, want RUNNING with an ID and no steps", run)
	}
	s.wg.Wait()
	return getRun(t, s, run.GetId(), 0), nil
}

func getRun(t *testing.T, s *Server, id string, offset int32) *v1alpha1.Run {
	t.Helper()
	run, err := s.GetRun(context.Background(), &v1alpha1.GetRunRequest{Id: id, StepOffset: offset})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func assertSteps(t *testing.T, got, want []*v1alpha1.Step) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d steps %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range got {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("step %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestRun_Completed(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, `{
	  "id": "upstream-1",
	  "status": "completed",
	  "steps": [
	    {"type": "thought", "signature": "sig", "summary": [{"type": "text", "text": "Thinking."}]},
	    {"type": "google_search_call", "id": "gs1", "arguments": {"queries": ["x"]}},
	    {"type": "model_output", "content": [
	      {"type": "image", "data": "cG5n", "mime_type": "image/png"},
	      {"type": "text", "text": "Hello.", "annotations": [{"type": "url_citation", "url": "https://example.com"}]}
	    ]}
	  ]
	}`))
	params, err := structpb.NewStruct(map[string]any{"type": "object"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{
		Agent: "bot",
		Steps: []*v1alpha1.Step{userText("Hi.")},
		Functions: []*v1alpha1.FunctionDeclaration{
			{Name: "lookup", Description: "Looks up.", Parameters: params},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	wantBody := mustJSON(t, `{
	  "model": "gemini-test",
	  "store": false,
	  "system_instruction": "Review code.",
	  "input": [{"type": "user_input", "content": [{"type": "text", "text": "Hi."}]}],
	  "tools": [{"type": "function", "name": "lookup", "description": "Looks up.", "parameters": {"type": "object"}}],
	  "generation_config": {"max_output_tokens": 100}
	}`)
	if got := g.requests(); len(got) != 1 || !reflect.DeepEqual(got[0], wantBody) {
		t.Errorf("Gemini request = %v, want %v", got, wantBody)
	}
	if g.keys[0] != "key-1" {
		t.Errorf("x-goog-api-key = %q, want key-1", g.keys[0])
	}

	if run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || run.GetAtespace() != "default" || run.GetAgent() != "bot" || run.GetStepCount() != 2 {
		t.Errorf("run = %v, want COMPLETED with 2 steps", run)
	}
	// Unknown step and content types and annotations are dropped.
	output := &v1alpha1.Step{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Hello."}}},
	}}}
	assertSteps(t, run.GetSteps(), []*v1alpha1.Step{
		{Type: &v1alpha1.Step_Thought{Thought: &v1alpha1.ThoughtStep{
			Signature: "sig",
			Summary:   []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Thinking."}}},
		}}},
		output,
	})

	// Polling from an offset returns only the later steps.
	page := getRun(t, s, run.GetId(), 1)
	assertSteps(t, page.GetSteps(), []*v1alpha1.Step{output})
	if page.GetStepCount() != 2 {
		t.Errorf("step_count = %d, want 2", page.GetStepCount())
	}
	if got := getRun(t, s, run.GetId(), 5).GetSteps(); len(got) != 0 {
		t.Errorf("steps past the end = %v, want none", got)
	}
}

func resultStep(r *v1alpha1.FunctionResultStep) *v1alpha1.Step {
	return &v1alpha1.Step{Type: &v1alpha1.Step_FunctionResult{FunctionResult: r}}
}

func TestRun_DefaultAgent(t *testing.T) {
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, `{"status": "completed", "steps": []}`)}
	agents := staticResolver{"default/": {Model: "gemini-default", APIKey: "key-0"}}
	s := NewServer(agents, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}))
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || run.GetAgent() != "" {
		t.Errorf("run = %v, want COMPLETED for the default agent", run)
	}
	if got := g.requests()[0]["model"]; got != "gemini-default" || g.keys[0] != "key-0" {
		t.Errorf("Gemini model = %v with key %q, want the default agent's", got, g.keys[0])
	}
}

func TestRun_FunctionCallAndResults(t *testing.T) {
	s, g := newTestServer(t, func(body map[string]any) (int, string) {
		if len(body["input"].([]any)) == 1 {
			return http.StatusOK, `{"status": "requires_action", "steps": [
			  {"type": "function_call", "id": "c1", "name": "lookup", "arguments": {"q": "x"}}
			]}`
		}
		return http.StatusOK, `{"status": "completed", "steps": [
		  {"type": "model_output", "content": [{"type": "text", "text": "x is 1."}]}
		]}`
	})
	ctx := context.Background()
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Look up x.")}})
	if err != nil {
		t.Fatal(err)
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_REQUIRES_ACTION {
		t.Fatalf("state = %v, want REQUIRES_ACTION", run.GetState())
	}
	call := run.GetSteps()[0].GetFunctionCall()
	if call.GetId() != "c1" || call.GetName() != "lookup" || call.GetArguments().GetFields()["q"].GetStringValue() != "x" {
		t.Errorf("function call = %v", call)
	}

	for name, steps := range map[string][]*v1alpha1.Step{
		"result for an unknown call":    {resultStep(&v1alpha1.FunctionResultStep{CallId: "c9"})},
		"user input without the result": {userText("Never mind.")},
		"an agent step":                 {{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{}}}},
	} {
		if _, err := s.SubmitInputSteps(ctx, &v1alpha1.SubmitInputStepsRequest{Id: run.GetId(), Steps: steps}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: error = %v, want InvalidArgument", name, err)
		}
	}
	result := resultStep(&v1alpha1.FunctionResultStep{CallId: "c1", Name: "lookup", Result: structpb.NewNumberValue(1)})
	got, err := s.SubmitInputSteps(ctx, &v1alpha1.SubmitInputStepsRequest{Id: run.GetId(), Steps: []*v1alpha1.Step{result}})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1alpha1.RunState_RUN_STATE_RUNNING || got.GetStepCount() != 2 {
		t.Errorf("run after results = %v, want RUNNING with 2 steps", got)
	}
	s.wg.Wait()
	run = getRun(t, s, run.GetId(), 0)
	if run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || run.GetStepCount() != 3 {
		t.Errorf("run = %v, want COMPLETED with 3 steps", run)
	}
	want := []any{
		map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "Look up x."}}},
		map[string]any{"type": "function_call", "id": "c1", "name": "lookup", "arguments": map[string]any{"q": "x"}},
		map[string]any{"type": "function_result", "call_id": "c1", "name": "lookup", "result": 1.0},
	}
	if got := g.requests()[1]["input"]; !reflect.DeepEqual(got, want) {
		t.Errorf("second Gemini input = %v, want %v", got, want)
	}
}

func TestRun_ContinueWithUserInput(t *testing.T) {
	s, g := newTestServer(t, func(body map[string]any) (int, string) {
		if len(body["input"].([]any)) == 1 {
			return http.StatusOK, `{"status": "completed", "steps": [{"type": "model_output", "content": [{"type": "text", "text": "Hi, Jaana."}]}]}`
		}
		return http.StatusOK, `{"status": "completed", "steps": [{"type": "model_output", "content": [{"type": "text", "text": "Jaana."}]}]}`
	})
	ctx := context.Background()
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("I am Jaana.")}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SubmitInputSteps(ctx, &v1alpha1.SubmitInputStepsRequest{Id: run.GetId(), Steps: []*v1alpha1.Step{userText("Who am I?")}})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1alpha1.RunState_RUN_STATE_RUNNING || got.GetStepCount() != 2 {
		t.Errorf("run after the input = %v, want RUNNING with 2 steps", got)
	}
	s.wg.Wait()
	run = getRun(t, s, run.GetId(), 2)
	if run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || run.GetStepCount() != 3 {
		t.Errorf("run = %v, want COMPLETED with 3 steps", run)
	}
	if text := run.GetSteps()[0].GetModelOutput().GetContent()[0].GetText(); text != "Jaana." {
		t.Errorf("answer = %q, want Jaana.", text)
	}
	if got := g.requests()[1]["input"].([]any); len(got) != 3 {
		t.Errorf("second Gemini input has %d steps, want the whole conversation of 3: %v", len(got), got)
	}
}

func TestRun_Incomplete(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, `{"status": "incomplete", "steps": []}`))
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_INCOMPLETE {
		t.Errorf("state = %v, want INCOMPLETE", run.GetState())
	}
}

func TestRun_GeminiErrors(t *testing.T) {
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, reply(tt.code, tt.body))
			run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}})
			if err != nil {
				t.Fatal(err)
			}
			if run.GetState() != v1alpha1.RunState_RUN_STATE_FAILED || run.GetError() != tt.wantError {
				t.Errorf("run = %v, want FAILED with error %q", run, tt.wantError)
			}
		})
	}
}

func TestCancelRun(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, `{"status": "completed", "steps": []}`))
	g.block = make(chan struct{})
	ctx := context.Background()
	run, err := s.CreateRun(ctx, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.CancelRun(ctx, &v1alpha1.CancelRunRequest{Id: run.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1alpha1.RunState_RUN_STATE_CANCELLED {
		t.Errorf("state = %v, want CANCELLED", got.GetState())
	}
	// The cancelled turn ends without overwriting the state.
	s.wg.Wait()
	if st := getRun(t, s, run.GetId(), 0).GetState(); st != v1alpha1.RunState_RUN_STATE_CANCELLED {
		t.Errorf("state after the turn = %v, want CANCELLED", st)
	}
	if _, err := s.CancelRun(ctx, &v1alpha1.CancelRunRequest{Id: run.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("second cancel: error = %v, want FailedPrecondition", err)
	}
	if _, err := s.SubmitInputSteps(ctx, &v1alpha1.SubmitInputStepsRequest{Id: run.GetId(), Steps: []*v1alpha1.Step{userText("Again.")}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("input to a cancelled run: error = %v, want FailedPrecondition", err)
	}
}

func TestRun_RetriesUnavailable(t *testing.T) {
	var calls int
	s, g := newTestServer(t, func(map[string]any) (int, string) {
		calls++
		if calls < 3 {
			return http.StatusServiceUnavailable, `{"error": {"message": "High demand."}}`
		}
		return http.StatusOK, `{"status": "completed", "steps": []}`
	})
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || len(g.requests()) != 3 {
		t.Errorf("run = %v after %d calls, want COMPLETED after 3", run, len(g.requests()))
	}
	// Errors other than Unavailable are not retried.
	s, g = newTestServer(t, reply(http.StatusTooManyRequests, `{"error": {"message": "Quota exceeded."}}`))
	if _, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}}); err != nil {
		t.Fatal(err)
	}
	if len(g.requests()) != 1 {
		t.Errorf("ResourceExhausted was called %d times, want 1", len(g.requests()))
	}
}

func TestRun_TurnTimeout(t *testing.T) {
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, `{"status": "completed"}`), block: make(chan struct{})}
	agents := staticResolver{"default/bot": {Model: "gemini-test", APIKey: "key-1"}}
	s := NewServer(agents, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}), WithTurnTimeout(10*time.Millisecond))
	run, err := runToEnd(t, s, &v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if run.GetState() != v1alpha1.RunState_RUN_STATE_FAILED || !strings.HasPrefix(run.GetError(), "DeadlineExceeded") {
		t.Errorf("run = %v, want FAILED with DeadlineExceeded", run)
	}
}

func TestResume(t *testing.T) {
	s, _, st := newTestServerWithStore(t, reply(http.StatusOK, `{"status": "completed", "steps": [
	  {"type": "model_output", "content": [{"type": "text", "text": "Back."}]}
	]}`))
	ctx := context.Background()
	// A run that a stopped server left RUNNING, and one that had finished.
	for id, state := range map[string]v1alpha1.RunState{"left": v1alpha1.RunState_RUN_STATE_RUNNING, "done": v1alpha1.RunState_RUN_STATE_COMPLETED} {
		if err := st.CreateRun(ctx, &store.RunRecord{
			Request: &v1alpha1.CreateRunRequest{Atespace: "default", Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi.")}},
			Run:     &v1alpha1.Run{Id: id, Atespace: "default", Agent: "bot", State: state},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if run := getRun(t, s, "left", 0); run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || run.GetStepCount() != 1 {
		t.Errorf("resumed run = %v, want COMPLETED with 1 step", run)
	}
	if run := getRun(t, s, "done", 0); run.GetStepCount() != 0 {
		t.Errorf("finished run = %v, want it untouched", run)
	}
}

func TestRequestErrors(t *testing.T) {
	call := &v1alpha1.Step{Type: &v1alpha1.Step_FunctionCall{FunctionCall: &v1alpha1.FunctionCallStep{Id: "c1", Name: "f"}}}
	result := func(id string) *v1alpha1.Step {
		return &v1alpha1.Step{Type: &v1alpha1.Step_FunctionResult{FunctionResult: &v1alpha1.FunctionResultStep{CallId: id, Name: "f"}}}
	}
	output := &v1alpha1.Step{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{}}}
	hi := []*v1alpha1.Step{userText("Hi.")}
	tests := []struct {
		name     string
		call     func(*Server) error
		wantCode codes.Code
		wantMsg  string
	}{
		{"no steps", create(&v1alpha1.CreateRunRequest{Agent: "bot"}), codes.InvalidArgument, "steps"},
		{"untyped step", create(&v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{{}}}), codes.InvalidArgument, "no type"},
		{"ends with model output", create(&v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi."), output}}), codes.InvalidArgument, "the last step is model_output"},
		{"unanswered call", create(&v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi."), call, userText("And?")}}), codes.InvalidArgument, `function_call "c1" has no function_result`},
		{"result without call", create(&v1alpha1.CreateRunRequest{Agent: "bot", Steps: []*v1alpha1.Step{userText("Hi."), result("c9")}}), codes.InvalidArgument, `function_result "c9" answers no function_call`},
		{"unknown agent", create(&v1alpha1.CreateRunRequest{Agent: "nobody", Steps: hi}), codes.NotFound, "nobody"},
		{"other atespace", create(&v1alpha1.CreateRunRequest{Atespace: "other", Agent: "bot", Steps: hi}), codes.NotFound, "bot"},
		{"get without id", func(s *Server) error {
			_, err := s.GetRun(context.Background(), &v1alpha1.GetRunRequest{})
			return err
		}, codes.InvalidArgument, "id"},
		{"get with negative offset", func(s *Server) error {
			_, err := s.GetRun(context.Background(), &v1alpha1.GetRunRequest{Id: "r", StepOffset: -1})
			return err
		}, codes.InvalidArgument, "step_offset"},
		{"get unknown", func(s *Server) error {
			_, err := s.GetRun(context.Background(), &v1alpha1.GetRunRequest{Id: "nope"})
			return err
		}, codes.NotFound, "nope"},
		{"submit without steps", func(s *Server) error {
			_, err := s.SubmitInputSteps(context.Background(), &v1alpha1.SubmitInputStepsRequest{Id: "r"})
			return err
		}, codes.InvalidArgument, "steps"},
		{"cancel unknown", func(s *Server) error {
			_, err := s.CancelRun(context.Background(), &v1alpha1.CancelRunRequest{Id: "nope"})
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

func create(req *v1alpha1.CreateRunRequest) func(*Server) error {
	return func(s *Server) error {
		_, err := s.CreateRun(context.Background(), req)
		return err
	}
}
