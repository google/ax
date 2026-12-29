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
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const commandDoneManifest = `apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  debug: true
  commands: ["sh", "-c", "echo run >> /workspace/cmd-runs.txt"]
`

// TestE2E_CommandDoneAcrossSuspendResume verifies that a finished spec.commands
// task records /workspace/.ax/task-done and is not re-executed when suspended
// and resumed.
func TestE2E_CommandDoneAcrossSuspendResume(t *testing.T) {
	ns := defaultAtespace
	task := uniqueName("task-cmd-done")
	env.deleteOnCleanup(t, ns, "task", task)

	env.create(t, ns, renderYAML(t, commandDoneManifest, map[string]string{
		"Task":     task,
		"Atespace": ns,
	}))
	env.mustRunAX(t, ns, "resume", "task", task)

	const (
		runsFile = "/workspace/cmd-runs.txt"
		doneFile = "/workspace/.ax/task-done"
	)

	waitForDoneMarker(t, ns, task, doneFile, "")
	if runs := strings.Count(env.ssh(t, ns, task, "cat "+runsFile), "run"); runs != 1 {
		t.Fatalf("command runs before suspend = %d, want 1", runs)
	}

	env.mustRunAX(t, ns, "suspend", "task", task)
	env.mustRunAX(t, ns, "resume", "task", task)

	// Give any erroneously restarted command time to execute before checking.
	time.Sleep(2 * time.Second)
	if runs := strings.Count(env.ssh(t, ns, task, "cat "+runsFile), "run"); runs != 1 {
		t.Fatalf("command ran %d times across suspend/resume, want 1", runs)
	}
	env.ssh(t, ns, task, "test -s "+doneFile)
}

const forkSourceManifest = `apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: {{.Gateway}}
  atespace: {{.Atespace}}
spec:
  egress:
  - https:
      hostnames: ["example.com"]
---
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Task}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  gateway:
    name: {{.Gateway}}
  debug: true
  sessionId: {{.Session}}
  config:
    origin: parent
  env:
  - name: PARENT_ENV
    value: inherited-val
  commands: ["sh", "-c", "echo from-parent > /workspace/state.txt; echo run >> /workspace/runs.txt"]
`

// TestE2E_ForkTask exercises ForkTask end-to-end against Substrate and ax-runner:
//   - Forking a finished (done) task snapshot without overriding commands still
//     executes the inherited command (not skipped by the parent's task-done),
//     preserves the parent's workspace files, inherits gateway/env/config/session,
//     and does not re-run when the fork itself is suspended and resumed.
//   - A second fork from the same parked snapshot generation shares the same
//     Substrate Tag, applies --config / --no-gateway / -- <commands> overrides,
//     and is isolated from sibling fork writes.
//   - Deleting the source task leaves forks and the pinned Tag intact; deleting
//     the forks GC's the Tag once the last referencing fork is deleted.
func TestE2E_ForkTask(t *testing.T) {
	ctx := context.Background()
	ns := defaultAtespace
	gw := uniqueName("gw-fork")
	src := uniqueName("task-fork-src")
	fork1 := uniqueName("task-fork-a")
	fork2 := uniqueName("task-fork-b")

	// Register cleanup in reverse dependency order (forks -> src -> gateway).
	env.deleteOnCleanup(t, ns, "gateway", gw)
	env.deleteOnCleanup(t, ns, "task", src)
	env.deleteOnCleanup(t, ns, "task", fork1)
	env.deleteOnCleanup(t, ns, "task", fork2)

	const sessionID = "session-fork-e2e"
	env.create(t, ns, renderYAML(t, forkSourceManifest, map[string]string{
		"Gateway":  gw,
		"Task":     src,
		"Atespace": ns,
		"Session":  sessionID,
	}))

	// 1. Run source task to completion so its snapshot contains state.txt and
	// /workspace/.ax/task-done, then suspend it.
	env.mustRunAX(t, ns, "resume", "task", src)
	const (
		stateFile = "/workspace/state.txt"
		runsFile  = "/workspace/runs.txt"
		doneFile  = "/workspace/.ax/task-done"
	)
	srcDoneDigest := waitForDoneMarker(t, ns, src, doneFile, "")
	if runs := strings.Count(env.ssh(t, ns, src, "cat "+runsFile), "run"); runs != 1 {
		t.Fatalf("source runs = %d, want 1", runs)
	}
	env.mustRunAX(t, ns, "suspend", "task", src)

	srcTask, err := env.AXClient.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: ns, Name: src})
	if err != nil {
		t.Fatalf("GetTask(%s): %v", src, err)
	}

	// 2. Fork 1 from the done source task with no overrides (inherits commands,
	// gateway, env, config, debug, session_id). Even though the snapshot has
	// task-done and the command is identical, the fork must execute once.
	env.mustRunAX(t, ns, "fork", "task", src, "--name", fork1)

	desc := env.mustRunAX(t, ns, "describe", "task", fork1)
	assertContains(t, "describe fork1", desc,
		"Source Task:  "+srcTask.GetMetadata().GetUid(),
		"Gateway:      "+gw,
		"Session ID:   "+sessionID,
	)

	fork1Actor, err := env.SubstrateClient.GetActor(ctx, ns, fork1)
	if err != nil {
		t.Fatalf("GetActor(%s): %v", fork1, err)
	}
	sharedTag := fork1Actor.GetSourceTag().GetName()
	if sharedTag == "" {
		t.Fatalf("fork1 actor has empty source_tag")
	}
	if _, err := env.SubstrateClient.GetActorEgressPolicy(ctx, ns, fork1); err != nil {
		t.Fatalf("fork1 should inherit gateway egress policy: %v", err)
	}

	env.mustRunAX(t, ns, "resume", "task", fork1)
	waitForDoneMarker(t, ns, fork1, doneFile, srcDoneDigest)

	if state := strings.TrimSpace(env.ssh(t, ns, fork1, "cat "+stateFile)); state != "from-parent" {
		t.Fatalf("fork1 %s = %q, want from-parent", stateFile, state)
	}
	if runs := strings.Count(env.ssh(t, ns, fork1, "cat "+runsFile), "run"); runs != 2 {
		t.Fatalf("fork1 runs = %d, want 2 (1 inherited from parent + 1 executed by fork)", runs)
	}

	// Suspend and resume fork1; its finished command must not re-run.
	env.mustRunAX(t, ns, "suspend", "task", fork1)
	env.mustRunAX(t, ns, "resume", "task", fork1)
	time.Sleep(2 * time.Second)
	if runs := strings.Count(env.ssh(t, ns, fork1, "cat "+runsFile), "run"); runs != 2 {
		t.Fatalf("fork1 ran again on suspend/resume: runs = %d, want 2", runs)
	}

	// 3. Fork 2 from the same parked source generation with overridden commands,
	// --config, and --no-gateway. Must share the same Tag, have no egress policy,
	// and be isolated from fork1's writes.
	env.mustRunAX(t, ns, "fork", "task", src,
		"--name", fork2,
		"--no-gateway",
		"--config", `{"mode":"verify"}`,
		"--", "sh", "-c", `echo fork2-done > /workspace/fork2.txt && cp "$AX_CONFIG_FILE" /workspace/seen-config.json`,
	)
	fork2Actor, err := env.SubstrateClient.GetActor(ctx, ns, fork2)
	if err != nil {
		t.Fatalf("GetActor(%s): %v", fork2, err)
	}
	if got := fork2Actor.GetSourceTag().GetName(); got != sharedTag {
		t.Fatalf("fork2 actor source_tag = %q, want shared tag %q", got, sharedTag)
	}
	if _, err := env.SubstrateClient.GetActorEgressPolicy(ctx, ns, fork2); status.Code(err) != codes.NotFound {
		t.Fatalf("fork2 with --no-gateway should have no egress policy, got err=%v", err)
	}

	env.mustRunAX(t, ns, "resume", "task", fork2)
	waitForDoneMarker(t, ns, fork2, doneFile, srcDoneDigest)

	if out := strings.TrimSpace(env.ssh(t, ns, fork2, "cat /workspace/fork2.txt")); out != "fork2-done" {
		t.Fatalf("fork2 /workspace/fork2.txt = %q, want fork2-done", out)
	}
	if cfg := env.ssh(t, ns, fork2, "cat /workspace/seen-config.json"); !strings.Contains(cfg, `"verify"`) {
		t.Fatalf("fork2 config = %q, want mode=verify", cfg)
	}
	if runs := strings.Count(env.ssh(t, ns, fork2, "cat "+runsFile), "run"); runs != 1 {
		t.Fatalf("fork2 runs = %d, want 1 (isolated from fork1)", runs)
	}

	// 4. Deleting the source task leaves the Tag and forks intact; deleting fork1
	// keeps the Tag alive for fork2; deleting fork2 GC's the Tag.
	env.mustRunAX(t, ns, "delete", "task", src)
	if _, err := env.SubstrateClient.GetTag(ctx, ns, sharedTag); err != nil {
		t.Fatalf("tag %q missing after deleting source task: %v", sharedTag, err)
	}

	env.mustRunAX(t, ns, "delete", "task", fork1)
	if _, err := env.SubstrateClient.GetTag(ctx, ns, sharedTag); err != nil {
		t.Fatalf("tag %q deleted while fork2 still references it: %v", sharedTag, err)
	}

	env.mustRunAX(t, ns, "delete", "task", fork2)
	if _, err := env.SubstrateClient.GetTag(ctx, ns, sharedTag); status.Code(err) != codes.NotFound {
		t.Fatalf("tag %q still exists after deleting last fork: err=%v", sharedTag, err)
	}
}

// waitForDoneMarker polls until doneFile inside task is non-empty and, when
// prevDigest is non-empty, differs from prevDigest. It returns the trimmed file
// contents.
func waitForDoneMarker(t *testing.T, ns, task, doneFile, prevDigest string) string {
	t.Helper()
	var digest string
	if err := poll(30*time.Second, 250*time.Millisecond, func() error {
		out, err := env.runAX(ns, "ssh", task, "--", "cat", doneFile)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		got := strings.TrimSpace(out)
		if got == "" {
			return fmt.Errorf("%s is still empty", doneFile)
		}
		if prevDigest != "" && got == prevDigest {
			return fmt.Errorf("%s still holds previous digest %q", doneFile, prevDigest)
		}
		digest = got
		return nil
	}); err != nil {
		t.Fatalf("task %s did not update %s: %v", task, doneFile, err)
	}
	return digest
}
