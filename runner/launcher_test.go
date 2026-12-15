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

package runner_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/ax/runner"
	"google.golang.org/protobuf/types/known/structpb"
)

// launcherScript is a stand-in for an image's ax-launcher: it copies every
// launcher contract file and the session ID into the output file, one per
// line, and counts its runs in runs.
const launcherScript = `#!/bin/sh
echo run >> "$(dirname "$0")/runs"
{
  cat "$AX_GOAL_FILE"; echo
  cat "$AX_CONFIG_FILE"; echo
  cat "$AX_MCP_CONFIG_FILE"; echo
  echo "$AX_SESSION_ID"
} > "$AX_OUTPUT_FILE"
`

// withLauncher points h at a fake launcher and a temp run dir, gives the task
// a goal, and returns the launcher's directory.
func withLauncher(t *testing.T, h *harness, goal string) string {
	t.Helper()
	dir := t.TempDir()
	launcher := filepath.Join(dir, "ax-launcher")
	if err := os.WriteFile(launcher, []byte(launcherScript), 0o755); err != nil {
		t.Fatal(err)
	}
	h.cfg.LauncherPath = launcher
	h.cfg.RunDir = filepath.Join(dir, "run")
	h.task.Spec.Goal = &v1alpha1.Goal{Text: goal}
	return dir
}

func runs(t *testing.T, launcherDir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(launcherDir, "runs"))
	if os.IsNotExist(err) {
		return 0
	} else if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run")
}

func TestRun_StartsLauncherWithContractFiles(t *testing.T) {
	h := newHarness(t)
	withLauncher(t, h, "Summarize the repo.")
	config, err := structpb.NewStruct(map[string]any{"model": "fast"})
	if err != nil {
		t.Fatal(err)
	}
	h.task.Spec.Config = config
	h.task.Spec.SessionId = "s-1"
	h.cfg.Workspace = &v1alpha1.Workspace{
		Metadata: &v1alpha1.ObjectMeta{Name: "ws"},
		Spec: &v1alpha1.WorkspaceSpec{Mcp: &v1alpha1.MCPConfig{
			Servers: []*v1alpha1.MCPServer{{Name: "docs", Endpoint: "https://example.com/mcp"}},
		}},
	}

	if exit := h.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit: %+v", exit)
	}
	out, err := os.ReadFile(filepath.Join(h.wsPath, ".ax", "output"))
	if err != nil {
		t.Fatalf("launcher did not write $AX_OUTPUT_FILE under the workspace: %v", err)
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) < 4 {
		t.Fatalf("output = %q, want goal, config, MCP config and session", out)
	}
	if lines[0] != "Summarize the repo." {
		t.Errorf("goal file = %q", lines[0])
	}
	var gotConfig map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &gotConfig); err != nil || gotConfig["model"] != "fast" {
		t.Errorf("config file = %q (%v), want spec.config", lines[1], err)
	}
	var gotMCP struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &gotMCP); err != nil || gotMCP.MCPServers["docs"]["url"] != "https://example.com/mcp" {
		t.Errorf("MCP config file = %q (%v), want the workspace's servers", lines[2], err)
	}
	if lines[3] != "s-1" {
		t.Errorf("AX_SESSION_ID = %q, want s-1", lines[3])
	}
	if _, err := os.Stat(filepath.Join(h.cfg.RunDir, "session-id")); !os.IsNotExist(err) {
		t.Errorf("session-id file exists in the run dir (err = %v), want the ID only in the environment", err)
	}
}

// Without a goal the launcher is not started, so the sandbox stays up for
// users to attach to.
func TestRun_NoGoalDoesNotStartLauncher(t *testing.T) {
	h := newHarness(t)
	dir := withLauncher(t, h, "")
	h.start(t)

	waitHealthy(t, h.cfg.Port)
	time.Sleep(200 * time.Millisecond)
	if n := runs(t, dir); n != 0 {
		t.Errorf("launcher ran %d times without a goal, want 0", n)
	}
}

// A sandbox resumed after the launcher finished does not run the same goal
// again, but does run a new one.
func TestRun_DoesNotRestartFinishedLauncher(t *testing.T) {
	h := newHarness(t)
	dir := withLauncher(t, h, "first goal")
	h.runUntilCommandExits(t)
	h.cancel()
	h.waitFinished(t, 5*time.Second)

	again := newHarness(t)
	again.wsPath, again.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	again.cfg.LauncherPath, again.cfg.RunDir = h.cfg.LauncherPath, h.cfg.RunDir
	again.task.Spec.Goal = &v1alpha1.Goal{Text: "first goal"}
	again.start(t)
	waitHealthy(t, again.cfg.Port)
	time.Sleep(200 * time.Millisecond)
	if n := runs(t, dir); n != 1 {
		t.Fatalf("launcher ran %d times for the same goal, want 1", n)
	}
	again.cancel()
	again.waitFinished(t, 5*time.Second)

	next := newHarness(t)
	next.wsPath, next.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	next.cfg.LauncherPath, next.cfg.RunDir = h.cfg.LauncherPath, h.cfg.RunDir
	next.task.Spec.Goal = &v1alpha1.Goal{Text: "second goal"}
	next.runUntilCommandExits(t)
	if n := runs(t, dir); n != 2 {
		t.Errorf("launcher ran %d times after a new goal, want 2", n)
	}
	if out, _ := os.ReadFile(filepath.Join(h.wsPath, ".ax", "output")); !strings.HasPrefix(string(out), "second goal") {
		t.Errorf("output = %q, want the second goal's", out)
	}
}

// A launcher that exits non-zero does not record task-done, so resuming
// the sandbox retries it.
func TestRun_RetriesFailedLauncherOnResume(t *testing.T) {
	h := newHarness(t)
	dir := withLauncher(t, h, "retry goal")
	failOnce := `#!/bin/sh
runs_file="$(dirname "$0")/runs"
echo run >> "$runs_file"
if [ "$(grep -c run "$runs_file")" -eq 1 ]; then
  exit 1
fi
cat "$AX_GOAL_FILE" > "$AX_OUTPUT_FILE"
`
	if err := os.WriteFile(h.cfg.LauncherPath, []byte(failOnce), 0o755); err != nil {
		t.Fatal(err)
	}
	if exit := h.runUntilCommandExits(t); exit.Err == nil {
		t.Fatalf("expected first run to fail, got %+v", exit)
	}
	h.cancel()
	h.waitFinished(t, 5*time.Second)

	retry := newHarness(t)
	retry.wsPath, retry.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	retry.cfg.LauncherPath, retry.cfg.RunDir = h.cfg.LauncherPath, h.cfg.RunDir
	retry.task.Spec.Goal = &v1alpha1.Goal{Text: "retry goal"}
	if exit := retry.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("expected retry on resume to succeed, got %+v", exit)
	}
	if n := runs(t, dir); n != 2 {
		t.Errorf("launcher ran %d times across failed run and resume, want 2", n)
	}
}

// When Config.RunDir is empty and DefaultRunDir (/run/ax) cannot be created by
// a non-root user, the runner falls back to a unique temporary directory under
// os.TempDir() instead of a predictable shared path.
func TestRun_FallsBackWhenDefaultRunDirUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to /run/ax")
	}
	tmpBase := t.TempDir()
	t.Setenv("TMPDIR", tmpBase)

	h := newHarness(t)
	withLauncher(t, h, "non-root goal")
	h.cfg.RunDir = ""

	if exit := h.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit with empty RunDir: %+v", exit)
	}
	out, err := os.ReadFile(filepath.Join(h.wsPath, ".ax", "output"))
	if err != nil || !strings.HasPrefix(string(out), "non-root goal") {
		t.Errorf("output = %q (%v), want non-root goal", out, err)
	}
	entries, err := os.ReadDir(tmpBase)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "ax-run-") && e.Name() != "ax-run" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a unique ax-run-* directory under %s, got %v", tmpBase, entries)
	}
}

// Explicit commands also get the contract's variables, so any command can
// write $AX_OUTPUT_FILE; the launcher is not started for them.
func TestRun_CommandsGetContractEnv(t *testing.T) {
	h := newHarness(t)
	dir := withLauncher(t, h, "goal")
	h.task.Spec.Commands = []string{"sh", "-c", `cat "$AX_GOAL_FILE" > "$AX_OUTPUT_FILE"`}

	if exit := h.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit: %+v", exit)
	}
	if out, _ := os.ReadFile(filepath.Join(h.wsPath, ".ax", "output")); string(out) != "goal" {
		t.Errorf("output = %q, want the goal", out)
	}
	if n := runs(t, dir); n != 0 {
		t.Errorf("launcher ran %d times for a task with commands, want 0", n)
	}
}

func TestRun_DoesNotRestartFinishedCommand(t *testing.T) {
	h := newHarness(t)
	h.cfg.RunDir = t.TempDir()
	runsFile := filepath.Join(t.TempDir(), "runs")
	h.task.Spec.Commands = []string{"sh", "-c", `echo run >> "$1"`, "sh", runsFile}
	if exit := h.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit: %+v", exit)
	}
	h.cancel()
	h.waitFinished(t, 5*time.Second)

	again := newHarness(t)
	again.wsPath, again.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	again.cfg.RunDir = h.cfg.RunDir
	again.task.Spec.Commands = h.task.Spec.Commands
	again.start(t)
	waitHealthy(t, again.cfg.Port)
	time.Sleep(200 * time.Millisecond)
	if data, err := os.ReadFile(runsFile); err != nil || strings.Count(string(data), "run") != 1 {
		t.Fatalf("command runs = %q (%v), want 1 run for identical input", data, err)
	}
	again.cancel()
	again.waitFinished(t, 5*time.Second)

	next := newHarness(t)
	next.wsPath, next.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	next.cfg.RunDir = h.cfg.RunDir
	next.task.Spec.Commands = []string{"sh", "-c", `echo run >> "$1" # changed`, "sh", runsFile}
	if exit := next.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit on changed command: %+v", exit)
	}
	if data, err := os.ReadFile(runsFile); err != nil || strings.Count(string(data), "run") != 2 {
		t.Errorf("command runs = %q (%v), want 2 runs after command change", data, err)
	}

	forked := newHarness(t)
	forked.wsPath, forked.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	forked.cfg.RunDir = h.cfg.RunDir
	forked.task.Metadata.Uid = "forked-uid"
	forked.task.Spec.Commands = next.task.Spec.Commands
	if exit := forked.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("unexpected exit on forked task: %+v", exit)
	}
	if data, err := os.ReadFile(runsFile); err != nil || strings.Count(string(data), "run") != 3 {
		t.Errorf("command runs = %q (%v), want 3 runs after task uid change", data, err)
	}
}

func TestRun_RetriesFailedCommandOnResume(t *testing.T) {
	h := newHarness(t)
	h.cfg.RunDir = t.TempDir()
	runsFile := filepath.Join(t.TempDir(), "runs")
	cmd := []string{"sh", "-c", `echo run >> "$1"; [ "$(grep -c run "$1")" -gt 1 ]`, "sh", runsFile}
	h.task.Spec.Commands = cmd
	if exit := h.runUntilCommandExits(t); exit.Err == nil {
		t.Fatalf("expected first run to fail, got %+v", exit)
	}
	h.cancel()
	h.waitFinished(t, 5*time.Second)

	retry := newHarness(t)
	retry.wsPath, retry.task.Spec.Workspace.Path = h.wsPath, h.wsPath
	retry.cfg.RunDir = h.cfg.RunDir
	retry.task.Spec.Commands = cmd
	if exit := retry.runUntilCommandExits(t); exit.Err != nil {
		t.Fatalf("expected retry on resume to succeed, got %+v", exit)
	}
	if data, err := os.ReadFile(runsFile); err != nil || strings.Count(string(data), "run") != 2 {
		t.Errorf("command runs = %q (%v), want 2 runs across failed run and resume", data, err)
	}
}

func TestRun_MissingLauncherServes(t *testing.T) {
	h := newHarness(t)
	withLauncher(t, h, "goal")
	h.cfg.LauncherPath = filepath.Join(t.TempDir(), "missing")
	h.start(t)

	waitHealthy(t, h.cfg.Port)
	select {
	case <-h.finished:
		t.Fatalf("Run returned before cancellation: %v", h.err)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestMCPServers(t *testing.T) {
	got := runner.MCPServers(&v1alpha1.MCPConfig{
		Servers: []*v1alpha1.MCPServer{
			{Name: "docs", Endpoint: "https://example.com/mcp"},
			{Name: "git", Command: "git-mcp", Args: []string{"--repo", "."}},
			{Name: "empty"},
		},
		Registries: []*v1alpha1.MCPRegistry{{Servers: []*v1alpha1.MCPServer{
			{Name: "docs", Endpoint: "https://shadowed.example.com/mcp"},
		}}},
	})
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"docs":{"type":"http","url":"https://example.com/mcp"},"git":{"args":["--repo","."],"command":"git-mcp","type":"stdio"}}`
	if string(b) != want {
		t.Errorf("MCPServers = %s, want %s", b, want)
	}
}
