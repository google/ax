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
		{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: "What is this?"}}},
		{Type: &v1alpha1.Content_Image{Image: &v1alpha1.ImageContent{
			Source:     &v1alpha1.ImageContent_Data{Data: []byte("png")},
			MimeType:   "image/png",
			Resolution: v1alpha1.MediaResolution_MEDIA_RESOLUTION_ULTRA_HIGH,
		}}},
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
	  {"type": "text", "text": "What is this?"},
	  {"type": "image", "data": "cG5n", "mime_type": "image/png", "resolution": "ultra_high"}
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
			{Type: &v1alpha1.Content_Audio{Audio: &v1alpha1.AudioContent{Source: &v1alpha1.AudioContent_Uri{Uri: "gs://a.wav"}, MimeType: "audio/wav", Channels: 2, SampleRate: 16000}}},
			{Type: &v1alpha1.Content_Document{Document: &v1alpha1.DocumentContent{Source: &v1alpha1.DocumentContent_Data{Data: []byte{0, 1, 2}}, Resolution: v1alpha1.MediaResolution_MEDIA_RESOLUTION_LOW}}},
			{Type: &v1alpha1.Content_Video{Video: &v1alpha1.VideoContent{Source: &v1alpha1.VideoContent_Uri{Uri: "gs://v.mp4"}, Name: "clip"}}},
		}}}},
		{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{Content: []*v1alpha1.Content{
			{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: "Done.", Annotations: []*v1alpha1.Annotation{
				{StartIndex: 1, EndIndex: 4, Type: &v1alpha1.Annotation_FileCitation{FileCitation: &v1alpha1.FileCitation{DocumentUri: "doc", PageNumber: 3}}},
				{Type: &v1alpha1.Annotation_PlaceCitation{PlaceCitation: &v1alpha1.PlaceCitation{PlaceId: "places/1", ReviewSnippets: []*v1alpha1.ReviewSnippet{{Title: "Good"}}}}},
			}}}},
		}}}},
		{Type: &v1alpha1.Step_FunctionCall{FunctionCall: &v1alpha1.FunctionCallStep{Id: "c1", Name: "ls", Arguments: args}}},
		{Type: &v1alpha1.Step_FunctionResult{FunctionResult: &v1alpha1.FunctionResultStep{CallId: "c1", Name: "ls", Result: structpb.NewStringValue("a b"), IsError: true}}},
		{Type: &v1alpha1.Step_McpServerToolCall{McpServerToolCall: &v1alpha1.McpServerToolCallStep{Id: "m1", Name: "read", ServerName: "fs", Arguments: args}}},
		{Type: &v1alpha1.Step_McpServerToolResult{McpServerToolResult: &v1alpha1.McpServerToolResultStep{CallId: "m1", Name: "read", ServerName: "fs", Result: structpb.NewNumberValue(1)}}},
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

func TestCodec_GenerationConfig(t *testing.T) {
	obj, err := encode(&v1alpha1.GenerationConfig{
		Temperature:       0.7,
		StopSequences:     []string{"END"},
		ThinkingSummaries: v1alpha1.ThinkingSummaries_THINKING_SUMMARIES_NONE,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"stop_sequences":["END"],"temperature":0.7,"thinking_summaries":"none"}`; string(b) != want {
		t.Errorf("encode = %s, want %s", b, want)
	}
}

func TestCodec_DecodeSkipsUnknownTypes(t *testing.T) {
	got := &v1alpha1.Step{}
	err := decode(mustJSON(t, `{"type": "model_output", "content": [
	  {"type": "hologram", "data": "x"},
	  {"type": "text", "text": "Hi.", "unknown_field": 1}
	]}`), got)
	if err != nil {
		t.Fatal(err)
	}
	want := &v1alpha1.Step{Type: &v1alpha1.Step_ModelOutput{ModelOutput: &v1alpha1.ModelOutputStep{Content: []*v1alpha1.Content{
		{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: "Hi."}}},
	}}}}
	if !proto.Equal(got, want) {
		t.Errorf("decode = %v, want %v", got, want)
	}
	if err := decode(mustJSON(t, `{"type": "url_context_call"}`), &v1alpha1.Step{}); err == nil {
		t.Error("decoding a reserved step type: want an error")
	}
}
