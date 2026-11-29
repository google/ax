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

package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

// fullTask returns a Task with every field populated so round trips exercise
// the whole schema, including timestamps and status.
func fullTask() *v1alpha1.Task {
	return &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:       "full",
			Atespace:   "default",
			CreateTime: timestamppb.New(time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)),
			Uid:        "550e8400-e29b-41d4-a716-446655440000",
			Labels:     map[string]string{"team": "platform"},
			Owner:      "alice@example.com",
			UpdateTime: timestamppb.New(time.Date(2026, 9, 19, 12, 1, 0, 0, time.UTC)),
			DeleteTime: timestamppb.New(time.Date(2026, 9, 19, 12, 10, 0, 0, time.UTC)),
		},
		Spec: &v1alpha1.TaskSpec{
			Profile: &v1alpha1.Profile{
				Image: "example.com/img@sha256:deadbeef",
				Resources: &v1alpha1.ResourcesSpec{
					Limits: &v1alpha1.ResourceList{Cpu: "500m", Memory: "1Gi"},
				},
			},
			Commands:  []string{"sh", "-c", "true"},
			Env:       []*v1alpha1.EnvVar{{Name: "A", Value: "1"}},
			Workspace: &v1alpha1.WorkspaceRef{Name: "ws", Path: "/workspace"},
			Debug:     true,
			Goal:      &v1alpha1.Goal{Text: "Run verification suite"},
			Gateway:   &v1alpha1.GatewayRef{Name: "gw"},
			SessionId: "sess-123",
		},
		Status: &v1alpha1.TaskStatus{
			Actor:    "actor-1",
			ActorUid: "actor-uid-1",
			Conditions: []*v1alpha1.Condition{{
				Type:       "Ready",
				Status:     "True",
				Reason:     "TaskRunning",
				Message:    "ok",
				UpdateTime: timestamppb.New(time.Date(2026, 9, 19, 12, 5, 0, 0, time.UTC)),
			}},
			State: v1alpha1.TaskState_TASK_STATE_RUNNING,
			AteTemplate: &v1alpha1.ObjectRef{
				Name:     "ax-3f9c1a2b5d7e9f01",
				Atespace: "shared",
			},
			ResolvedArgv: []string{"sh", "-c", "true"},
		},
	}
}

func TestTask_RoundTrip(t *testing.T) {
	want := fullTask()
	out, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.Task
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !proto.Equal(want, &got) {
		t.Errorf("yaml round trip changed the task\n%s", out)
	}
}

func TestTask_YAMLFieldNames(t *testing.T) {
	out, err := yaml.Marshal(fullTask())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"createTime: 2026-09-19T12:00:00Z",
		"updateTime: 2026-09-19T12:01:00Z",
		"deleteTime: 2026-09-19T12:10:00Z",
		"sessionId: sess-123",
		"state: TASK_STATE_RUNNING",
		"actorUid: actor-uid-1",
		"ateTemplate:",
		"resolvedArgv:",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("yaml missing %s:\n%s", want, out)
		}
	}
}

func TestTask_RejectsRemovedAndDeferredFields(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{name: "spec_image", src: "kind: Task\nspec:\n  image: alpine\n", wantErr: "image"},
		{name: "spec_command_singular", src: "kind: Task\nspec:\n  command:\n    - sh\n", wantErr: "command"},
		{name: "spec_resources", src: "kind: Task\nspec:\n  resources:\n    limits:\n      cpu: 1\n", wantErr: "resources"},
		{name: "spec_budget_deferred", src: "kind: Task\nspec:\n  budget:\n    maxWallclock: 60s\n", wantErr: "budget"},
		{name: "spec_parent_task_id_deferred", src: "kind: Task\nspec:\n  parentTaskId: p1\n", wantErr: "parentTaskId"},
		{name: "spec_cascade_deferred", src: "kind: Task\nspec:\n  cascadeOnParentDelete: true\n", wantErr: "cascadeOnParentDelete"},
		{name: "status_phase_removed", src: "kind: Task\nstatus:\n  phase: Running\n", wantErr: "phase"},
		{name: "status_id_removed", src: "kind: Task\nstatus:\n  id: t-1\n", wantErr: "id"},
		{name: "status_worker_ip_removed", src: "kind: Task\nstatus:\n  workerIP: 10.0.0.1\n", wantErr: "workerIP"},
		{name: "status_status_detail_removed", src: "kind: Task\nstatus:\n  statusDetail:\n    detail: OOMKilled\n", wantErr: "statusDetail"},
		{name: "status_outcome_removed", src: "kind: Task\nstatus:\n  outcome:\n    exitCode: 0\n", wantErr: "outcome"},
		{name: "status_parent_tag_deferred", src: "kind: Task\nstatus:\n  parentTag: tag-1\n", wantErr: "parentTag"},
		{name: "status_init_start_time_deferred", src: "kind: Task\nstatus:\n  initStartTime: 2026-09-19T12:00:00Z\n", wantErr: "initStartTime"},
		{name: "status_current_start_time_deferred", src: "kind: Task\nstatus:\n  currentStartTime: 2026-09-19T12:00:00Z\n", wantErr: "currentStartTime"},
		{name: "status_end_time_deferred", src: "kind: Task\nstatus:\n  endTime: 2026-09-19T12:00:00Z\n", wantErr: "endTime"},
		{name: "status_working_duration_deferred", src: "kind: Task\nstatus:\n  workingDuration: 30s\n", wantErr: "workingDuration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var task v1alpha1.Task
			err := yaml.Unmarshal([]byte(tc.src), &task)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("yaml.Unmarshal() error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestTask_YAMLOutputShape(t *testing.T) {
	out, err := yaml.Marshal(fullTask())
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)

	// Top-level keys follow the proto definition, not alphabetical order.
	order := []string{"apiVersion:", "kind:", "metadata:", "spec:", "status:"}
	last := -1
	for _, key := range order {
		idx := strings.Index(s, "\n"+key)
		if key == "apiVersion:" {
			idx = strings.Index(s, key)
		}
		if idx < 0 || idx < last {
			t.Errorf("expected %s in proto order, got:\n%s", key, s)
		}
		last = idx
	}

	// Strings that look like other types are quoted so they read back as strings.
	if !strings.Contains(s, `status: "True"`) {
		t.Errorf("expected condition status to be quoted:\n%s", s)
	}
	// Unset fields are omitted rather than rendered as null.
	if strings.Contains(s, "null") {
		t.Errorf("expected no null values:\n%s", s)
	}
}

func TestStrictDecoding_RejectsUnknownFields(t *testing.T) {
	var task v1alpha1.Task
	err := yaml.Unmarshal([]byte("kind: Task\nspec:\n  imgae: typo\n"), &task)
	if err == nil || !strings.Contains(err.Error(), "imgae") {
		t.Errorf("expected error naming the unknown field, got %v", err)
	}
}

func TestWorkspace_MCP_UnmarshalYAML(t *testing.T) {
	// Legacy: spec.mcp as a bare list of servers.
	flatYAML := `
kind: Workspace
spec:
  mcp:
    - name: tool-1
      endpoint: "http://tool-1:8080"
    - name: tool-2
      command: "npx"
      args: ["-y", "@modelcontextprotocol/server"]
`
	var flatWS v1alpha1.Workspace
	if err := yaml.Unmarshal([]byte(flatYAML), &flatWS); err != nil {
		t.Fatalf("unmarshaling flat mcp: %v", err)
	}
	if len(flatWS.Spec.Mcp.GetServers()) != 2 || flatWS.Spec.Mcp.Servers[0].Name != "tool-1" {
		t.Fatalf("unexpected servers from flat list: %+v", flatWS.Spec.Mcp)
	}

	// Current: registries and servers, including a static registry with nested servers.
	structuredYAML := `
kind: Workspace
spec:
  mcp:
    registries:
      - provider: google
        query: "mcp.tags:git"
      - provider: static
        servers:
          - name: git-tools
            endpoint: "http://git-mcp.default.svc.cluster.local:8080"
    servers:
      - name: tool-1
        endpoint: "http://tool-1:8080"
`
	var ws v1alpha1.Workspace
	if err := yaml.Unmarshal([]byte(structuredYAML), &ws); err != nil {
		t.Fatalf("unmarshaling structured mcp: %v", err)
	}
	if len(ws.Spec.Mcp.Registries) != 2 || ws.Spec.Mcp.Registries[0].Query != "mcp.tags:git" {
		t.Errorf("unexpected registries: %+v", ws.Spec.Mcp.Registries)
	}
	if got := ws.Spec.Mcp.Registries[1]; got.Provider != "static" || len(got.Servers) != 1 || got.Servers[0].Name != "git-tools" {
		t.Errorf("unexpected static registry: %+v", got)
	}
	if len(ws.Spec.Mcp.Servers) != 1 {
		t.Errorf("unexpected servers: %+v", ws.Spec.Mcp.Servers)
	}
}

func TestWorkspace_RoundTrip(t *testing.T) {
	wsYAML := `
apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: full-ws
  atespace: default
spec:
  mcp:
    registries:
      - provider: google
        query: "mcp.tags:build"
    servers:
      - name: github-mcp
        endpoint: "https://api.githubcopilot.com/mcp"
  profile:
    image: "us-docker.pkg.dev/proj/img@sha256:deadbeef"
    resources:
      limits:
        cpu: "4"
        memory: "8Gi"
    ateTemplate:
      name: base-tmpl
      atespace: shared
  setup:
    git:
      - name: origin
        repo: "https://github.com/chalk/chalk.git"
        dir: chalk
        depth: 1
        ref: "main"
    files:
      - path: AGENTS.md
        content: "# Rules\n"
    skills:
      registries:
        - provider: google
          query: "skills.tags:golang"
      path: "/.agents/skills"
    commands:
      - "go mod download"
    gateway:
      name: setup-egress
status:
  phase: Ready
`
	var ws v1alpha1.Workspace
	if err := yaml.Unmarshal([]byte(wsYAML), &ws); err != nil {
		t.Fatalf("unmarshaling workspace: %v", err)
	}
	setup := ws.GetSpec().GetSetup()
	if setup.GetGit()[0].GetDepth() != 1 || setup.GetGit()[0].GetRef() != "main" || setup.GetSkills().GetPath() != "/.agents/skills" {
		t.Fatalf("unexpected workspace setup: %+v", setup)
	}
	if got := ws.GetStatus().GetPhase(); got != "Ready" {
		t.Fatalf("status.phase = %q, want Ready", got)
	}

	out, err := yaml.Marshal(&ws)
	if err != nil {
		t.Fatal(err)
	}
	var again v1alpha1.Workspace
	if err := yaml.Unmarshal(out, &again); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&ws, &again) {
		t.Errorf("workspace round trip changed:\n%s", out)
	}
}

func TestWorkspace_RejectsRemovedLegacyFields(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{name: "top_level_git", src: "kind: Workspace\nspec:\n  git:\n    - repo: https://example.com/r.git\n", wantErr: "git"},
		{name: "top_level_files", src: "kind: Workspace\nspec:\n  files:\n    - path: a.txt\n", wantErr: "files"},
		{name: "top_level_skills", src: "kind: Workspace\nspec:\n  skills:\n    path: /.ax/skills\n", wantErr: "skills"},
		{name: "git_branch_instead_of_ref", src: "kind: Workspace\nspec:\n  setup:\n    git:\n      - repo: https://example.com/r.git\n        branch: main\n", wantErr: "branch"},
		{name: "resources_requests", src: "kind: Workspace\nspec:\n  profile:\n    resources:\n      requests:\n        cpu: 500m\n", wantErr: "requests"},
		{name: "profile_snapshot_fidelity", src: "kind: Workspace\nspec:\n  profile:\n    snapshotFidelity: ROOTFS\n", wantErr: "snapshotFidelity"},
		{name: "profile_worker_selector", src: "kind: Workspace\nspec:\n  profile:\n    workerSelector:\n      pool: gpu\n", wantErr: "workerSelector"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ws v1alpha1.Workspace
			err := yaml.Unmarshal([]byte(tc.src), &ws)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("yaml.Unmarshal() error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestModel_SecretKey_UnmarshalYAML(t *testing.T) {
	cases := map[string]string{
		"structured": `
spec:
  provider: google
  secretKey:
    name: the-secret
    key: the-key
`,
		"legacy secretKeyRef": `
spec:
  provider: google
  secretKeyRef:
    name: the-secret
    key: the-key
`,
		"legacy apiKey.secretKeyRef": `
spec:
  provider: google
  apiKey:
    secretKeyRef:
      name: the-secret
      key: the-key
`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			var m v1alpha1.Model
			if err := yaml.Unmarshal([]byte("kind: Model\n"+src), &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := m.Spec.GetSecretKey(); got.GetName() != "the-secret" || got.GetKey() != "the-key" {
				t.Errorf("unexpected secretKey: %+v", got)
			}
		})
	}

	t.Run("legacy bare string", func(t *testing.T) {
		var m v1alpha1.Model
		if err := yaml.Unmarshal([]byte("kind: Model\nspec:\n  provider: google\n  secretKey: GEMINI_API_KEY\n"), &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got := m.Spec.GetSecretKey(); got.GetName() != "GEMINI_API_KEY" || got.GetKey() != "GEMINI_API_KEY" {
			t.Errorf("unexpected secretKey: %+v", got)
		}
	})
}

func TestModel_RoundTrip(t *testing.T) {
	want := &v1alpha1.Model{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindModel,
		Metadata:   &v1alpha1.ObjectMeta{Name: "m", Atespace: "default"},
		Spec: &v1alpha1.ModelSpec{
			Provider:  "google",
			Model:     "gemini-3.8-flash",
			SecretKey: &v1alpha1.SecretKeyRef{Name: "gemini-api-secret", Key: "GEMINI_API_KEY"},
			Parameters: mustStruct(t, map[string]any{
				"temperature":       0.2,
				"maxOutputTokens":   4096,
				"systemInstruction": "be brief",
				"stopSequences":     []any{"END"},
			}),
		},
	}
	out, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.Model
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !proto.Equal(want, &got) {
		t.Errorf("model round trip changed:\n%s", out)
	}
	for _, want := range []string{"temperature: 0.2", "maxOutputTokens: 4096", "- END"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("expected %q in parameters output:\n%s", want, out)
		}
	}
}

func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTaskSpec_WorkspacePath(t *testing.T) {
	tests := []struct {
		name string
		spec *v1alpha1.TaskSpec
		want string
	}{
		{name: "nil spec", want: v1alpha1.DefaultWorkspacePath},
		{name: "no workspace", spec: &v1alpha1.TaskSpec{}, want: v1alpha1.DefaultWorkspacePath},
		{name: "default path", spec: &v1alpha1.TaskSpec{Workspace: &v1alpha1.WorkspaceRef{Name: "one"}}, want: v1alpha1.DefaultWorkspacePath},
		{name: "explicit path", spec: &v1alpha1.TaskSpec{Workspace: &v1alpha1.WorkspaceRef{Name: "one", Path: "/opt/code"}}, want: "/opt/code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.spec.WorkspacePath(); got != tt.want {
				t.Errorf("WorkspacePath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTask_ResourcesRequestsRejected_YAML(t *testing.T) {
	var task v1alpha1.Task
	if err := yaml.Unmarshal([]byte("apiVersion: ax.io/v1alpha1\nkind: Task\nmetadata:\n  name: t\nspec:\n  profile:\n    resources:\n      requests:\n        cpu: 500m\n"), &task); err == nil {
		t.Fatal("expected unknown field error for removed spec.profile.resources.requests")
	}
}

const configTaskYAML = `
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: swe-bench-shard-07
spec:
  profile:
    image: us-docker.pkg.dev/acme/evals/harness:2026.10
  commands: ["python3", "-m", "harness.run"]
  config:
    suite: swe_bench_verified
    shard: { index: 7, total: 32 }
    models:
      - provider: google
        model: gemini-3.8-flash
      - provider: google
        model: gemini-3.8-pro
    limits:
      per_case_timeout: 15m
      max_cost_usd: 25.5
    report:
      bucket: gs://acme-evals/results/
      dry_run: true
      since: "2026-10-01T00:00:00Z"
      version: "1"
      owner: null
`

func TestTask_Config_YAML(t *testing.T) {
	var task v1alpha1.Task
	if err := yaml.Unmarshal([]byte(configTaskYAML), &task); err != nil {
		t.Fatal(err)
	}
	got := task.GetSpec().GetConfig().AsMap()
	want := map[string]any{
		"suite": "swe_bench_verified",
		"shard": map[string]any{"index": 7.0, "total": 32.0},
		"models": []any{
			map[string]any{"provider": "google", "model": "gemini-3.8-flash"},
			map[string]any{"provider": "google", "model": "gemini-3.8-pro"},
		},
		"limits": map[string]any{"per_case_timeout": "15m", "max_cost_usd": 25.5},
		"report": map[string]any{
			"bucket":  "gs://acme-evals/results/",
			"dry_run": true,
			"since":   "2026-10-01T00:00:00Z",
			"version": "1",
			"owner":   nil,
		},
	}
	if !proto.Equal(task.GetSpec().GetConfig(), mustStruct(t, want)) {
		t.Fatalf("config = %v, want %v", got, want)
	}

	// The config survives the YAML round trip the controller performs when it
	// builds AX_TASK_YAML, and runners decoding it leniently see it unchanged.
	out, err := yaml.Marshal(&task)
	if err != nil {
		t.Fatal(err)
	}
	var strict v1alpha1.Task
	if err := yaml.Unmarshal(out, &strict); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !proto.Equal(&task, &strict) {
		t.Errorf("yaml round trip changed the task\n%s", out)
	}
	var node yaml.Node
	if err := yaml.Unmarshal(out, &node); err != nil {
		t.Fatal(err)
	}
	var lenient v1alpha1.Task
	if err := v1alpha1.UnmarshalYAMLLenient(&node, &lenient); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&task, &lenient) {
		t.Errorf("lenient decoding changed the task\n%s", out)
	}
}

func TestTask_Config_MustBeObject(t *testing.T) {
	for _, config := range []string{"[1, 2]", "hello", "3"} {
		var task v1alpha1.Task
		err := yaml.Unmarshal([]byte("kind: Task\nspec:\n  config: "+config+"\n"), &task)
		if err == nil {
			t.Errorf("config %s: expected an error, got none", config)
		}
	}
}

func TestTask_Workspace_YAML(t *testing.T) {
	taskYAML := `
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: single
spec:
  workspace:
    name: code
    path: /opt/code
`
	var task v1alpha1.Task
	if err := yaml.Unmarshal([]byte(taskYAML), &task); err != nil {
		t.Fatalf("unmarshaling task: %v", err)
	}
	ref := task.Spec.GetWorkspace()
	if ref == nil || ref.Name != "code" || ref.Path != "/opt/code" {
		t.Fatalf("unexpected workspace binding: %v", ref)
	}
	out, err := yaml.Marshal(&task)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "workspace:") || strings.Contains(string(out), "workspaces:") {
		t.Errorf("expected a singular workspace mapping in output:\n%s", out)
	}
	var back v1alpha1.Task
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if !proto.Equal(&task, &back) {
		t.Errorf("round trip changed the task:\n%s", out)
	}

	// The earlier spec.workspaces list is no longer part of the schema, so
	// manifests still using it are rejected like any unknown field.
	listYAML := `
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: multi
spec:
  workspaces:
    - name: code
`
	var rejected v1alpha1.Task
	if err := yaml.Unmarshal([]byte(listYAML), &rejected); err == nil {
		t.Error("expected spec.workspaces list to be rejected")
	}
}

func TestWorkspace_Files_YAML(t *testing.T) {
	wsYAML := `
apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: files-demo
spec:
  setup:
    files:
      - path: AGENTS.md
        content: "# Agent Guidelines\nFollow best practices."
      - path: README.md
        content: "# Demo Workspace\nWelcome!"
`
	var ws v1alpha1.Workspace
	if err := yaml.Unmarshal([]byte(wsYAML), &ws); err != nil {
		t.Fatalf("unmarshaling workspace: %v", err)
	}
	files := ws.GetSpec().GetSetup().GetFiles()
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}
	if files[0].GetPath() != "AGENTS.md" || files[0].GetContent() != "# Agent Guidelines\nFollow best practices." {
		t.Errorf("unexpected file 0: %+v", files[0])
	}
	if files[1].GetPath() != "README.md" {
		t.Errorf("unexpected file 1: %+v", files[1])
	}

	out, err := yaml.Marshal(&ws)
	if err != nil {
		t.Fatal(err)
	}

	var back v1alpha1.Workspace
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if !proto.Equal(&ws, &back) {
		t.Errorf("round trip changed workspace:\n%s", out)
	}
}

func TestUnmarshalYAMLLenient_IgnoresUnknownFields(t *testing.T) {
	doc := "metadata:\n  name: t\n  atespace: default\nspec:\n  profile:\n    image: img\n  fieldFromTheFuture: 1\n"
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
		t.Fatal(err)
	}

	var strict v1alpha1.Task
	if err := node.Decode(&strict); err == nil {
		t.Fatal("strict decoding should reject an unknown field")
	}

	var lenient v1alpha1.Task
	if err := v1alpha1.UnmarshalYAMLLenient(&node, &lenient); err != nil {
		t.Fatalf("lenient decoding failed: %v", err)
	}
	if lenient.GetSpec().GetProfile().GetImage() != "img" {
		t.Errorf("profile.image = %q, want img", lenient.GetSpec().GetProfile().GetImage())
	}
}

func TestUnmarshalYAMLLenient_NormalizesWorkspace(t *testing.T) {
	doc := "metadata:\n  name: ws\nspec:\n  fieldFromTheFuture: true\n  mcp:\n  - name: srv\n"
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
		t.Fatal(err)
	}
	var ws v1alpha1.Workspace
	if err := v1alpha1.UnmarshalYAMLLenient(&node, &ws); err != nil {
		t.Fatalf("lenient decoding failed: %v", err)
	}
	if got := ws.GetSpec().GetMcp().GetServers(); len(got) != 1 || got[0].GetName() != "srv" {
		t.Errorf("mcp servers = %v, want one named srv", got)
	}
}

func TestGateway_RoundTrip(t *testing.T) {
	gwYAML := `
apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: review-bot-gw
  atespace: default
spec:
  egress:
    - https:
        hostnames: ["api.anthropic.com"]
        effects:
          replaceHeaders:
            - header: x-api-key
              credentialUri: "ate-secret://k8s.io/default/default/anthropic-creds/api-key"
    - https:
        hostnames: ["api.github.com"]
        effects:
          replaceHeaders:
            - header: Authorization
              prefix: "Bearer "
              actorJwt:
                audiences: ["https://api.github.com"]
                expirationSeconds: 300
    - http:
        hostnames: ["mirror.example.com"]
        ports:
          numbers: [80, 8080]
    - tlsPassthrough:
        hostnames: ["db.example.com"]
        ports:
          all: {}
`
	var gw v1alpha1.Gateway
	if err := yaml.Unmarshal([]byte(gwYAML), &gw); err != nil {
		t.Fatalf("unmarshaling gateway: %v", err)
	}
	egress := gw.GetSpec().GetEgress()
	if len(egress) != 4 {
		t.Fatalf("expected 4 egress rules, got %d", len(egress))
	}
	if got := egress[0].GetHttps().GetEffects().GetReplaceHeaders(); len(got) != 1 || got[0].GetHeader() != "x-api-key" || got[0].GetCredentialUri() != "ate-secret://k8s.io/default/default/anthropic-creds/api-key" {
		t.Errorf("unexpected rule 0: %+v", egress[0])
	}
	if got := egress[1].GetHttps().GetEffects().GetReplaceHeaders(); len(got) != 1 || got[0].GetPrefix() != "Bearer " || got[0].GetActorJwt().GetExpirationSeconds() != 300 {
		t.Errorf("unexpected rule 1: %+v", egress[1])
	}
	if got := egress[2].GetHttp().GetPorts().GetNumbers(); len(got) != 2 || got[1] != 8080 {
		t.Errorf("unexpected rule 2: %+v", egress[2])
	}
	if egress[3].GetTlsPassthrough().GetPorts().GetAll() == nil {
		t.Errorf("unexpected rule 3: %+v", egress[3])
	}

	out, err := yaml.Marshal(&gw)
	if err != nil {
		t.Fatal(err)
	}
	var again v1alpha1.Gateway
	if err := yaml.Unmarshal(out, &again); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&gw, &again) {
		t.Errorf("gateway round trip changed:\n%s", out)
	}
}

func TestAgent_RoundTrip(t *testing.T) {
	agentYAML := `
apiVersion: ax.io/v1alpha1
kind: Agent
metadata:
  name: review-bot
  atespace: default
spec:
  displayName: Review Bot
  description: Reviews pull requests.
  workspace:
    name: repo
  goal:
    text: Review open pull requests.
  model:
    provider: google
    model: gemini-3.8-flash
    secretKey:
      name: gemini-api-secret
      key: GEMINI_API_KEY
    parameters:
      temperature: 0.2
  gateway:
    name: review-bot-gw
`
	var a v1alpha1.Agent
	if err := yaml.Unmarshal([]byte(agentYAML), &a); err != nil {
		t.Fatalf("unmarshaling agent: %v", err)
	}
	spec := a.GetSpec()
	if spec.GetDisplayName() != "Review Bot" || spec.GetWorkspace().GetName() != "repo" || spec.GetModel().GetModel() != "gemini-3.8-flash" || spec.GetModel().GetSecretKey().GetKey() != "GEMINI_API_KEY" || spec.GetModel().GetParameters().AsMap()["temperature"] != 0.2 || spec.GetGateway().GetName() != "review-bot-gw" || spec.GetGoal().GetText() != "Review open pull requests." {
		t.Errorf("unexpected spec: %v", spec)
	}
	if spec.Replicas != nil || spec.ReplicaCount() != v1alpha1.DefaultAgentReplicas {
		t.Errorf("unset replicas: got %v (count %d), want nil (count %d)", spec.Replicas, spec.ReplicaCount(), v1alpha1.DefaultAgentReplicas)
	}

	out, err := yaml.Marshal(&a)
	if err != nil {
		t.Fatalf("marshaling agent: %v", err)
	}
	var back v1alpha1.Agent
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("unmarshaling marshaled agent: %v", err)
	}
	if !proto.Equal(&a, &back) {
		t.Errorf("round trip changed the agent:\n got %v\nwant %v", &back, &a)
	}

	// An explicit 0 survives the round trip and is not the default.
	back.Spec.Replicas = proto.Int32(0)
	out, err = yaml.Marshal(&back)
	if err != nil {
		t.Fatalf("marshaling agent: %v", err)
	}
	if !strings.Contains(string(out), "replicas: 0") {
		t.Errorf("marshaled agent lacks replicas: 0:\n%s", out)
	}
	var zero v1alpha1.Agent
	if err := yaml.Unmarshal(out, &zero); err != nil {
		t.Fatalf("unmarshaling agent: %v", err)
	}
	if zero.GetSpec().ReplicaCount() != 0 {
		t.Errorf("ReplicaCount() = %d, want 0", zero.GetSpec().ReplicaCount())
	}
}
