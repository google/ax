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
	"math"
	"strings"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidateCreateTaskRequest(t *testing.T) {
	img := &v1alpha1.Profile{Image: "us-docker.pkg.dev/p/img@sha256:abc"}
	named := func(name string, spec *v1alpha1.TaskSpec) *v1alpha1.CreateTaskRequest {
		return &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: name}, Spec: spec}}
	}
	task := func(spec *v1alpha1.TaskSpec) *v1alpha1.CreateTaskRequest { return named("task", spec) }
	spec := field.NewPath("task", "spec")
	noProfile := field.ErrorList{field.Required(spec.Child("profile"), "")}
	tests := []struct {
		name string
		req  *v1alpha1.CreateTaskRequest
		want field.ErrorList
	}{
		{name: "valid", req: task(&v1alpha1.TaskSpec{Profile: img})},
		{name: "missing task", req: &v1alpha1.CreateTaskRequest{}, want: field.ErrorList{field.Required(field.NewPath("task"), "")}},
		{
			name: "missing task.metadata",
			req:  &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{Spec: &v1alpha1.TaskSpec{Profile: img}}},
			want: field.ErrorList{field.Required(field.NewPath("task", "metadata"), "")},
		},
		{
			name: "name with the setup actor prefix",
			req:  named(apivalidation.SetupActorPrefix+"foo", &v1alpha1.TaskSpec{Profile: img}),
			want: field.ErrorList{field.Invalid(field.NewPath("task", "metadata", "name"), nil, "")},
		},
		{name: "name that contains the setup actor prefix", req: named("my-"+apivalidation.SetupActorPrefix+"task", &v1alpha1.TaskSpec{Profile: img})},
		{name: "nil spec", req: task(nil), want: noProfile},
		{name: "no profile or workspace", req: task(&v1alpha1.TaskSpec{Commands: []string{"true"}}), want: noProfile},
		{name: "empty profile without workspace", req: task(&v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{}}), want: noProfile},
		{name: "no profile inherits workspace", req: task(&v1alpha1.TaskSpec{Workspace: &v1alpha1.WorkspaceRef{Name: "a"}})},
		{
			name: "profile with an invalid cpu limit",
			req: task(&v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{
				Image:     "us-docker.pkg.dev/p/img@sha256:abc",
				Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: "abc"}},
			}}),
			want: field.ErrorList{field.Invalid(spec.Child("profile", "resources", "limits", "cpu"), nil, "")},
		},
		{name: "profile ateTemplate.name", req: task(&v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{AteTemplate: &v1alpha1.ObjectRef{Name: "base-template"}}})},
		{name: "default path", req: task(&v1alpha1.TaskSpec{Profile: img, Workspace: &v1alpha1.WorkspaceRef{Name: "a"}})},
		{name: "explicit path", req: task(&v1alpha1.TaskSpec{Profile: img, Workspace: &v1alpha1.WorkspaceRef{Name: "a", Path: "/x"}})},
		{
			name: "nameless binding",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Workspace: &v1alpha1.WorkspaceRef{Path: "/w"}}),
			want: field.ErrorList{field.Required(spec.Child("workspace", "name"), "")},
		},
		{
			name: "relative path",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Workspace: &v1alpha1.WorkspaceRef{Name: "a", Path: "rel"}}),
			want: field.ErrorList{field.Invalid(spec.Child("workspace", "path"), nil, "").WithOrigin("format=ax-absolute-path")},
		},
		{name: "gateway", req: task(&v1alpha1.TaskSpec{Profile: img, Gateway: &v1alpha1.GatewayRef{Name: "gw"}})},
		{
			name: "nameless gateway",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Gateway: &v1alpha1.GatewayRef{}}),
			want: field.ErrorList{field.Required(spec.Child("gateway", "name"), "")},
		},
		{name: "goal and session_id", req: task(&v1alpha1.TaskSpec{Profile: img, Goal: &v1alpha1.Goal{Text: "Fix failing unit tests"}, SessionId: "session-42"})},
		{name: "config", req: task(&v1alpha1.TaskSpec{Profile: img, Config: mustStruct(t, map[string]any{"suite": "swe", "shard": map[string]any{"index": 7}})})},
		{
			name: "oversized config",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Config: mustStruct(t, map[string]any{"blob": strings.Repeat("x", apivalidation.MaxTaskConfigSize)})}),
			want: field.ErrorList{field.TooLong(spec.Child("config"), nil, apivalidation.MaxTaskConfigSize)},
		},
		{
			name: "config that cannot be encoded",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Config: &structpb.Struct{Fields: map[string]*structpb.Value{"x": structpb.NewNumberValue(math.NaN())}}}),
			want: field.ErrorList{field.Invalid(field.NewPath("task"), nil, ""), field.Invalid(spec.Child("config"), nil, "")},
		},
		{name: "config near the limit", req: task(&v1alpha1.TaskSpec{Profile: img, Config: mustStruct(t, map[string]any{"blob": strings.Repeat("x", apivalidation.MaxTaskConfigSize-100)})})},
		{
			// Each value fits on its own, but together they do not fit in one
			// Substrate environment variable.
			name: "oversized task",
			req: task(&v1alpha1.TaskSpec{
				Profile: img,
				Config:  mustStruct(t, map[string]any{"blob": strings.Repeat("x", apivalidation.MaxTaskConfigSize-100)}),
				Env:     []*v1alpha1.EnvVar{{Name: "BIG", Value: strings.Repeat("y", 16<<10)}},
			}),
			want: field.ErrorList{field.TooLong(field.NewPath("task"), nil, apivalidation.MaxTaskYAMLSize)},
		},
		{
			name: "oversized commands",
			req:  task(&v1alpha1.TaskSpec{Profile: img, Commands: []string{"sh", "-c", strings.Repeat("z", apivalidation.MaxEnvValueSize)}}),
			want: field.ErrorList{field.TooLong(field.NewPath("task"), nil, apivalidation.MaxTaskYAMLSize)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateCreateTaskRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateListTasksRequest(t *testing.T) {
	tests := []struct {
		name string
		req  *v1alpha1.ListTasksRequest
		want field.ErrorList
	}{
		{name: "zero page size", req: &v1alpha1.ListTasksRequest{}},
		{name: "negative page size", req: &v1alpha1.ListTasksRequest{PageSize: -1}, want: field.ErrorList{field.Invalid(field.NewPath("page_size"), nil, "").WithOrigin("minimum")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateListTasksRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateForkTaskRequest(t *testing.T) {
	req := func(src, name string, ov *v1alpha1.ForkOverrides) *v1alpha1.ForkTaskRequest {
		return &v1alpha1.ForkTaskRequest{SourceTask: src, Name: name, Overrides: ov}
	}
	tests := []struct {
		name string
		req  *v1alpha1.ForkTaskRequest
		want field.ErrorList
	}{
		{name: "valid commands", req: req("src", "fork-1", &v1alpha1.ForkOverrides{Commands: []string{"go", "test"}})},
		{name: "nil overrides", req: req("src", "fork-1", nil)},
		{name: "empty overrides", req: req("src", "fork-1", &v1alpha1.ForkOverrides{})},
		{
			name: "missing source_task",
			req:  req("", "fork-1", &v1alpha1.ForkOverrides{Commands: []string{"true"}}),
			want: field.ErrorList{field.Required(field.NewPath("source_task"), "")},
		},
		{
			name: "missing name",
			req:  req("src", "", &v1alpha1.ForkOverrides{Commands: []string{"true"}}),
			want: field.ErrorList{field.Required(field.NewPath("name"), "")},
		},
		{
			name: "invalid name format",
			req:  req("src", "Bad_Name", &v1alpha1.ForkOverrides{Commands: []string{"true"}}),
			want: field.ErrorList{field.Invalid(field.NewPath("name"), nil, "").WithOrigin("format=k8s-short-name")},
		},
		{
			name: "reserved setup actor prefix",
			req:  req("src", apivalidation.SetupActorPrefix+"fork", &v1alpha1.ForkOverrides{Commands: []string{"true"}}),
			want: field.ErrorList{field.Invalid(field.NewPath("name"), nil, "")},
		},
		{
			name: "name equals source_task",
			req:  req("src", "src", &v1alpha1.ForkOverrides{Commands: []string{"true"}}),
			want: field.ErrorList{field.Invalid(field.NewPath("name"), nil, "")},
		},
		{
			name: "gateway and no_gateway both set",
			req: req("src", "fork-1", &v1alpha1.ForkOverrides{
				Commands:  []string{"true"},
				Gateway:   &v1alpha1.GatewayRef{Name: "gw"},
				NoGateway: true,
			}),
			want: field.ErrorList{field.Invalid(field.NewPath("overrides", "no_gateway"), nil, "")},
		},
		{
			name: "oversized config",
			req: req("src", "fork-1", &v1alpha1.ForkOverrides{
				Commands: []string{"true"},
				Config:   mustStruct(t, map[string]any{"k": strings.Repeat("x", apivalidation.MaxTaskConfigSize)}),
			}),
			want: field.ErrorList{field.TooLong(field.NewPath("overrides", "config"), nil, apivalidation.MaxTaskConfigSize)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateForkTaskRequest(context.Background(), tt.req), tt.want)
		})
	}
}
