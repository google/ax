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
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestCodec_Encode(t *testing.T) {
	step := &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{Content: []*v1alpha1.Content{
		{Type: &v1alpha1.Content_Text{Text: "What is this?"}},
	}}}}
	obj, err := encode(step)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	got := mustJSON(t, string(b))
	want := mustJSON(t, `{"type": "user_input", "content": [
	  {"type": "text", "text": "What is this?"}
	]}`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("encode = %s, want %v", b, want)
	}
}

func TestCodec_RoundTrip(t *testing.T) {
	args, err := structpb.NewStruct(map[string]any{"path": "/src", "depth": 2})
	if err != nil {
		t.Fatal(err)
	}
	steps := []*v1alpha1.Step{
		{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{Content: []*v1alpha1.Content{
			{Type: &v1alpha1.Content_Text{Text: "List /src."}},
		}}}},
		{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{Content: []*v1alpha1.Content{
			{Type: &v1alpha1.Content_Text{Text: "Done."}},
		}}}},
		{Type: &v1alpha1.Step_Thought{Thought: &v1alpha1.ThoughtStep{Signature: "sig", Summary: []*v1alpha1.Content{
			{Type: &v1alpha1.Content_Text{Text: "Considering."}}},
		}}},
		{Type: &v1alpha1.Step_FunctionCall{FunctionCall: &v1alpha1.FunctionCallStep{Id: "c1", Name: "ls", Arguments: args}}},
		{Type: &v1alpha1.Step_FunctionResult{FunctionResult: &v1alpha1.FunctionResultStep{CallId: "c1", Name: "ls", Result: structpb.NewStringValue("a b"), IsError: true}}},
		{Type: &v1alpha1.Step_McpServerToolCall{McpServerToolCall: &v1alpha1.McpServerToolCallStep{Id: "m1", Name: "read", ServerName: "fs", Arguments: args}}},
		{Type: &v1alpha1.Step_McpServerToolResult{McpServerToolResult: &v1alpha1.McpServerToolResultStep{CallId: "m1", Name: "read", ServerName: "fs", Result: structpb.NewNumberValue(1), IsError: true}}},
	}
	for _, step := range steps {
		obj, err := encode(step)
		if err != nil {
			t.Fatal(err)
		}
		// Go through JSON text, as the steps do on the wire.
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		got := &v1alpha1.Step{}
		if err := decode(mustJSON(t, string(b)), got); err != nil {
			t.Fatalf("decode(%s): %v", b, err)
		}
		if !proto.Equal(got, step) {
			t.Errorf("round trip of %s = %v, want %v", b, got, step)
		}
	}
}

func TestCodec_DecodeSkipsUnknownTypes(t *testing.T) {
	got := &v1alpha1.Step{}
	err := decode(mustJSON(t, `{"type": "model_output", "content": [
	  {"type": "image", "data": "cG5n", "mime_type": "image/png"},
	  {"type": "text", "text": "Hi.", "unknown_field": 1}
	]}`), got)
	if err != nil {
		t.Fatal(err)
	}
	want := &v1alpha1.Step{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{Content: []*v1alpha1.Content{
		{Type: &v1alpha1.Content_Text{Text: "Hi."}},
	}}}}
	if !proto.Equal(got, want) {
		t.Errorf("decode = %v, want %v", got, want)
	}
	if err := decode(mustJSON(t, `{"type": "url_context_call"}`), &v1alpha1.Step{}); err == nil {
		t.Error("decoding an unknown step type: want an error")
	}
}
