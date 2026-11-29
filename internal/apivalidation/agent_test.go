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

package apivalidation_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func validAgent() *v1alpha1.Agent {
	return &v1alpha1.Agent{
		Metadata: &v1alpha1.ObjectMeta{Name: "review-bot"},
		Spec: &v1alpha1.AgentSpec{
			DisplayName: "Review Bot",
			Description: "Reviews pull requests.",
			Workspace:   &v1alpha1.WorkspaceRef{Name: "repo"},
			Goal:        &v1alpha1.Goal{Text: "Review open pull requests."},
			Model:       &v1alpha1.ModelSpec{Provider: "google", Model: "gemini-3.8-flash"},
			Gateway:     &v1alpha1.GatewayRef{Name: "review-bot-gw"},
		},
	}
}

func TestValidateCreateAgentRequest_Required(t *testing.T) {
	tests := []struct {
		name string
		req  *v1alpha1.CreateAgentRequest
		want field.ErrorList
	}{
		{name: "valid", req: &v1alpha1.CreateAgentRequest{Agent: validAgent()}},
		{name: "missing agent", req: &v1alpha1.CreateAgentRequest{}, want: field.ErrorList{field.Required(field.NewPath("agent"), "")}},
		{name: "missing metadata and spec", req: &v1alpha1.CreateAgentRequest{Agent: &v1alpha1.Agent{}}, want: field.ErrorList{
			field.Required(field.NewPath("agent", "metadata"), ""),
			field.Required(field.NewPath("agent", "spec"), ""),
		}},
		{name: "missing spec fields", req: &v1alpha1.CreateAgentRequest{Agent: &v1alpha1.Agent{
			Metadata: &v1alpha1.ObjectMeta{Name: "a"},
			Spec:     &v1alpha1.AgentSpec{},
		}}, want: field.ErrorList{
			field.Required(field.NewPath("agent", "spec", "workspace"), ""),
			field.Required(field.NewPath("agent", "spec", "goal"), ""),
			field.Required(field.NewPath("agent", "spec", "model"), ""),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateCreateAgentRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateAgent(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*v1alpha1.AgentSpec)
		wantErr string
	}{
		{name: "no gateway", mutate: func(s *v1alpha1.AgentSpec) { s.Gateway = nil }},
		{name: "zero replicas", mutate: func(s *v1alpha1.AgentSpec) { s.Replicas = proto.Int32(0) }},
		{name: "negative replicas", mutate: func(s *v1alpha1.AgentSpec) { s.Replicas = proto.Int32(-1) }, wantErr: "replicas"},
		{name: "empty workspace name", mutate: func(s *v1alpha1.AgentSpec) { s.Workspace.Name = "" }, wantErr: "spec.workspace.name"},
		{name: "relative workspace path", mutate: func(s *v1alpha1.AgentSpec) { s.Workspace.Path = "src" }, wantErr: "must be absolute"},
		{name: "blank goal", mutate: func(s *v1alpha1.AgentSpec) { s.Goal.Text = "  " }, wantErr: "spec.goal.text"},
		{name: "missing model provider", mutate: func(s *v1alpha1.AgentSpec) { s.Model.Provider = "" }, wantErr: "spec.model.provider"},
		{name: "missing model name", mutate: func(s *v1alpha1.AgentSpec) { s.Model.Model = "" }, wantErr: "spec.model.model"},
		{name: "invalid gateway name", mutate: func(s *v1alpha1.AgentSpec) { s.Gateway.Name = "" }, wantErr: "spec.gateway.name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := validAgent()
			tt.mutate(a.Spec)
			for _, errs := range []field.ErrorList{
				apivalidation.ValidateCreateAgentRequest(context.Background(), &v1alpha1.CreateAgentRequest{Agent: a}),
				apivalidation.ValidateUpdateAgentRequest(context.Background(), &v1alpha1.UpdateAgentRequest{Agent: a}),
			} {
				err := errs.ToAggregate()
				if tt.wantErr == "" {
					if err != nil {
						t.Errorf("unexpected error: %v", err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
				}
			}
		})
	}
}
