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
	"errors"
	"reflect"
	"testing"

	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestStoreResolver(t *testing.T) {
	ctx := context.Background()
	st := memory.NewStore()
	params, err := structpb.NewStruct(map[string]any{"maxOutputTokens": 512, "systemInstruction": "Be terse."})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []*v1alpha1.Model{
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "pro", Atespace: "team"},
			Spec: &v1alpha1.ModelSpec{
				Provider:   "google",
				Model:      "gemini-3.8-pro",
				SecretKey:  &v1alpha1.SecretKeyRef{Name: "keys", Key: "gemini"},
				Parameters: params,
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "openai", Atespace: "team"},
			Spec:     &v1alpha1.ModelSpec{Provider: "openai", Model: "x"},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "nokey", Atespace: "team"},
			Spec:     &v1alpha1.ModelSpec{Model: "gemini-3.8-pro"},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Name: "unnamed", Atespace: "team"},
			Spec:     &v1alpha1.ModelSpec{Provider: "google"},
		},
	} {
		if err := st.SaveModel(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for name, model := range map[string]string{
		"bot":     "pro",
		"other":   "openai",
		"nokey":   "nokey",
		"unnamed": "unnamed",
		"nomodel": "missing",
	} {
		if err := st.SaveAgent(ctx, &v1alpha1.Agent{
			Metadata: &v1alpha1.ObjectMeta{Name: name, Atespace: "team"},
			Spec:     &v1alpha1.AgentSpec{Model: &v1alpha1.ModelRef{Name: model}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	r := &StoreResolver{Store: st, Secret: func(_ context.Context, namespace, name, key string) (string, error) {
		if namespace == "team" && name == "keys" && key == "gemini" {
			return "secret-value", nil
		}
		return "", errors.New("no such secret")
	}}

	got, err := r.ResolveAgent(ctx, "team", "bot")
	if err != nil {
		t.Fatal(err)
	}
	want := &Agent{
		Model:             "gemini-3.8-pro",
		APIKey:            "secret-value",
		SystemInstruction: "Be terse.",
		GenerationConfig:  map[string]any{"max_output_tokens": 512.0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ResolveAgent = %+v, want %+v", got, want)
	}

	for _, tt := range []struct {
		name string
		want codes.Code
	}{
		{"missing", codes.NotFound},
		{"other", codes.FailedPrecondition},
		{"nokey", codes.FailedPrecondition},
		{"unnamed", codes.FailedPrecondition},
		{"nomodel", codes.FailedPrecondition},
	} {
		if _, err := r.ResolveAgent(ctx, "team", tt.name); status.Code(err) != tt.want {
			t.Errorf("ResolveAgent(%q): error = %v, want %v", tt.name, err, tt.want)
		}
	}
}

func TestStoreResolver_DefaultAgent(t *testing.T) {
	ctx := context.Background()
	st := memory.NewStore()
	if err := st.SaveModel(ctx, &v1alpha1.Model{
		Metadata: &v1alpha1.ObjectMeta{Name: "default-model", Atespace: "team"},
		Spec:     &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-3.8-pro", SecretKey: &v1alpha1.SecretKeyRef{Name: "keys", Key: "gemini"}},
	}); err != nil {
		t.Fatal(err)
	}
	r := &StoreResolver{Store: st, Secret: func(_ context.Context, namespace, name, key string) (string, error) {
		return namespace + "/" + name + "/" + key, nil
	}}
	tests := []struct {
		atespace string
		want     *Agent
	}{
		// Ignores any default-model resource in the atespace.
		{"team", &Agent{Model: "gemini-4-hydrogen", APIKey: "team/gemini-api-secret/GEMINI_API_KEY"}},
		// Uses the default model and Secret.
		{"default", &Agent{Model: "gemini-4-hydrogen", APIKey: "default/gemini-api-secret/GEMINI_API_KEY"}},
	}
	for _, tt := range tests {
		got, err := r.ResolveAgent(ctx, tt.atespace, "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ResolveAgent(%q, \"\") = %+v, want %+v", tt.atespace, got, tt.want)
		}
	}
}

func TestSnakeCase(t *testing.T) {
	for in, want := range map[string]string{
		"maxOutputTokens": "max_output_tokens",
		"top_p":           "top_p",
		"temperature":     "temperature",
	} {
		if got := snakeCase(in); got != want {
			t.Errorf("snakeCase(%q) = %q, want %q", in, got, want)
		}
	}
}
