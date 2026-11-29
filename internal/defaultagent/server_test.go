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
	"sync"
	"testing"
	"time"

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
	g := &fakeGemini{t: t, respond: respond}
	agents := staticResolver{"default/bot": {
		Model:             "gemini-test",
		APIKey:            "key-1",
		SystemInstruction: "Review code.",
		GenerationConfig:  map[string]any{"max_output_tokens": 100.0, "temperature": 0.2},
	}}
	return NewServer(agents, WithBaseURL("https://gemini.test"), WithHTTPClient(&http.Client{Transport: g})), g
}

func reply(code int, body string) func(map[string]any) (int, string) {
	return func(map[string]any) (int, string) { return code, body }
}

func userText(s string) *v1alpha1.Step {
	return &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: s}}}},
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

const completedReply = `{
  "id": "upstream-1",
  "status": "completed",
  "steps": [
    {"type": "thought", "signature": "sig", "summary": [{"type": "text", "text": "Thinking."}]},
    {"type": "google_search_call", "id": "gs1", "arguments": {"queries": ["x"]}},
    {"type": "model_output", "content": [{"type": "text", "text": "Hello.", "annotations": [
      {"type": "url_citation", "start_index": 0, "end_index": 6, "url": "https://example.com", "title": "Example"}
    ]}]}
  ]
}`

func TestCreateInteraction_Completed(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, completedReply))
	params, err := structpb.NewStruct(map[string]any{"type": "object"})
	if err != nil {
		t.Fatal(err)
	}
	req := &v1alpha1.CreateInteractionRequest{
		Agent:             "bot",
		Inputs:            []*v1alpha1.Step{userText("Hi.")},
		Model:             "gemini-other",
		SystemInstruction: "Be brief.",
		Tools: []*v1alpha1.Tool{{Type: &v1alpha1.Tool_Function{Function: &v1alpha1.FunctionDeclaration{
			Name: "lookup", Description: "Looks up.", Parameters: params,
		}}}},
		GenerationConfig: &v1alpha1.GenerationConfig{
			Temperature:   0.7,
			ThinkingLevel: v1alpha1.ThinkingLevel_THINKING_LEVEL_HIGH,
		},
	}
	ix, err := s.CreateInteraction(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	wantBody := mustJSON(t, `{
	  "model": "gemini-other",
	  "store": false,
	  "system_instruction": "Review code.\n\nBe brief.",
	  "input": [{"type": "user_input", "content": [{"type": "text", "text": "Hi."}]}],
	  "tools": [{"type": "function", "name": "lookup", "description": "Looks up.", "parameters": {"type": "object"}}],
	  "generation_config": {"max_output_tokens": 100, "temperature": 0.7, "thinking_level": "high"}
	}`)
	if got := g.requests(); len(got) != 1 || !reflect.DeepEqual(got[0], wantBody) {
		t.Errorf("Gemini request = %v, want %v", got, wantBody)
	}
	if g.keys[0] != "key-1" {
		t.Errorf("x-goog-api-key = %q, want key-1", g.keys[0])
	}

	if ix.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_COMPLETED || ix.GetModel() != "gemini-other" || ix.GetAtespace() != "default" || ix.GetId() == "" {
		t.Errorf("interaction = %v", ix)
	}
	wantSteps := []*v1alpha1.Step{
		{Type: &v1alpha1.Step_Thought{Thought: &v1alpha1.ThoughtStep{
			Signature: "sig",
			Summary:   []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: "Thinking."}}}},
		}}},
		{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{
			Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{
				Text: "Hello.",
				Annotations: []*v1alpha1.Annotation{{
					StartIndex: 0, EndIndex: 6,
					Type: &v1alpha1.Annotation_UrlCitation{UrlCitation: &v1alpha1.UrlCitation{Url: "https://example.com", Title: "Example"}},
				}},
			}}}},
		}}},
	}
	assertSteps(t, ix.GetSteps(), wantSteps)

	got, err := s.GetInteraction(context.Background(), &v1alpha1.GetInteractionRequest{Agent: "bot", Id: ix.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	assertSteps(t, got.GetSteps(), append([]*v1alpha1.Step{userText("Hi.")}, wantSteps...))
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

func TestCreateInteraction_RequiresActionThenCancel(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, `{"id": "u", "status": "requires_action", "steps": [
	  {"type": "function_call", "id": "c1", "name": "lookup", "arguments": {"q": "x"}}
	]}`))
	ix, err := s.CreateInteraction(context.Background(), &v1alpha1.CreateInteractionRequest{Agent: "bot", Inputs: []*v1alpha1.Step{userText("Look up x.")}})
	if err != nil {
		t.Fatal(err)
	}
	if ix.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_REQUIRES_ACTION {
		t.Fatalf("status = %v, want REQUIRES_ACTION", ix.GetStatus())
	}
	call := ix.GetSteps()[0].GetFunctionCall()
	if call.GetId() != "c1" || call.GetName() != "lookup" || call.GetArguments().GetFields()["q"].GetStringValue() != "x" {
		t.Errorf("function call = %v", call)
	}

	cancelReq := &v1alpha1.CancelInteractionRequest{Agent: "bot", Id: ix.GetId()}
	got, err := s.CancelInteraction(context.Background(), cancelReq)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_CANCELLED {
		t.Errorf("status = %v, want CANCELLED", got.GetStatus())
	}
	if _, err := s.CancelInteraction(context.Background(), cancelReq); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("second cancel: error = %v, want FailedPrecondition", err)
	}
}

func TestCreateInteraction_GeminiError(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusTooManyRequests, `{"error": {"code": 429, "message": "Quota exceeded.", "status": "RESOURCE_EXHAUSTED"}}`))
	ix, err := s.CreateInteraction(context.Background(), &v1alpha1.CreateInteractionRequest{Agent: "bot", Inputs: []*v1alpha1.Step{userText("Hi.")}})
	if err != nil {
		t.Fatal(err)
	}
	want := &v1alpha1.InteractionError{Code: "RESOURCE_EXHAUSTED", Message: "Quota exceeded."}
	if ix.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_FAILED || !proto.Equal(ix.GetError(), want) {
		t.Errorf("interaction = %v, want FAILED with %v", ix, want)
	}
}

func waitForStatus(t *testing.T, s *Server, id string, want v1alpha1.InteractionStatus) *v1alpha1.Interaction {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ix, err := s.GetInteraction(context.Background(), &v1alpha1.GetInteractionRequest{Agent: "bot", Id: id})
		if err != nil {
			t.Fatal(err)
		}
		if ix.GetStatus() == want {
			return ix
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %v, want %v", ix.GetStatus(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCreateInteraction_Background(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, completedReply))
	g.block = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	ix, err := s.CreateInteraction(ctx, &v1alpha1.CreateInteractionRequest{Agent: "bot", Inputs: []*v1alpha1.Step{userText("Hi.")}, Background: true})
	if err != nil {
		t.Fatal(err)
	}
	// The interaction outlives the request.
	cancel()
	if ix.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_IN_PROGRESS || len(ix.GetSteps()) != 0 {
		t.Errorf("interaction = %v, want in progress with no steps", ix)
	}
	for len(g.requests()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := g.requests()[0]["background"]; ok {
		t.Error("background was sent to Gemini")
	}
	close(g.block)
	got := waitForStatus(t, s, ix.GetId(), v1alpha1.InteractionStatus_INTERACTION_STATUS_COMPLETED)
	if len(got.GetSteps()) != 3 {
		t.Errorf("got %d steps, want the input and 2 steps", len(got.GetSteps()))
	}
}

func TestCancelInteraction_Background(t *testing.T) {
	s, g := newTestServer(t, reply(http.StatusOK, completedReply))
	g.block = make(chan struct{})
	defer close(g.block)
	ix, err := s.CreateInteraction(context.Background(), &v1alpha1.CreateInteractionRequest{Agent: "bot", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.CancelInteraction(context.Background(), &v1alpha1.CancelInteractionRequest{Agent: "bot", Id: ix.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_CANCELLED {
		t.Errorf("status = %v, want CANCELLED", got.GetStatus())
	}
	// The cancelled Gemini request does not overwrite the status.
	time.Sleep(50 * time.Millisecond)
	waitForStatus(t, s, ix.GetId(), v1alpha1.InteractionStatus_INTERACTION_STATUS_CANCELLED)
}

type fakeStream struct {
	grpc.ServerStream
	ctx    context.Context
	events []*v1alpha1.InteractionEvent
}

func (f *fakeStream) Context() context.Context { return f.ctx }

func (f *fakeStream) Send(ev *v1alpha1.InteractionEvent) error {
	f.events = append(f.events, ev)
	return nil
}

func eventType(ev *v1alpha1.InteractionEvent) string {
	return string(ev.ProtoReflect().WhichOneof(ev.ProtoReflect().Descriptor().Oneofs().ByName("type")).Name())
}

func TestStreamInteraction(t *testing.T) {
	tests := []struct {
		name      string
		code      int
		body      string
		wantTypes []string
	}{
		{
			name:      "completed",
			code:      http.StatusOK,
			body:      completedReply,
			wantTypes: []string{"interaction_created", "step_start", "step_stop", "step_start", "step_stop", "interaction_completed"},
		},
		{
			name:      "failed",
			code:      http.StatusInternalServerError,
			body:      `{"error": {"code": 500, "message": "Boom.", "status": "INTERNAL"}}`,
			wantTypes: []string{"interaction_created", "error"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, reply(tt.code, tt.body))
			stream := &fakeStream{ctx: context.Background()}
			req := &v1alpha1.StreamInteractionRequest{Request: &v1alpha1.CreateInteractionRequest{Agent: "bot", Inputs: []*v1alpha1.Step{userText("Hi.")}}}
			if err := s.StreamInteraction(req, stream); err != nil {
				t.Fatal(err)
			}
			var gotTypes []string
			for i, ev := range stream.events {
				gotTypes = append(gotTypes, eventType(ev))
				if want := string(rune('1' + i)); ev.GetEventId() != want {
					t.Errorf("event %d: id = %q, want %q", i, ev.GetEventId(), want)
				}
			}
			if !reflect.DeepEqual(gotTypes, tt.wantTypes) {
				t.Errorf("events = %v, want %v", gotTypes, tt.wantTypes)
			}
			if tt.name == "completed" {
				if got := stream.events[3].GetStepStart(); got.GetIndex() != 1 || got.GetStep().GetModelOutput() == nil {
					t.Errorf("second step_start = %v, want index 1 with the model output", got)
				}
				if got := stream.events[5].GetInteractionCompleted(); len(got.GetSteps()) != 2 {
					t.Errorf("interaction_completed has %d steps, want 2", len(got.GetSteps()))
				}
			}
		})
	}
}

func TestRequestErrors(t *testing.T) {
	s, _ := newTestServer(t, reply(http.StatusOK, completedReply))
	ctx := context.Background()
	tests := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{"create without agent", func() error {
			_, err := s.CreateInteraction(ctx, &v1alpha1.CreateInteractionRequest{})
			return err
		}, codes.InvalidArgument},
		{"create for unknown agent", func() error {
			_, err := s.CreateInteraction(ctx, &v1alpha1.CreateInteractionRequest{Agent: "nobody"})
			return err
		}, codes.NotFound},
		{"create in another atespace", func() error {
			_, err := s.CreateInteraction(ctx, &v1alpha1.CreateInteractionRequest{Atespace: "other", Agent: "bot"})
			return err
		}, codes.NotFound},
		{"stream without request", func() error {
			return s.StreamInteraction(&v1alpha1.StreamInteractionRequest{}, &fakeStream{ctx: ctx})
		}, codes.InvalidArgument},
		{"get without id", func() error {
			_, err := s.GetInteraction(ctx, &v1alpha1.GetInteractionRequest{Agent: "bot"})
			return err
		}, codes.InvalidArgument},
		{"get unknown", func() error {
			_, err := s.GetInteraction(ctx, &v1alpha1.GetInteractionRequest{Agent: "bot", Id: "nope"})
			return err
		}, codes.NotFound},
		{"cancel unknown", func() error {
			_, err := s.CancelInteraction(ctx, &v1alpha1.CancelInteractionRequest{Agent: "bot", Id: "nope"})
			return err
		}, codes.NotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := status.Code(tt.call()); got != tt.want {
				t.Errorf("code = %v, want %v", got, tt.want)
			}
		})
	}
}
