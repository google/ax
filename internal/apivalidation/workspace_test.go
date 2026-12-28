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
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateCreateWorkspaceRequest(t *testing.T) {
	img := &v1alpha1.Profile{Image: "us-docker.pkg.dev/p/img@sha256:abc"}
	workspace := func(spec *v1alpha1.WorkspaceSpec) *v1alpha1.CreateWorkspaceRequest {
		return &v1alpha1.CreateWorkspaceRequest{Workspace: &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "ws"}, Spec: spec}}
	}
	// setup, git and file are requests for a workspace that has a profile.
	setup := func(setup *v1alpha1.WorkspaceSetup) *v1alpha1.CreateWorkspaceRequest {
		return workspace(&v1alpha1.WorkspaceSpec{Profile: img, Setup: setup})
	}
	git := func(repo *v1alpha1.GitRepo) *v1alpha1.CreateWorkspaceRequest {
		return setup(&v1alpha1.WorkspaceSetup{Git: []*v1alpha1.GitRepo{repo}})
	}
	file := func(path string) *v1alpha1.CreateWorkspaceRequest {
		return setup(&v1alpha1.WorkspaceSetup{Files: []*v1alpha1.File{{Path: path, Content: "x"}}})
	}
	spec := field.NewPath("workspace", "spec")
	gitPath := spec.Child("setup", "git").Index(0)
	filePath := spec.Child("setup", "files").Index(0).Child("path")
	invalid := func(path *field.Path) field.ErrorList { return field.ErrorList{field.Invalid(path, nil, "")} }
	notGitArgument := func(path *field.Path) field.ErrorList {
		return field.ErrorList{field.Invalid(path, nil, "").WithOrigin("format=ax-git-argument")}
	}
	noProfile := field.ErrorList{field.Required(spec.Child("profile"), "")}
	tests := []struct {
		name string
		req  *v1alpha1.CreateWorkspaceRequest
		want field.ErrorList
	}{
		{name: "valid", req: workspace(nil)},
		{name: "missing workspace", req: &v1alpha1.CreateWorkspaceRequest{}, want: field.ErrorList{field.Required(field.NewPath("workspace"), "")}},
		{name: "missing workspace.metadata", req: &v1alpha1.CreateWorkspaceRequest{Workspace: &v1alpha1.Workspace{}}, want: field.ErrorList{field.Required(field.NewPath("workspace", "metadata"), "")}},
		{
			name: "full workspace",
			req: workspace(&v1alpha1.WorkspaceSpec{
				Profile: &v1alpha1.Profile{
					Image:     "us-docker.pkg.dev/p/img@sha256:abc",
					Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: "2", Memory: "4Gi"}},
				},
				Setup: &v1alpha1.WorkspaceSetup{
					Git:      []*v1alpha1.GitRepo{{Name: "repo", Repo: "https://github.com/org/repo.git", Dir: ".", Ref: "main", Depth: 1}},
					Files:    []*v1alpha1.File{{Path: "AGENTS.md", Content: "hi"}},
					Skills:   &v1alpha1.SkillsConfig{Path: "/opt/skills"},
					Commands: []string{"go mod download"},
					Gateway:  &v1alpha1.GatewayRef{Name: "build-gw"},
				},
				Mcp: &v1alpha1.MCPConfig{Servers: []*v1alpha1.MCPServer{{Name: "gh", Endpoint: "https://example.com/mcp"}}},
			}),
		},
		{name: "local repo fixture path", req: git(&v1alpha1.GitRepo{Repo: "/opt/e2e-fixtures/sample-repo.git", Ref: "main"})},
		{name: "missing file path", req: file(""), want: field.ErrorList{field.Required(filePath, "")}},
		{name: "blank file path", req: file(" "), want: invalid(filePath)},
		{name: "file path escapes workspace", req: file("../etc/passwd"), want: invalid(filePath)},
		{name: "file path absolute", req: file("/etc/passwd"), want: invalid(filePath)},
		{name: "file path dot", req: file("."), want: invalid(filePath)},
		{name: "file path trailing slash", req: file("dir/"), want: invalid(filePath)},
		{name: "missing git repo", req: git(&v1alpha1.GitRepo{Ref: "main"}), want: field.ErrorList{field.Required(gitPath.Child("repo"), "")}},
		{name: "blank git repo", req: git(&v1alpha1.GitRepo{Repo: "\u00a0"}), want: invalid(gitPath.Child("repo"))},
		{name: "ssh git repo", req: git(&v1alpha1.GitRepo{Repo: "git@github.com:org/repo.git"}), want: invalid(gitPath.Child("repo"))},
		{name: "uppercase ssh git repo", req: git(&v1alpha1.GitRepo{Repo: "SSH://git@github.com/org/repo.git"}), want: invalid(gitPath.Child("repo"))},
		{name: "git repo leading dash", req: git(&v1alpha1.GitRepo{Repo: "--upload-pack=bad"}), want: notGitArgument(gitPath.Child("repo"))},
		{
			name: "git ref option injection",
			req:  git(&v1alpha1.GitRepo{Repo: "https://example.com/r.git", Ref: "--upload-pack=touch /tmp/pwn"}),
			want: notGitArgument(gitPath.Child("ref")),
		},
		{name: "git ref whitespace", req: git(&v1alpha1.GitRepo{Repo: "https://example.com/r.git", Ref: "main "}), want: notGitArgument(gitPath.Child("ref"))},
		{
			name: "negative git depth",
			req:  git(&v1alpha1.GitRepo{Repo: "https://example.com/r.git", Depth: -1}),
			want: field.ErrorList{field.Invalid(gitPath.Child("depth"), nil, "").WithOrigin("minimum")},
		},
		{name: "git name escapes workspace", req: git(&v1alpha1.GitRepo{Name: "../escaped-repo", Repo: "https://example.com/r.git"}), want: invalid(gitPath.Child("name"))},
		{name: "git name absolute", req: git(&v1alpha1.GitRepo{Name: "/etc/repo", Repo: "https://example.com/r.git"}), want: invalid(gitPath.Child("name"))},
		{name: "git name dot", req: git(&v1alpha1.GitRepo{Name: ".", Repo: "https://example.com/r.git"}), want: invalid(gitPath.Child("name"))},
		{name: "git dir escapes workspace", req: git(&v1alpha1.GitRepo{Repo: "https://example.com/r.git", Dir: "../escape"}), want: invalid(gitPath.Child("dir"))},
		{name: "git dir absolute", req: git(&v1alpha1.GitRepo{Repo: "https://example.com/r.git", Dir: "/etc"}), want: invalid(gitPath.Child("dir"))},
		{
			name: "git repos in separate directories",
			req:  setup(&v1alpha1.WorkspaceSetup{Git: []*v1alpha1.GitRepo{{Repo: "https://example.com/a/tools.git"}, {Repo: "https://example.com/b/tools.git", Dir: "."}}}),
		},
		{
			name: "git repos in one directory",
			req:  setup(&v1alpha1.WorkspaceSetup{Git: []*v1alpha1.GitRepo{{Repo: "https://example.com/a/tools.git"}, {Repo: "https://example.com/a/lib.git", Dir: "./tools/"}}}),
			want: field.ErrorList{field.Duplicate(spec.Child("setup", "git").Index(1).Child("dir"), nil)},
		},
		{
			name: "skills path escapes workspace",
			req:  setup(&v1alpha1.WorkspaceSetup{Skills: &v1alpha1.SkillsConfig{Path: "../outside-skills"}}),
			want: invalid(spec.Child("setup", "skills", "path")),
		},
		{
			name: "invalid profile resources",
			req: workspace(&v1alpha1.WorkspaceSpec{Profile: &v1alpha1.Profile{
				Image:     "us-docker.pkg.dev/p/img@sha256:abc",
				Resources: &v1alpha1.ResourcesSpec{Limits: &v1alpha1.ResourceList{Cpu: "bad"}},
			}}),
			want: invalid(spec.Child("profile", "resources", "limits", "cpu")),
		},
		{
			name: "invalid setup gateway",
			req:  setup(&v1alpha1.WorkspaceSetup{Gateway: &v1alpha1.GatewayRef{Name: "Bad_Name"}}),
			want: field.ErrorList{field.Invalid(spec.Child("setup", "gateway", "name"), nil, "").WithOrigin("format=k8s-short-name")},
		},
		{name: "mcp only", req: workspace(&v1alpha1.WorkspaceSpec{Mcp: &v1alpha1.MCPConfig{Servers: []*v1alpha1.MCPServer{{Name: "gh", Endpoint: "https://example.com/mcp"}}}})},
		{name: "setup with image", req: setup(&v1alpha1.WorkspaceSetup{Commands: []string{"npm ci"}})},
		{name: "ateTemplate", req: workspace(&v1alpha1.WorkspaceSpec{Profile: &v1alpha1.Profile{AteTemplate: &v1alpha1.ObjectRef{Name: "tpl"}}})},
		{name: "setup gateway only", req: workspace(&v1alpha1.WorkspaceSpec{Setup: &v1alpha1.WorkspaceSetup{Gateway: &v1alpha1.GatewayRef{Name: "gw"}}})},
		{name: "commands without profile", req: workspace(&v1alpha1.WorkspaceSpec{Setup: &v1alpha1.WorkspaceSetup{Commands: []string{"npm ci"}}}), want: noProfile},
		{
			name: "git without profile",
			req:  workspace(&v1alpha1.WorkspaceSpec{Setup: &v1alpha1.WorkspaceSetup{Git: []*v1alpha1.GitRepo{{Repo: "https://github.com/google/ax"}}}}),
			want: noProfile,
		},
		{
			name: "files without profile",
			req:  workspace(&v1alpha1.WorkspaceSpec{Setup: &v1alpha1.WorkspaceSetup{Files: []*v1alpha1.File{{Path: "AGENTS.md"}}}}),
			want: noProfile,
		},
		{name: "skills without profile", req: workspace(&v1alpha1.WorkspaceSpec{Setup: &v1alpha1.WorkspaceSetup{Skills: &v1alpha1.SkillsConfig{}}}), want: noProfile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateCreateWorkspaceRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateListWorkspacesRequest(t *testing.T) {
	tests := []struct {
		name string
		req  *v1alpha1.ListWorkspacesRequest
		want field.ErrorList
	}{
		{name: "zero page size", req: &v1alpha1.ListWorkspacesRequest{}},
		{name: "negative page size", req: &v1alpha1.ListWorkspacesRequest{PageSize: -1}, want: field.ErrorList{field.Invalid(field.NewPath("page_size"), nil, "").WithOrigin("minimum")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateListWorkspacesRequest(context.Background(), tt.req), tt.want)
		})
	}
}
