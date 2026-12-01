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

// executeToEnd creates an execution for req, waits for its turn to end, and
// returns it.
func executeToEnd(t *testing.T, s *Server, req *v1alpha1.CreateExecutionRequest) (*v1alpha1.Execution, error) {
	t.Helper()
	execution, err := s.CreateExecution(context.Background(), req)
	if err != nil {
		return nil, err
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING || execution.GetId() == "" || execution.GetLastStepIndex() != -1 {
		t.Errorf("created execution = %v, want RUNNING with an ID and no steps", execution)
	}
	s.wg.Wait()
	return getExecution(t, s, execution.GetId(), 0), nil
}

func getExecution(t *testing.T, s *Server, id string, offset int32) *v1alpha1.Execution {
	t.Helper()
	rec, err := s.executions.GetExecution(context.Background(), "default", id)
	if err != nil {
		t.Fatal(err)
	}
	return view(rec.Execution, int(offset))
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
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{
		Agent: &v1alpha1.AgentRef{Name: "bot"},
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

	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || execution.GetAgent().GetAtespace() != "default" || execution.GetAgent().GetName() != "bot" || execution.GetLastStepIndex() != 1 {
		t.Errorf("execution = %v, want COMPLETED with 2 steps", execution)
	}
	// Unknown step and content types and annotations are dropped.
	output := &v1alpha1.Step{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Hello."}}},
	}}}
	assertSteps(t, execution.GetSteps(), []*v1alpha1.Step{
		{Type: &v1alpha1.Step_Thought{Thought: &v1alpha1.ThoughtStep{
			Signature: "sig",
			Summary:   []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Thinking."}}},
		}}},
		output,
	})

	// Streaming from an offset returns only the later steps; past the end,
	// none.
	for offset, want := range map[int32][]*v1alpha1.Step{1: {output}, 5: nil} {
		stream, done := streamInBackground(s, execution.GetId(), offset)
		waitDone(t, done)
		got := stream.received()
		if len(got) != 1 || got[0].GetLastStepIndex() != 1 {
			t.Fatalf("StreamExecution from %d = %v, want one execution with last_step_index 1", offset, got)
		}
		assertSteps(t, got[0].GetSteps(), want)
	}
}

func resultStep(r *v1alpha1.FunctionResultStep) *v1alpha1.Step {
	return &v1alpha1.Step{Type: &v1alpha1.Step_FunctionResult{FunctionResult: r}}
}

func TestRun_DefaultAgent(t *testing.T) {
	g := &fakeGemini{t: t, respond: reply(http.StatusOK, `{"status": "completed", "steps": []}`)}
	agents := staticResolver{"default/": {Model: "gemini-default", APIKey: "key-0"}}
	s := NewServer(agents, memory.NewStore(), WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g}))
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || execution.GetAgent().GetName() != "" || execution.GetAgent().GetAtespace() != "default" {
		t.Errorf("execution = %v, want COMPLETED for the default agent", execution)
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
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Look up x.")}})
	if err != nil {
		t.Fatal(err)
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_REQUIRES_ACTION {
		t.Fatalf("state = %v, want REQUIRES_ACTION", execution.GetState())
	}
	call := execution.GetSteps()[0].GetFunctionCall()
	if call.GetId() != "c1" || call.GetName() != "lookup" || call.GetArguments().GetFields()["q"].GetStringValue() != "x" {
		t.Errorf("function call = %v", call)
	}

	for name, steps := range map[string][]*v1alpha1.Step{
		"result for an unknown call":    {resultStep(&v1alpha1.FunctionResultStep{CallId: "c9"})},
		"user input without the result": {userText("Never mind.")},
		"an agent step":                 {{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{}}}},
	} {
		if _, err := s.SubmitInputs(ctx, &v1alpha1.SubmitInputsRequest{Id: execution.GetId(), Steps: steps}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: error = %v, want InvalidArgument", name, err)
		}
	}
	result := resultStep(&v1alpha1.FunctionResultStep{CallId: "c1", Name: "lookup", Result: structpb.NewNumberValue(1)})
	if _, err := s.SubmitInputs(ctx, &v1alpha1.SubmitInputsRequest{Id: execution.GetId(), Steps: []*v1alpha1.Step{result}}); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	execution = getExecution(t, s, execution.GetId(), 0)
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || execution.GetLastStepIndex() != 2 {
		t.Errorf("execution = %v, want COMPLETED with 3 steps", execution)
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
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("I am Jaana.")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitInputs(ctx, &v1alpha1.SubmitInputsRequest{Id: execution.GetId(), Steps: []*v1alpha1.Step{userText("Who am I?")}}); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	execution = getExecution(t, s, execution.GetId(), 2)
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || execution.GetLastStepIndex() != 2 {
		t.Errorf("execution = %v, want COMPLETED with 3 steps", execution)
	}
	if text := execution.GetSteps()[0].GetModelOutput().GetContent()[0].GetText(); text != "Jaana." {
		t.Errorf("answer = %q, want Jaana.", text)
	}
	if got := g.requests()[1]["input"].([]any); len(got) != 3 {
		t.Errorf("second Gemini input has %d steps, want the whole conversation of 3: %v", len(got), got)
	}
}

func TestRun_Incomplete(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, `{"status": "incomplete", "steps": []}`))
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_INCOMPLETE {
		t.Errorf("state = %v, want INCOMPLETE", execution.GetState())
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
			execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
			if err != nil {
				t.Fatal(err)
			}
			if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_FAILED || execution.GetError() != tt.wantError {
				t.Errorf("execution = %v, want FAILED with error %q", execution, tt.wantError)
			}
		})
	}
}

func TestCancelExecution(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, `{"status": "completed", "steps": []}`))
	g.block = make(chan struct{})
	ctx := context.Background()
	execution, err := s.CreateExecution(ctx, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CancelExecution(ctx, &v1alpha1.CancelExecutionRequest{Id: execution.GetId()}); err != nil {
		t.Fatal(err)
	}
	if st := getExecution(t, s, execution.GetId(), 0).GetState(); st != v1alpha1.ExecutionState_EXECUTION_STATE_CANCELLED {
		t.Errorf("state = %v, want CANCELLED", st)
	}
	// The cancelled turn ends without overwriting the state.
	s.wg.Wait()
	if st := getExecution(t, s, execution.GetId(), 0).GetState(); st != v1alpha1.ExecutionState_EXECUTION_STATE_CANCELLED {
		t.Errorf("state after the turn = %v, want CANCELLED", st)
	}
	if _, err := s.CancelExecution(ctx, &v1alpha1.CancelExecutionRequest{Id: execution.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("second cancel: error = %v, want FailedPrecondition", err)
	}
	if _, err := s.SubmitInputs(ctx, &v1alpha1.SubmitInputsRequest{Id: execution.GetId(), Steps: []*v1alpha1.Step{userText("Again.")}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("input to a cancelled execution: error = %v, want FailedPrecondition", err)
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
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || len(g.requests()) != 3 {
		t.Errorf("execution = %v after %d calls, want COMPLETED after 3", execution, len(g.requests()))
	}
	// Errors other than Unavailable are not retried.
	s, g = newTestServer(t, reply(http.StatusTooManyRequests, `{"error": {"message": "Quota exceeded."}}`))
	if _, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}}); err != nil {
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
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_FAILED || !strings.HasPrefix(execution.GetError(), "DeadlineExceeded") {
		t.Errorf("execution = %v, want FAILED with DeadlineExceeded", execution)
	}
}

func TestResume(t *testing.T) {
	s, _, st := newTestServerWithStore(t, reply(http.StatusOK, `{"status": "completed", "steps": [
	  {"type": "model_output", "content": [{"type": "text", "text": "Back."}]}
	]}`))
	ctx := context.Background()
	// An execution that a stopped server left RUNNING, and one that had
	// finished.
	for id, state := range map[string]v1alpha1.ExecutionState{"left": v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING, "done": v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED} {
		if err := st.CreateExecution(ctx, &store.ExecutionRecord{
			Request:   &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: "default"}, Steps: []*v1alpha1.Step{userText("Hi.")}},
			Execution: &v1alpha1.Execution{Id: id, Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: "default"}, State: state},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if execution := getExecution(t, s, "left", 0); execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || execution.GetLastStepIndex() != 0 {
		t.Errorf("resumed execution = %v, want COMPLETED with 1 step", execution)
	}
	if execution := getExecution(t, s, "done", 0); execution.GetLastStepIndex() != -1 {
		t.Errorf("finished execution = %v, want it untouched", execution)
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
		{"no steps", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}}), codes.InvalidArgument, "steps"},
		{"untyped step", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{{}}}), codes.InvalidArgument, "no type"},
		{"ends with model output", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi."), output}}), codes.InvalidArgument, "the last step is model_output"},
		{"unanswered call", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi."), call, userText("And?")}}), codes.InvalidArgument, `function_call "c1" has no function_result`},
		{"result without call", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi."), result("c9")}}), codes.InvalidArgument, `function_result "c9" answers no function_call`},
		{"unknown agent", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "nobody"}, Steps: hi}), codes.NotFound, "nobody"},
		{"other atespace", create(&v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: "other"}, Steps: hi}), codes.NotFound, "bot"},
		{"submit without steps", func(s *Server) error {
			_, err := s.SubmitInputs(context.Background(), &v1alpha1.SubmitInputsRequest{Id: "r"})
			return err
		}, codes.InvalidArgument, "steps"},
		{"cancel unknown", func(s *Server) error {
			_, err := s.CancelExecution(context.Background(), &v1alpha1.CancelExecutionRequest{Id: "nope"})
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

func create(req *v1alpha1.CreateExecutionRequest) func(*Server) error {
	return func(s *Server) error {
		_, err := s.CreateExecution(context.Background(), req)
		return err
	}
}

// fakeExecutionStream records the executions StreamExecution sends.
type fakeExecutionStream struct {
	grpc.ServerStream
	ctx context.Context

	mu         sync.Mutex
	executions []*v1alpha1.Execution
	// sent receives after each Send.
	sent chan struct{}
}

func newFakeExecutionStream(ctx context.Context) *fakeExecutionStream {
	return &fakeExecutionStream{ctx: ctx, sent: make(chan struct{}, 100)}
}

func (f *fakeExecutionStream) Context() context.Context { return f.ctx }

func (f *fakeExecutionStream) Send(r *v1alpha1.Execution) error {
	f.mu.Lock()
	f.executions = append(f.executions, r)
	f.mu.Unlock()
	f.sent <- struct{}{}
	return nil
}

func (f *fakeExecutionStream) received() []*v1alpha1.Execution {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.executions)
}

// streamInBackground executions StreamExecution for id and returns its stream
// and a channel with its result.
func streamInBackground(s *Server, id string, offset int32) (*fakeExecutionStream, <-chan error) {
	stream := newFakeExecutionStream(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.StreamExecution(&v1alpha1.StreamExecutionRequest{Id: id, StepOffset: offset}, stream)
	}()
	return stream, done
}

func waitSent(t *testing.T, stream *fakeExecutionStream) {
	t.Helper()
	select {
	case <-stream.sent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StreamExecution to send")
	}
}

func waitDone(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StreamExecution to end")
	}
}

const twoStepReply = `{"status": "completed", "steps": [
  {"type": "thought", "signature": "sig"},
  {"type": "model_output", "content": [{"type": "text", "text": "Hello."}]}
]}`

func TestStreamExecution_FollowsRun(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	execution, err := s.CreateExecution(context.Background(), &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	stream, done := streamInBackground(s, execution.GetId(), 0)
	waitSent(t, stream) // the execution as it is: RUNNING, no steps
	close(g.block)
	waitDone(t, done)

	got := stream.received()
	if len(got) != 2 {
		t.Fatalf("got %d messages %v, want the running execution and the completed execution", len(got), got)
	}
	if got[0].GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING || len(got[0].GetSteps()) != 0 {
		t.Errorf("first message = %v, want RUNNING with no steps", got[0])
	}
	if got[1].GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || len(got[1].GetSteps()) != 2 || got[1].GetLastStepIndex() != 1 {
		t.Errorf("last message = %v, want COMPLETED with the 2 new steps", got[1])
	}
}

func TestStreamExecution_FinishedRun(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	execution, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	stream, done := streamInBackground(s, execution.GetId(), 1)
	waitDone(t, done)
	got := stream.received()
	if len(got) != 1 || got[0].GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || len(got[0].GetSteps()) != 1 || got[0].GetLastStepIndex() != 1 {
		t.Errorf("messages = %v, want one COMPLETED execution with the steps from offset 1", got)
	}
}

func TestStreamExecution_Cancelled(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	execution, err := s.CreateExecution(context.Background(), &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	stream, done := streamInBackground(s, execution.GetId(), 0)
	waitSent(t, stream)
	if _, err := s.CancelExecution(context.Background(), &v1alpha1.CancelExecutionRequest{Id: execution.GetId()}); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	got := stream.received()
	if last := got[len(got)-1]; last.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_CANCELLED {
		t.Errorf("last message = %v, want CANCELLED", last)
	}
}

func TestStreamExecution_OtherReplica(t *testing.T) {
	// Replica a executes the execution; replica b, sharing the store, streams
	// it and learns of the change by polling.
	a, g, st := newTestServerWithStore(t, reply(http.StatusOK, twoStepReply))
	g.block = make(chan struct{})
	b := NewServer(staticResolver{}, st)
	b.pollInterval = 10 * time.Millisecond
	execution, err := a.CreateExecution(context.Background(), &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	stream, done := streamInBackground(b, execution.GetId(), 0)
	waitSent(t, stream)
	close(g.block)
	waitDone(t, done)
	got := stream.received()
	if last := got[len(got)-1]; last.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || last.GetLastStepIndex() != 1 {
		t.Errorf("last message = %v, want COMPLETED with 2 steps", last)
	}
}

func TestStreamExecution_Errors(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, twoStepReply))
	for _, tt := range []struct {
		name string
		req  *v1alpha1.StreamExecutionRequest
		want codes.Code
	}{
		{"no id", &v1alpha1.StreamExecutionRequest{}, codes.InvalidArgument},
		{"negative offset", &v1alpha1.StreamExecutionRequest{Id: "r", StepOffset: -1}, codes.InvalidArgument},
		{"unknown", &v1alpha1.StreamExecutionRequest{Id: "nope"}, codes.NotFound},
	} {
		if err := s.StreamExecution(tt.req, newFakeExecutionStream(context.Background())); status.Code(err) != tt.want {
			t.Errorf("%s: error = %v, want %v", tt.name, err, tt.want)
		}
	}
}

func TestDeleteExecution(t *testing.T) {
	ctx := context.Background()
	s, g := newTestServer(t, reply(http.StatusOK, twoStepReply))

	// A finished execution.
	done, err := executeToEnd(t, s, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteExecution(ctx, &v1alpha1.DeleteExecutionRequest{Id: done.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.executions.GetExecution(ctx, "default", done.GetId()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted execution: error = %v, want ErrNotFound", err)
	}
	if _, err := s.DeleteExecution(ctx, &v1alpha1.DeleteExecutionRequest{Id: done.GetId()}); status.Code(err) != codes.NotFound {
		t.Errorf("second delete: error = %v, want NotFound", err)
	}

	// A running execution, followed by a stream: its turn stops, and the
	// stream ends with NotFound.
	g.block = make(chan struct{})
	running, err := s.CreateExecution(ctx, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot"}, Steps: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	stream, streamDone := streamInBackground(s, running.GetId(), 0)
	waitSent(t, stream)
	if _, err := s.DeleteExecution(ctx, &v1alpha1.DeleteExecutionRequest{Id: running.GetId()}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-streamDone:
		if status.Code(err) != codes.NotFound {
			t.Errorf("stream of a deleted execution: error = %v, want NotFound", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not end after the execution was deleted")
	}
	s.wg.Wait() // the cancelled turn ends
	if _, err := s.executions.GetExecution(ctx, "default", running.GetId()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the cancelled turn recreated the execution: error = %v", err)
	}

	if _, err := s.DeleteExecution(ctx, &v1alpha1.DeleteExecutionRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("delete without id: error = %v, want InvalidArgument", err)
	}
}
