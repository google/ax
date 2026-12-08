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

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultAtespace = "default"

	// sampleRepo is a bare Git repository baked into the E2E runner image
	// (see test/e2e/Dockerfile.runner.e2e). Tag v1.0.0 contains
	// app.py printing "hello from git repo v1".
	sampleRepo = "file:///opt/ax-e2e-sample-repo.git"

	// probeURL is the in-sandbox address of the ax-runner probe server.
	probeURL = "http://127.0.0.1:80"

	// metadataURL is the in-sandbox address of the ax-runner metadata server.
	metadataURL = "http://127.0.0.1:8099"
)

// TestE2E_CLIVersionAndAutoTunnel verifies `ax version` and that, without
// --server, the CLI automatically opens a port-forward tunnel to ax-server
// that `ax ctx` reports as healthy and `ax tunnel stop` tears down.
func TestE2E_CLIVersionAndAutoTunnel(t *testing.T) {
	assertContains(t, "'ax version'", env.mustRunAX(t, "", "version"), "ax version")

	// Without --server, ax should auto-create a port-forward tunnel to
	// ax-server using the kube context. Use a dedicated AX_HOME so the tunnel
	// state is isolated from the rest of the suite.
	axHome := t.TempDir()
	runTunneled := func(args ...string) string {
		t.Helper()
		cmd, cancel := env.axCommand(axHome, append([]string{"--context", env.KubeContext, "-n", env.AXSystemNamespace}, args...)...)
		defer cancel()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ax %s failed: %v\nOutput:\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		cmd, cancel := env.axCommand(axHome, "tunnel", "stop", env.KubeContext)
		defer cancel()
		_ = cmd.Run()
	})

	runTunneled("get", "tasks")

	listOut := runTunneled("ctx")
	assertContains(t, "'ax ctx'", strings.ToLower(listOut), strings.ToLower(env.KubeContext), "healthy")

	runTunneled("tunnel", "stop", env.KubeContext)
	afterStop := runTunneled("ctx")
	assertContains(t, "'ax ctx' after stop", strings.ToLower(afterStop), strings.ToLower(env.KubeContext))
	if strings.Contains(strings.ToLower(afterStop), "healthy") || strings.Contains(afterStop, "127.0.0.1:") {
		t.Fatalf("'ax ctx' after stop still reports an active tunnel:\n%s", afterStop)
	}
}

const workspaceCRUDManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Name}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    git:
    - name: origin
      repo: {{.Repo}}
      ref: v1.0.0
    files:
    - path: config/settings.json
      content: '{"env":"{{.Env}}"}'
    skills:
      path: /workspace/.agents/skills
  mcp:
    servers:
    - name: local-mcp
      endpoint: http://localhost:9000
`

// TestE2E_WorkspaceCRUD verifies the Workspace lifecycle through the CLI:
// `ax apply` creates the Workspace, returns unchanged on identical re-apply,
// rejects spec mutations as immutable, surfaces the spec in `ax get` and
// `ax describe`, and removes it via `ax delete`.
func TestE2E_WorkspaceCRUD(t *testing.T) {
	ns := defaultAtespace
	name := uniqueName("ws-crud")
	env.deleteOnCleanup(t, ns, "workspace", name)

	manifest := func(envValue string) string {
		return renderYAML(t, workspaceCRUDManifest, map[string]string{
			"Name": name, "Atespace": ns, "Repo": sampleRepo, "Env": envValue,
		})
	}
	ref := "workspace.ax.io/" + name

	assertContains(t, "first apply", env.apply(t, ns, manifest("e2e-v1")), ref+" created")
	assertContains(t, "identical re-apply", env.apply(t, ns, manifest("e2e-v1")), ref+" unchanged")

	out, err := env.runAX(ns, "apply", "-f", writeManifest(t, manifest("e2e-v2")))
	if err == nil {
		t.Fatalf("expected modifying an existing workspace to fail as immutable, got:\n%s", out)
	}
	assertContains(t, "modified apply", out, "already exists and is immutable")

	assertContains(t, "'ax get workspaces'", env.mustRunAX(t, ns, "get", "workspaces"), name)
	assertContains(t, "'ax get workspace'", env.mustRunAX(t, ns, "get", "workspace", name),
		"e2e-v1", "local-mcp", "config/settings.json")
	assertContains(t, "'ax describe workspace'", env.mustRunAX(t, ns, "describe", "workspace", name),
		"local-mcp", ".agents/skills", "v1.0.0")

	assertContains(t, "'ax delete workspace'", env.mustRunAX(t, ns, "delete", "workspace", name), "deleted")
	_, err = env.AXClient.GetWorkspace(t.Context(), &v1alpha1.GetWorkspaceRequest{Name: name, Atespace: ns})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetWorkspace after delete: got %v, want NotFound", err)
	}
}

const modelCRUDManifest = `apiVersion: ax.io/v1alpha1
kind: Model
metadata:
  name: {{.Name}}
  atespace: {{.Atespace}}
spec:
  provider: google
  model: {{.Model}}
  secretKey:
    name: gemini-secret
    key: api-key
`

// TestE2E_ModelCRUD verifies the same apply / get / describe / delete
// lifecycle as TestE2E_WorkspaceCRUD for a Model.
func TestE2E_ModelCRUD(t *testing.T) {
	ns := defaultAtespace
	name := uniqueName("model-crud")
	env.deleteOnCleanup(t, ns, "model", name)

	manifest := func(model string) string {
		return renderYAML(t, modelCRUDManifest, map[string]string{"Name": name, "Atespace": ns, "Model": model})
	}
	ref := "model.ax.io/" + name

	assertContains(t, "first apply", env.apply(t, ns, manifest("gemini-2.5-pro")), ref+" created")
	assertContains(t, "identical re-apply", env.apply(t, ns, manifest("gemini-2.5-pro")), ref+" unchanged")
	assertContains(t, "modified apply", env.apply(t, ns, manifest("gemini-2.5-flash")), ref+" configured")

	assertContains(t, "'ax get models'", env.mustRunAX(t, ns, "get", "models"), name, "gemini-2.5-flash")
	assertContains(t, "'ax get model'", env.mustRunAX(t, ns, "get", "model", name), "gemini-2.5-flash")
	assertContains(t, "'ax describe model'", env.mustRunAX(t, ns, "describe", "model", name), "gemini-secret")

	env.mustRunAX(t, ns, "delete", "model", name)
	_, err := env.AXClient.GetModel(t.Context(), &v1alpha1.GetModelRequest{Name: name, Atespace: ns})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetModel after delete: got %v, want NotFound", err)
	}
}

const debugTaskManifest = `apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Name}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: {{.Debug}}
`

// taskManifest renders a minimal Task with no workspaces.
func taskManifest(t *testing.T, atespace, name string, debug bool) string {
	return renderYAML(t, debugTaskManifest, map[string]any{"Name": name, "Atespace": atespace, "Debug": debug})
}

const gatewayCRUDManifest = `apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: {{.Name}}
  atespace: {{.Atespace}}
spec:
  egress:
  - https:
      hostnames:
      - {{.Host}}
`

// TestE2E_GatewayCRUD verifies the same apply / get / describe / delete
// lifecycle as TestE2E_WorkspaceCRUD for a Gateway.
func TestE2E_GatewayCRUD(t *testing.T) {
	ns := defaultAtespace
	name := uniqueName("gw-crud")
	env.deleteOnCleanup(t, ns, "gateway", name)

	manifest := func(host string) string {
		return renderYAML(t, gatewayCRUDManifest, map[string]string{"Name": name, "Atespace": ns, "Host": host})
	}
	ref := "gateway.ax.io/" + name

	assertContains(t, "first apply", env.apply(t, ns, manifest("a.example.com")), ref+" created")
	assertContains(t, "identical re-apply", env.apply(t, ns, manifest("a.example.com")), ref+" unchanged")
	assertContains(t, "modified apply", env.apply(t, ns, manifest("b.example.com")), ref+" configured")

	assertContains(t, "'ax get gateways'", env.mustRunAX(t, ns, "get", "gateways"), name)
	assertContains(t, "'ax get gateway'", env.mustRunAX(t, ns, "get", "gateway", name), "b.example.com")
	assertContains(t, "'ax describe gateway'", env.mustRunAX(t, ns, "describe", "gateway", name), "https: b.example.com")

	env.mustRunAX(t, ns, "delete", "gateway", name)
	_, err := env.AXClient.GetGateway(t.Context(), &v1alpha1.GetGatewayRequest{Name: name, Atespace: ns})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetGateway after delete: got %v, want NotFound", err)
	}
}

// TestE2E_TaskLifecycleAndSubstrateSync verifies that a Task and its Substrate
// resources stay in sync across its lifecycle:
//   - A new Task starts Suspended and is immutable.
//   - Substrate has a suspended Actor backed by a shared Profile ActorTemplate
//     (ax-<hash>) with the /readyz:80 wakeup probe and a snapshot config.
//   - Resuming moves the Task to Running with WorkspaceReady and Ready
//     conditions, on the worker Substrate reports.
//   - Deleting the Task removes the Actor while preserving the shared template.
func TestE2E_TaskLifecycleAndSubstrateSync(t *testing.T) {
	ctx := t.Context()
	ns := defaultAtespace
	name := uniqueName("task-life")
	env.deleteOnCleanup(t, ns, "task", name)

	manifest := taskManifest(t, ns, name, true)

	// 1. A new task is created Suspended, backed by an Actor of the same name.
	assertContains(t, "'ax apply'", env.apply(t, ns, manifest), "task.ax.io/"+name+" created")
	task := env.getTask(t, ns, name)
	assertState(t, task, v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	if got := task.GetStatus().GetActor(); got != name {
		t.Fatalf("task actor = %q, want %q", got, name)
	}

	// 2. Tasks are immutable: both CreateTask and `ax apply` reject a duplicate.
	// The spec must pass validation so the server reaches the existence check.
	_, err := env.AXClient.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: name, Atespace: ns},
		Spec:     &v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{Image: os.Getenv("AX_E2E_TASK_IMAGE")}},
	}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("duplicate CreateTask: got %v, want FailedPrecondition", err)
	}
	out, err := env.runAX(ns, "apply", "-f", writeManifest(t, manifest))
	if err == nil {
		t.Fatalf("expected re-applying an existing task to fail, got:\n%s", out)
	}
	assertContains(t, "duplicate 'ax apply'", out, "already exists and is immutable")

	// 3. Substrate has a suspended Actor using a shared Profile ActorTemplate.
	actor := env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
	actorUID := actor.GetMetadata().GetUid()
	if got := task.GetStatus().GetActorUid(); actorUID == "" || got != actorUID {
		t.Fatalf("task actorUid = %q, want Substrate actor UID %q", got, actorUID)
	}
	assertContains(t, "'ax describe task'", env.mustRunAX(t, ns, "describe", "task", name),
		"Actor UID:    "+actorUID+"\n")
	tmplName := actor.GetActorTemplate().GetName()
	if !strings.HasPrefix(tmplName, "ax-") {
		t.Fatalf("actor template = %q, want prefix %q", tmplName, "ax-")
	}
	tmpl, err := env.SubstrateClient.GetActorTemplate(ctx, ns, tmplName)
	if err != nil {
		t.Fatalf("Substrate GetActorTemplate(%s/%s): %v", ns, tmplName, err)
	}
	if containers := tmpl.GetContainers(); len(containers) != 1 {
		t.Fatalf("actor template has %d containers, want 1", len(containers))
	}
	if probe := tmpl.GetContainers()[0].GetWakeupProbe().GetHttpGet(); probe.GetPath() != "/readyz" || probe.GetPort() != 80 {
		t.Fatalf("unexpected WakeupProbe: %+v", tmpl.GetContainers()[0].GetWakeupProbe())
	}
	// Verify that the ActorTemplate has a SnapshotConfig set with ROOTFS fidelity.
	if sc := tmpl.GetSnapshotConfig(); sc == nil || sc.GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS {
		t.Fatalf("unexpected SnapshotConfig: %+v", sc)
	}

	// 4. Resuming moves the task to Running on a worker reported by Substrate.
	assertContains(t, "'ax resume task'", env.mustRunAX(t, ns, "resume", "task", name), "resumed")
	task = env.getTask(t, ns, name)
	assertState(t, task, v1alpha1.TaskState_TASK_STATE_RUNNING)
	assertCondition(t, task, "WorkspaceReady", "True", v1alpha1.ReasonSetupComplete)
	assertCondition(t, task, "Ready", "True", v1alpha1.ReasonTaskRunning)
	actor = env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)
	if ips := actor.GetStatus().GetWorkerAssignment().GetWorkerPodIps(); len(ips) == 0 || ips[0] == "" {
		t.Fatalf("Substrate WorkerPodIps = %v, want non-empty", ips)
	}

	// 5. Deleting the task removes the AX task and the Actor while preserving the shared ax-* ActorTemplate.
	assertContains(t, "'ax delete task'", env.mustRunAX(t, ns, "delete", "task", name), "deleted")
	if _, err := env.AXClient.GetTask(ctx, &v1alpha1.GetTaskRequest{Name: name, Atespace: ns}); status.Code(err) != codes.NotFound {
		t.Fatalf("AX GetTask after delete: got %v, want NotFound", err)
	}
	if _, err := env.SubstrateClient.GetActor(ctx, ns, name); status.Code(err) != codes.NotFound {
		t.Fatalf("Substrate GetActor after delete: got %v, want NotFound", err)
	}
	if _, err := env.SubstrateClient.GetActorTemplate(ctx, ns, tmplName); err != nil {
		t.Fatalf("Substrate GetActorTemplate(%s) after delete: got %v, want shared template preserved", tmplName, err)
	}
}

const metadataManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    files:
    - path: hello.txt
      content: "hello from workspace"
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  workspace:
    name: {{.Workspace}}
    path: /workspace
  env:
  - name: CUSTOM_E2E_VAR
    value: "custom-val-123"
  commands:
  - sh
  - -c
  - "echo cmd-ran-ok > /workspace/cmd-ran.txt && exec sleep 300"
`

// TestE2E_MetadataServerAndGuestExec verifies the guest environment of a
// running task: `ax ssh` sees spec.env, AX_METADATA_URL, and workspace files;
// spec.command runs; the in-sandbox metadata server serves health and
// task/workspace metadata; guest exit codes propagate; and `ax ssh` is
// rejected when spec.debug is false.
func TestE2E_MetadataServerAndGuestExec(t *testing.T) {
	ns := defaultAtespace
	ws := uniqueName("ws-meta")
	task := uniqueName("task-meta")
	env.deleteOnCleanup(t, ns, "workspace", ws)
	env.deleteOnCleanup(t, ns, "task", task)

	env.apply(t, ns, renderYAML(t, metadataManifest, map[string]string{"Workspace": ws, "Task": task, "Atespace": ns}))
	env.mustRunAX(t, ns, "resume", "task", task)

	// 1. `ax ssh` sees spec.env, the metadata URL, and workspace files.
	out := env.ssh(t, ns, task, "echo ENV=$CUSTOM_E2E_VAR META=$AX_METADATA_URL FILE=$(cat /workspace/hello.txt)")
	assertContains(t, "'ax ssh' output", out,
		"ENV=custom-val-123", "META="+metadataURL, "FILE=hello from workspace")

	// spec.command runs in the background after setup; wait for its output.
	err := poll(10*time.Second, 250*time.Millisecond, func() error {
		out, err := env.runAX(ns, "ssh", task, "--", "cat", "/workspace/cmd-ran.txt")
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if got := strings.TrimSpace(out); got != "cmd-ran-ok" {
			return fmt.Errorf("cmd-ran.txt = %q", got)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("spec.command did not write /workspace/cmd-ran.txt: %v", err)
	}

	// 2. The in-sandbox probe server serves health/readiness on port 80, and
	// the loopback metadata server serves task/workspace metadata at AX_METADATA_URL.
	curl := func(url string) string {
		t.Helper()
		return env.mustRunAX(t, ns, "ssh", task, "--", "curl", "-sf", url)
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if got := strings.TrimSpace(curl(probeURL + path)); got != "ok" {
			t.Fatalf("GET %s = %q, want \"ok\"", path, got)
		}
	}
	assertContains(t, "task metadata", curl(metadataURL+"/metadata/v1alpha1/ax/task"), task, "custom-val-123")
	assertContains(t, "workspace metadata", curl(metadataURL+"/metadata/v1alpha1/ax/workspace"), ws, "hello from workspace")

	// 3. `ax ssh` propagates a non-zero guest exit code.
	if _, err := env.runAX(ns, "ssh", task, "--", "sh", "-c", "exit 17"); err == nil {
		t.Fatal("expected 'ax ssh' to fail when the guest command exits 17")
	}

	// 4. `ax ssh` is rejected for tasks without spec.debug.
	noDebug := uniqueName("task-nodebug")
	env.deleteOnCleanup(t, ns, "task", noDebug)
	env.apply(t, ns, taskManifest(t, ns, noDebug, false))
	env.mustRunAX(t, ns, "resume", "task", noDebug)
	out, err = env.runAX(ns, "ssh", noDebug, "--", "echo", "should-fail")
	if err == nil {
		t.Fatalf("expected 'ax ssh' to fail when debug=false, got:\n%s", out)
	}
	if !strings.Contains(out, "spec.debug: true") && !strings.Contains(out, "debugging is not enabled") {
		t.Fatalf("expected debug-disabled error, got:\n%s", out)
	}
}

const workspaceSetupManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.GitWorkspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    git:
    - name: sample
      dir: "."
      repo: {{.Repo}}
      ref: v1.0.0
    files:
    - path: overlay/config.yaml
      content: "mode: git-plus-overlay"
    skills:
      path: /workspace/primary/.agents/skills
    commands:
    - "echo setup-cmd-ok > setup-cmd.txt"
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  workspace:
    name: {{.GitWorkspace}}
    path: /workspace/primary
`

// TestE2E_WorkspaceSetup_FilesAndGit verifies workspace setup for a task:
// custom mount path (/workspace/primary), working directory set to the mount
// path, spec.git checkout at a tag, overlay spec.files, spec.skills.path, and
// the .ax/initialized maiden-run marker in the workspace.
func TestE2E_WorkspaceSetup_FilesAndGit(t *testing.T) {
	ns := defaultAtespace
	wsGit := uniqueName("ws-git")
	task := uniqueName("task-ws")
	env.deleteOnCleanup(t, ns, "workspace", wsGit)
	env.deleteOnCleanup(t, ns, "task", task)

	env.apply(t, ns, renderYAML(t, workspaceSetupManifest, map[string]string{
		"GitWorkspace": wsGit, "Task": task, "Atespace": ns, "Repo": sampleRepo,
	}))
	env.mustRunAX(t, ns, "resume", "task", task)

	// - The working directory is the workspace's mount path.
	// - The workspace has the repo checked out at v1.0.0, the overlay file, and
	//   the skills directory.
	// - A maiden-run marker is written for the workspace mount path.
	out := env.ssh(t, ns, task, `set -e
pwd
cat /workspace/primary/app.py
cat /workspace/primary/overlay/config.yaml
cat /workspace/primary/setup-cmd.txt
test -d /workspace/primary/.agents/skills && echo SKILLS_DIR_OK
test -f /workspace/primary/.git/.ax/initialized && echo MARKERS_OK
`)
	assertContains(t, "workspace setup check", out,
		"/workspace/primary",
		"hello from git repo v1",
		"mode: git-plus-overlay",
		"setup-cmd-ok",
		"SKILLS_DIR_OK",
		"MARKERS_OK",
	)
}

const persistenceManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    files:
    - path: seed.txt
      content: "initial-seed"
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  workspace:
    name: {{.Workspace}}
    path: /workspace
`

// TestE2E_TaskSuspendAndResumePersistence verifies that suspend/resume with
// VOLUMES-fidelity snapshots preserves the durable /workspace volume while
// the rootfs (/tmp) is reset.
func TestE2E_TaskSuspendAndResumePersistence(t *testing.T) {
	ns := defaultAtespace
	ws := uniqueName("ws-persist")
	task := uniqueName("task-persist")
	env.deleteOnCleanup(t, ns, "workspace", ws)
	env.deleteOnCleanup(t, ns, "task", task)

	env.apply(t, ns, renderYAML(t, persistenceManifest, map[string]string{"Workspace": ws, "Task": task, "Atespace": ns}))
	env.mustRunAX(t, ns, "resume", "task", task)

	// 1. Write to the durable /workspace volume and to the ephemeral rootfs.
	env.ssh(t, ns, task, "echo durable-data-42 > /workspace/durable.txt && echo ephemeral-tmp > /tmp/ephemeral.txt")

	// 2. Suspend: the task and its Actor are suspended and the worker released.
	assertContains(t, "'ax suspend task'", env.mustRunAX(t, ns, "suspend", "task", task), "suspended")
	got := env.getTask(t, ns, task)
	assertState(t, got, v1alpha1.TaskState_TASK_STATE_SUSPENDED)
	assertCondition(t, got, "Ready", "False", v1alpha1.ReasonSuspended)
	actor := env.getActor(t, ns, task, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
	if len(actor.GetStatus().GetSnapshots()) == 0 && len(actor.GetStatus().ProtoReflect().GetUnknown()) == 0 {
		t.Fatal("expected non-empty Snapshots on suspended actor")
	}

	// 3. Resume: VOLUMES-fidelity snapshots restore /workspace but cold-boot the rootfs.
	env.mustRunAX(t, ns, "resume", "task", task)
	out := env.ssh(t, ns, task,
		"echo DURABLE=$(cat /workspace/durable.txt); if [ -f /tmp/ephemeral.txt ]; then echo TMP_EXISTS; else echo TMP_GONE; fi")
	assertContains(t, "post-resume check", out, "DURABLE=durable-data-42", "TMP_GONE")
}

// TestE2E_DescribeAndAtespaceIsolation verifies that a task in a custom
// atespace is invisible from the default atespace and that
// `ax describe task` reports the task once it is resumed.
func TestE2E_DescribeAndAtespaceIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	ns := uniqueName("team-e2e")
	task := uniqueName("task-describe")
	env.deleteOnCleanup(t, ns, "task", task)

	env.apply(t, ns, taskManifest(t, ns, task, true))

	// 1. The task is visible only in its own atespace.
	if _, err := env.AXClient.GetTask(ctx, &v1alpha1.GetTaskRequest{Name: task, Atespace: defaultAtespace}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetTask in %q atespace: got %v, want NotFound", defaultAtespace, err)
	}
	if out := env.mustRunAX(t, defaultAtespace, "get", "tasks"); strings.Contains(out, task) {
		t.Fatalf("task %s unexpectedly listed in %q atespace:\n%s", task, defaultAtespace, out)
	}
	assertContains(t, "'ax get tasks' in "+ns, env.mustRunAX(t, ns, "get", "tasks"), task)

	// 2. Resume the task.
	env.mustRunAX(t, ns, "resume", "task", task)

	// 3. `ax describe task` reflects the running task and its conditions.
	assertContains(t, "'ax describe task'", env.mustRunAX(t, ns, "describe", "task", task),
		task, ns, "Running", "WorkspaceReady", v1alpha1.ReasonTaskRunning)
}

const gatewayEgressManifest = `apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: {{.Gateway}}
  atespace: {{.Atespace}}
spec:
  egress:
  - https:
      # The task asks for the first name. Its DNS search path expands it to the second.
      hostnames:
      - ax-echo.{{.Namespace}}.svc
      - ax-echo.{{.Namespace}}.svc.cluster.local
      effects:
        replaceHeaders:
        - header: Authorization
          prefix: "Bearer "
          credentialUri: ate-secret://k8s.io/default/{{.Namespace}}/{{.Secret}}/token
        - header: X-Api-Key
          credentialUri: ate-secret://k8s.io/default/{{.Namespace}}/{{.UnlabeledSecret}}/token
  - http:
      # A NetworkPolicy keeps the egress gateway away from ax-server all the same.
      hostnames:
      - ax-server.{{.Namespace}}.svc.cluster.local
      ports:
        numbers: [8080]
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  gateway:
    name: {{.Gateway}}
`

const gatewayEgressWorkspaceManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    gateway:
      name: {{.Gateway}}
    commands:
    # A request can fail with 503 right after the setup starts.
    - "curl -sf -m 30 --retry 5 {{.URL}}"
`

// TestE2E_GatewayEgress verifies that a Gateway decides what a task can reach.
// The allowed host is an echo server, which answers with the request headers
// it received.
//   - The echo server receives the credential from a labeled Secret, not the
//     placeholder the task sent.
//   - A credential from an unlabeled Secret is refused.
//   - A host without a rule is unreachable.
//   - ax-server is unreachable even though a rule names it.
//   - A task without a Gateway reaches nothing.
//   - A workspace set up through the Gateway reaches the echo server.
//   - Editing the Gateway does not affect a task that already runs with it.
func TestE2E_GatewayEgress(t *testing.T) {
	ns := defaultAtespace
	gw := uniqueName("gw-egress")
	secret := uniqueName("gw-egress-token")
	unlabeled := uniqueName("gw-egress-plain")
	bound := uniqueName("task-egress")
	unbound := uniqueName("task-noegress")
	ws := uniqueName("ws-egress")
	env.deleteOnCleanup(t, ns, "gateway", gw)
	env.deleteOnCleanup(t, ns, "workspace", ws)
	env.deleteOnCleanup(t, ns, "task", bound)
	env.deleteOnCleanup(t, ns, "task", unbound)

	// Setup: two Secrets, only the first labeled for use by tasks; a task
	// bound to the Gateway; and a task without a Gateway.
	for _, args := range [][]string{
		{"create", "secret", "generic", secret, "--from-literal=token=e2e-token"},
		{"label", "secret", secret, "ax.io/credential=true"},
		{"create", "secret", "generic", unlabeled, "--from-literal=token=e2e-token"},
	} {
		if _, err := env.kubectl(append([]string{"-n", env.AXSystemNamespace}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = env.kubectl("-n", env.AXSystemNamespace, "delete", "secret", secret, unlabeled, "--ignore-not-found")
	})
	env.apply(t, ns, renderYAML(t, gatewayEgressManifest, map[string]string{
		"Gateway": gw, "Task": bound, "Atespace": ns,
		"Namespace": env.AXSystemNamespace, "Secret": secret, "UnlabeledSecret": unlabeled,
	}))
	env.apply(t, ns, taskManifest(t, ns, unbound, true))
	env.mustRunAX(t, ns, "resume", "task", bound)
	env.mustRunAX(t, ns, "resume", "task", unbound)

	echoHost := "ax-echo." + env.AXSystemNamespace + ".svc"
	echoURL := "https://" + echoHost + "/"
	// No rule names noRuleHost.
	noRuleHost := "ax-postgres." + env.AXSystemNamespace + ".svc.cluster.local"
	// received returns the request headers that the echo server received from
	// the bound task, which sends only the placeholder. A request can fail with
	// 503 right after a task starts, and until the egress gateway has
	// reconnected to the credential provider, which the setup restarts, so
	// received retries.
	received := func() string {
		t.Helper()
		var out string
		err := poll(2*time.Minute, 2*time.Second, func() error {
			var err error
			out, err = env.runAX(ns, "ssh", bound, "--", "sh", "-c", `curl -sf -m 30 -H "Authorization: Bearer placeholder" `+echoURL)
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("GET %s with the placeholder header: %v", echoURL, err)
		}
		return out
	}
	// get returns the HTTP status of a request from inside the task. When
	// there was no response, the status is 000 and curl's error follows it.
	get := func(task, curlArgs string) string {
		t.Helper()
		return strings.TrimSpace(env.ssh(t, ns, task, `curl -s -o /dev/null -m 30 -w '%{http_code} %{errormsg}' `+curlArgs+` || true`))
	}
	const unresolved = "000 Could not resolve host: "

	// 1. The echo server receives the credential, not the placeholder.
	headers := received()
	assertContains(t, "request received by the echo server", headers, "Bearer e2e-token")
	if strings.Contains(headers, "placeholder") {
		t.Fatalf("the echo server received the placeholder:\n%s", headers)
	}

	// 2. A credential from the unlabeled Secret is refused.
	if got := get(bound, `-H "X-Api-Key: placeholder" `+echoURL); got != "403" {
		t.Fatalf("GET %s with a credential from an unlabeled Secret = %q, want 403", echoURL, got)
	}

	// 3. A host without a rule is not resolved.
	if got, want := get(bound, "http://"+noRuleHost+"/"), unresolved+noRuleHost; got != want {
		t.Fatalf("GET http://%s/ = %q, want %q", noRuleHost, got, want)
	}

	// 4. ax-server is unreachable although a rule names it. It does not
	// authenticate its callers yet, so a NetworkPolicy keeps the egress
	// gateway away from it, and the egress gateway answers 503.
	axServerURL := "http://ax-server." + env.AXSystemNamespace + ".svc.cluster.local:8080/healthz"
	if got := get(bound, axServerURL); got != "503" {
		t.Fatalf("GET %s = %q, want 503", axServerURL, got)
	}

	// 5. A task without a Gateway resolves nothing.
	if got, want := get(unbound, echoURL), unresolved+echoHost; got != want {
		t.Fatalf("GET %s from a task without a gateway = %q, want %q", echoURL, got, want)
	}

	// 6. A workspace is set up through the Gateway. `ax apply` fails unless
	// its setup command reaches the echo server.
	env.apply(t, ns, renderYAML(t, gatewayEgressWorkspaceManifest, map[string]string{
		"Workspace": ws, "Gateway": gw, "Atespace": ns, "URL": echoURL,
	}))

	// 7. Editing the Gateway does not affect the task, across a suspend and
	// resume. The edited Gateway no longer allows the echo server.
	env.apply(t, ns, renderYAML(t, gatewayCRUDManifest, map[string]string{"Name": gw, "Atespace": ns, "Host": noRuleHost}))
	env.mustRunAX(t, ns, "suspend", "task", bound)
	env.mustRunAX(t, ns, "resume", "task", bound)
	assertContains(t, "request received after the gateway was edited", received(), "Bearer e2e-token")
}

const launcherDoneManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    {{- if .Repo }}
    git:
    - name: sample
      dir: "."
      repo: {{.Repo}}
      ref: v1.0.0
    {{- else }}
    files:
    - path: seed.txt
      content: "launcher-seed"
    {{- end }}
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  workspace:
    name: {{.Workspace}}
    path: {{.WorkspacePath}}
  sessionId: {{.Session}}
  goal:
    text: {{.Goal}}
`

// TestE2E_LauncherDoneAcrossSuspendResume verifies that an auto-launched task
// (spec.goal with no spec.commands) runs /usr/local/bin/ax-launcher as UID
// 1000, records <wsPath>/.ax/launcher-done after the launcher exits 0 even
// though ax-runner runs without CAP_DAC_OVERRIDE, restores UID 1000 ownership
// of .ax, and does not re-run the launcher when suspended and resumed.
func TestE2E_LauncherDoneAcrossSuspendResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wsPath string
		repo   string
	}{
		{name: "DefaultWorkspace", wsPath: "/workspace"},
		{name: "GitWorkspaceCustomPath", wsPath: "/workspace/primary", repo: sampleRepo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := defaultAtespace
			ws := uniqueName("ws-launcher")
			task := uniqueName("task-launcher")
			env.deleteOnCleanup(t, ns, "workspace", ws)
			env.deleteOnCleanup(t, ns, "task", task)

			const (
				goal    = "summarize-the-repo"
				session = "session-launcher-e2e"
			)
			env.apply(t, ns, renderYAML(t, launcherDoneManifest, map[string]string{
				"Workspace":     ws,
				"WorkspacePath": tc.wsPath,
				"Repo":          tc.repo,
				"Task":          task,
				"Atespace":      ns,
				"Goal":          goal,
				"Session":       session,
			}))
			env.mustRunAX(t, ns, "resume", "task", task)

			axDir := tc.wsPath + "/.ax"
			outputFile := axDir + "/output"
			doneFile := axDir + "/launcher-done"
			runsFile := axDir + "/e2e-launcher-runs"

			// 1. Wait for the launcher to run as UID 1000 and write $AX_OUTPUT_FILE.
			var output string
			if err := poll(30*time.Second, 250*time.Millisecond, func() error {
				out, err := env.runAX(ns, "ssh", task, "--", "cat", outputFile)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				if strings.TrimSpace(out) == "" {
					return fmt.Errorf("output file is still empty")
				}
				output = out
				return nil
			}); err != nil {
				t.Fatalf("launcher did not write %s: %v", outputFile, err)
			}
			assertContains(t, "launcher output", output, "uid=1000", "goal="+goal, "session="+session)

			// 2. Wait for ax-runner to record <wsPath>/.ax/launcher-done after
			// the launcher exits 0, and hand .ax back to UID 1000.
			if err := poll(15*time.Second, 250*time.Millisecond, func() error {
				out, err := env.runAX(ns, "ssh", task, "--", "test", "-s", doneFile)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}); err != nil {
				diag, _ := env.runAX(ns, "ssh", task, "--", "ls", "-la", tc.wsPath, axDir)
				t.Fatalf("ax-runner did not record %s: %v\n%s", doneFile, err, diag)
			}
			if owner := strings.TrimSpace(env.ssh(t, ns, task, "stat -c '%u:%g' "+axDir)); owner != "1000:1000" {
				t.Fatalf("owner of %s = %q, want 1000:1000", axDir, owner)
			}

			runsBefore := strings.Count(env.ssh(t, ns, task, "cat "+runsFile), "run")
			if runsBefore != 1 {
				t.Fatalf("launcher runs before suspend = %d, want 1", runsBefore)
			}

			// 3. Suspend and resume the task; the finished launcher must not run again.
			env.mustRunAX(t, ns, "suspend", "task", task)
			env.mustRunAX(t, ns, "resume", "task", task)

			// Give any erroneously restarted launcher time to execute before checking.
			time.Sleep(2 * time.Second)
			runsAfter := strings.Count(env.ssh(t, ns, task, "cat "+runsFile), "run")
			if runsAfter != 1 {
				t.Fatalf("launcher ran %d times across suspend/resume, want 1", runsAfter)
			}
			env.ssh(t, ns, task, "test -s "+doneFile)
		})
	}
}

const slowPushManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    commands:
    - 'echo run >> "$AX_WORKSPACE/setup-runs.txt"; if [ "$AX_WORKSPACE" = "/workspace/slow" ]; then sleep 15; fi; echo done > "$AX_WORKSPACE/ready.txt"'
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  workspace:
    name: {{.Workspace}}
    path: /workspace/slow
`

const failingSetupWorkspaceManifest = `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: {{.Workspace}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  setup:
    commands:
    - 'echo e2e-setup-boom >&2; exit 7'
`

const badCommandTaskManifest = `apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  commands: ["ax-no-such-command"]
`

// TestE2E_TaskPushEdgeCases verifies edge cases of the synchronous runner push
// protocol end-to-end through ax-server, atenet-router, and ax-runner:
//   - A failing Workspace setup returns HTTP 500 directly from the setup push
//     and marks the Workspace Failed with the runner's reason.
//   - A Task whose command cannot be started fails ResumeTask directly with
//     the runner's reason.
//   - A ResumeTask that times out mid-setup disconnects cleanly while the
//     runner finishes setup in the background; a second ResumeTask reconnects
//     to the in-progress setup without re-running it, and a third returns the
//     completed outcome immediately.
func TestE2E_TaskPushEdgeCases(t *testing.T) {
	ns := defaultAtespace

	t.Run("setup failure", func(t *testing.T) {
		ws := uniqueName("ws-fail")
		env.deleteOnCleanup(t, ns, "workspace", ws)

		manifest := renderYAML(t, failingSetupWorkspaceManifest, map[string]string{
			"Workspace": ws, "Atespace": ns,
		})
		out, err := env.runAX(ns, "apply", "-f", writeManifest(t, manifest))
		if err == nil {
			t.Fatalf("expected apply of failing workspace to fail, got success:\n%s", out)
		}
		assertContains(t, "failed workspace apply output", out, "e2e-setup-boom")

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		got, err := env.AXClient.GetWorkspace(ctx, &v1alpha1.GetWorkspaceRequest{Atespace: ns, Name: ws})
		if err != nil {
			t.Fatalf("GetWorkspace(%s): %v", ws, err)
		}
		if got.GetStatus().GetPhase() != v1alpha1.WorkspacePhaseFailed {
			t.Fatalf("Workspace phase = %q, want %q", got.GetStatus().GetPhase(), v1alpha1.WorkspacePhaseFailed)
		}
	})

	t.Run("command start failure", func(t *testing.T) {
		task := uniqueName("task-bad-cmd")
		env.deleteOnCleanup(t, ns, "task", task)

		env.apply(t, ns, renderYAML(t, badCommandTaskManifest, map[string]string{
			"Task": task, "Atespace": ns,
		}))

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, err := env.AXClient.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: ns, Name: task})
		if err == nil {
			t.Fatalf("expected ResumeTask with nonexistent command to fail")
		}
		assertContains(t, "ResumeTask error", err.Error(), "ax-no-such-command")
	})

	t.Run("disconnect and reconnect to in-progress setup", func(t *testing.T) {
		ws := uniqueName("ws-slow")
		task := uniqueName("task-slow")
		env.deleteOnCleanup(t, ns, "workspace", ws)
		env.deleteOnCleanup(t, ns, "task", task)

		env.apply(t, ns, renderYAML(t, slowPushManifest, map[string]string{
			"Workspace": ws, "Task": task, "Atespace": ns,
		}))

		// 1. Start the first ResumeTask in the background, wait until the setup
		// command has actually started inside the runner (setup-runs.txt exists
		// while sleep 15 is still running), then cancel the caller's context.
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		resume1Err := make(chan error, 1)
		go func() {
			_, err := env.AXClient.ResumeTask(ctx1, &v1alpha1.ResumeTaskRequest{Atespace: ns, Name: task})
			resume1Err <- err
		}()

		if err := poll(30*time.Second, 250*time.Millisecond, func() error {
			select {
			case rErr := <-resume1Err:
				resume1Err <- rErr
				t.Fatalf("first ResumeTask finished before setup-runs.txt was observed: %v", rErr)
			default:
			}
			out, err := env.runAX(ns, "ssh", task, "--", "test", "-s", "/workspace/slow/setup-runs.txt")
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}); err != nil {
			t.Fatalf("setup command did not start in time: %v", err)
		}

		cancel1()
		err := <-resume1Err
		if err == nil {
			t.Fatalf("expected first ResumeTask to fail after cancellation during slow setup")
		}
		if code := status.Code(err); code != codes.Canceled {
			t.Fatalf("first ResumeTask error code = %v (%v), want Canceled", code, err)
		}

		// 2. Second ResumeTask reconnects to the in-progress setup and succeeds
		// once it finishes. Retry briefly if the runner is still draining the
		// previous connection's FIN.
		var resumed *v1alpha1.Task
		if err := poll(60*time.Second, 250*time.Millisecond, func() error {
			ctx2, cancel2 := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel2()
			tOut, rErr := env.AXClient.ResumeTask(ctx2, &v1alpha1.ResumeTaskRequest{Atespace: ns, Name: task})
			if rErr != nil {
				if strings.Contains(rErr.Error(), "push already in progress") {
					return rErr
				}
				t.Fatalf("second ResumeTask failed unexpectedly: %v", rErr)
			}
			resumed = tOut
			return nil
		}); err != nil {
			t.Fatalf("second ResumeTask did not reconnect: %v", err)
		}
		assertCondition(t, resumed, "WorkspaceReady", "True", v1alpha1.ReasonSetupComplete)

		// 3. Third ResumeTask returns immediately with the cached outcome.
		ctx3, cancel3 := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel3()
		resumedAgain, err := env.AXClient.ResumeTask(ctx3, &v1alpha1.ResumeTaskRequest{Atespace: ns, Name: task})
		if err != nil {
			t.Fatalf("third ResumeTask failed: %v", err)
		}
		assertCondition(t, resumedAgain, "WorkspaceReady", "True", v1alpha1.ReasonSetupComplete)

		// 4. Verify the setup ran exactly once and finished cleanly.
		out := env.ssh(t, ns, task, "cat /workspace/slow/ready.txt && wc -l < /workspace/slow/setup-runs.txt")
		assertContains(t, "slow setup verification", out, "done")
		runs := strings.Count(env.ssh(t, ns, task, "cat /workspace/slow/setup-runs.txt"), "run")
		if runs != 1 {
			t.Fatalf("setup ran %d times across timeout/reconnect, want 1", runs)
		}
	})
}
