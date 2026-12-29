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

// Package runner implements the logic that runs inside every AX task container.
//
// Given a Task and its Workspace, a run starts the metadata and guest server,
// performs the maiden-run workspace setup, and then starts the task's command
// as a supervised child process. The runner stays up as the container's main
// process until it is told to stop, so the sandbox remains inspectable after
// the command has finished. The ax-runner binary is a thin wrapper around
// [Run]; custom images can embed the same behavior by calling it directly.
//
// A program that imports this package also answers git's credential prompts
// when it is started as git-askpass, the link [Run] makes for git.
package runner

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/workspace"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

const (
	// DefaultPort is where the probe and guest server listens when Config.Port
	// is zero. It matches the port Agent Substrate probes for readiness.
	DefaultPort = 80
	// DefaultMetadataPort is the loopback port for the metadata endpoints when
	// Config.MetadataPort is zero.
	DefaultMetadataPort = 8099

	// stopGracePeriod is how long a running task command gets to exit after
	// SIGTERM before it is killed during shutdown.
	stopGracePeriod = 10 * time.Second
)

// DefaultWorkspacePath is the command's working directory unless the task's
// workspace binding sets a path. Tests override it to stay under a temp dir.
var DefaultWorkspacePath = v1alpha1.DefaultWorkspacePath

// Config controls a single Run.
type Config struct {
	// Port is where the probe endpoints and guest gRPC services listen.
	// Zero means DefaultPort.
	Port int
	// MetadataPort is the loopback-only port for the metadata endpoints the task
	// command reads through AX_METADATA_URL. Zero means DefaultMetadataPort.
	MetadataPort int
	// Task is the task to run. It supplies the command, its environment, and
	// the workspace binding. Nil runs with no command and default settings.
	Task *v1alpha1.Task
	// Workspace is the Workspace resource the task's spec.workspace refers to.
	// Nil sets up an empty working directory instead.
	Workspace *v1alpha1.Workspace
	// CABundle is a file of CA certificates to trust for outbound TLS. If it
	// exists, the CA environment variables that common tools read are pointed
	// at it, unless the task sets them. Empty means
	// v1alpha1.EgressTrustBundlePath.
	CABundle string
	// OnCommandExit, when set, is called once the task command has exited.
	OnCommandExit func(CommandExit)
	// RunDir is where the goal, config and MCP files of the launcher
	// contract are written. Empty means DefaultRunDir.
	RunDir string
	// LauncherPath is the image's launcher, started when the task has a goal
	// but no spec.commands. Empty means DefaultLauncherPath.
	LauncherPath string
	// AwaitPush makes Run ignore Task and Workspace and wait for ax-server to
	// push them to the probe port (see v1alpha1.RunnerTaskPath), as it does
	// for actors started from a template shared by many tasks. A Workspace
	// pushed for setup alone (v1alpha1.RunnerSetupPath) is set up while Run
	// keeps waiting for a task.
	AwaitPush bool
	// PrepareTask, when set, rewrites the task before it runs, whether it came
	// from Config.Task or was pushed. It may return the task unchanged.
	PrepareTask func(*v1alpha1.Task, *v1alpha1.Workspace) (*v1alpha1.Task, error)
	// DropPrivileges overrides whether a pushed task's command runs as UID and
	// GID 1000 when the runner runs as root, which it does by default.
	DropPrivileges *bool
}

// CommandExit describes how the task command finished.
type CommandExit struct {
	// Pid of the command's process.
	Pid int
	// ExitCode is the command's exit status, or -1 if it was killed by a signal.
	ExitCode int
	// Err is nil when the command exited with status zero.
	Err error
}

// Run executes the runner lifecycle and blocks until ctx is cancelled.
//
// The task's workspace is set up at its path, /workspace unless the binding
// says otherwise, and the files of the launcher contract (see GoalFileEnv) are
// written. The task's spec.commands is then started as a child process in its
// own process group with that path as its working directory and
// AX_METADATA_URL, spec.env and the launcher contract's variables in its
// environment. Without spec.commands, a task with a goal starts the image's
// launcher instead. Either way, a command that already exited 0 for the same
// input before the sandbox was suspended is not started again on resume. The
// metadata and guest
// server keeps serving whether or not the command is still running. When ctx is
// cancelled a running command is sent SIGTERM, given a grace period, and then
// killed.
//
// With Config.AwaitPush, Run first waits for ax-server to push the task.
//
// Run returns an error when the runner itself cannot start, for example when
// the metadata server fails to listen, and, unless the task was pushed, when
// workspace setup fails or the command fails to launch. A pushed task reports
// those failures directly in the push's HTTP 500 reply instead.
func Run(ctx context.Context, cfg Config) error {
	port := cfg.Port
	if port <= 0 {
		port = DefaultPort
	}
	metadataPort := cfg.MetadataPort
	if metadataPort <= 0 {
		metadataPort = DefaultMetadataPort
	}
	// Set before any work is taken: a workspace can be set up without a task.
	setDefaultEnv(cmp.Or(cfg.CABundle, v1alpha1.EgressTrustBundlePath), linkGitAskpass(workspace.AXDir))
	if cfg.AwaitPush {
		return runPushed(ctx, cfg, port, metadataPort)
	}
	if cfg.PrepareTask != nil && cfg.Task != nil {
		t, err := cfg.PrepareTask(cfg.Task, cfg.Workspace)
		if err != nil {
			return fmt.Errorf("preparing task: %w", err)
		}
		cfg.Task = t
	}
	wsPath := taskWorkspacePath(cfg.Task)
	slog.Info("initializing AX task runner", "port", port, "workspace", cfg.Task.GetSpec().GetWorkspace().GetName(), "wsPath", wsPath)

	metaServer := metadata.NewServer(port, cfg.Task, cfg.Workspace, metadata.ServerOptions{
		WorkspacePath: wsPath,
		MetadataPort:  metadataPort,
	})
	if err := metaServer.Start(); err != nil {
		return fmt.Errorf("starting metadata server: %w", err)
	}
	defer func() {
		slog.Info("shutting down metadata server")
		_ = metaServer.Stop(context.Background())
	}()
	return runTask(ctx, cfg, metaServer, cfg.Task, cfg.Workspace, false)
}

// runPushed serves the probe port and handles pushed setup and task requests
// inline until ctx is cancelled. A Workspace pushed for setup alone is set up
// so a snapshot of the actor holds the prepared workspace. A failed setup or
// task start is returned directly in the push reply (HTTP 500) and keeps the
// sandbox up for inspection.
func runPushed(ctx context.Context, cfg Config, port, metadataPort int) error {
	slog.Info("initializing AX task runner; waiting for work from ax-server", "port", port)
	drop := cfg.DropPrivileges == nil || *cfg.DropPrivileges
	drop = drop && os.Geteuid() == 0

	var superviseWG sync.WaitGroup
	var superviseMu sync.Mutex
	var stopping bool
	var metaServer *metadata.Server
	metaServer = metadata.NewServer(port, nil, nil, metadata.ServerOptions{
		WorkspacePath: DefaultWorkspacePath,
		MetadataPort:  metadataPort,
		OnSetup: func(ws *v1alpha1.Workspace) error {
			slog.Info("setting up pushed workspace", "workspace", ws.GetMetadata().GetName(), "path", DefaultWorkspacePath)
			if err := setupWorkspace(ctx, ws, DefaultWorkspacePath, drop); err != nil {
				slog.Error("workspace setup failed", "error", err)
				return err
			}
			return nil
		},
		OnTask: func(task *v1alpha1.Task, ws *v1alpha1.Workspace) error {
			slog.Info("running pushed task", "task", task.GetMetadata().GetName())
			if cfg.PrepareTask != nil {
				t, err := cfg.PrepareTask(task, ws)
				if err != nil {
					slog.Error("preparing pushed task failed", "error", err)
					return fmt.Errorf("preparing task: %w", err)
				}
				task = t
			}
			metaServer.UpdateState(task, ws)
			pushed := cfg
			pushed.DropPrivileges = &drop
			supervise, err := startTask(ctx, pushed, metaServer, task, ws, true)
			if err != nil {
				slog.Error("task failed to start", "error", err)
				return err
			}
			if supervise != nil {
				superviseMu.Lock()
				if stopping {
					superviseMu.Unlock()
					// Shutdown already began; stop the newly started command inline.
					supervise()
					return ctx.Err()
				}
				superviseWG.Go(supervise)
				superviseMu.Unlock()
			}
			return nil
		},
	})
	// Substrate's WakeupProbe reads /readyz, so it reports ready while the
	// runner waits for a push.
	metaServer.SetWorkspaceReady(true)
	if err := metaServer.Start(); err != nil {
		return fmt.Errorf("starting metadata server: %w", err)
	}

	<-ctx.Done()
	// Stop the metadata server and wait for in-flight push callbacks before
	// waiting on superviseWG so no callback can call superviseWG.Go concurrently
	// with superviseWG.Wait.
	slog.Info("shutting down metadata server")
	stopCtx, cancel := context.WithTimeout(context.Background(), stopGracePeriod)
	_ = metaServer.Stop(stopCtx)
	cancel()

	superviseMu.Lock()
	stopping = true
	superviseMu.Unlock()
	superviseWG.Wait()
	return nil
}

// runTask sets up the task's workspace, writes the launcher contract's files,
// and runs the task's command or launcher until ctx is cancelled.
func runTask(ctx context.Context, cfg Config, metaServer *metadata.Server, task *v1alpha1.Task, ws *v1alpha1.Workspace, pushed bool) error {
	supervise, err := startTask(ctx, cfg, metaServer, task, ws, pushed)
	if err != nil {
		return err
	}
	if supervise != nil {
		supervise()
		return nil
	}
	<-ctx.Done()
	return nil
}

// startTask sets up the task's workspace, writes the launcher contract's files,
// and starts the task's command or launcher. When a command is started, it
// returns a supervise function that waits for the command or ctx cancellation
// and stops the command on shutdown. A pushed task runs as UID 1000 when
// cfg.DropPrivileges says so.
func startTask(ctx context.Context, cfg Config, metaServer *metadata.Server, task *v1alpha1.Task, ws *v1alpha1.Workspace, pushed bool) (func(), error) {
	wsPath := taskWorkspacePath(task)
	drop := pushed && cfg.DropPrivileges != nil && *cfg.DropPrivileges
	metadataURL := metaServer.MetadataURL()
	_ = os.Setenv("AX_METADATA_URL", metadataURL)
	for _, e := range task.GetSpec().GetEnv() {
		_ = os.Setenv(e.GetName(), e.GetValue())
	}

	if err := setupWorkspace(ctx, ws, wsPath, drop); err != nil {
		return nil, fmt.Errorf("setting up workspace %q: %w", task.GetSpec().GetWorkspace().GetName(), err)
	}

	cmdArgs := task.GetSpec().GetCommands()
	launched := len(cmdArgs) == 0
	files, err := writeLauncherFiles(cfg.RunDir, wsPath, task, ws)
	switch {
	case err != nil && launched && task.GetSpec().GetGoal().GetText() != "":
		// The launcher would have nothing to read.
		return nil, fmt.Errorf("writing the launcher's files: %w", err)
	case err != nil:
		slog.Warn("failed to write the launcher contract files; the command runs without them", "error", err)
	case launched:
		cmdArgs = launcherCommand(cmp.Or(cfg.LauncherPath, DefaultLauncherPath), wsPath, task, files)
	case isTaskDone(wsPath, files.digest):
		slog.Info("task command already finished for this input; not starting it again", "command", cmdArgs)
		cmdArgs = nil
	}
	if len(cmdArgs) == 0 {
		markWorkspaceReady(metaServer, wsPath)
		return nil, nil
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Dir = wsPath
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(commandEnv(task, metadataURL, wsPath), files.env...)
	// A dedicated process group lets shutdown signal the command together with
	// anything it spawned.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if drop {
		ensureWritableForUser(wsPath, unprivilegedUID, unprivilegedGID)
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: unprivilegedUID, Gid: unprivilegedGID}
		if !hasTaskEnv(task, "HOME") {
			if home := os.Getenv("HOME"); home == "" || home == "/root" {
				cmd.Env = append(cmd.Env, "HOME="+wsPath)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting task command %v: %w", cmdArgs, err)
	}
	slog.Info("started task command", "pid", cmd.Process.Pid, "command", cmdArgs)
	markWorkspaceReady(metaServer, wsPath)

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	return func() {
		select {
		case err := <-exited:
			if err == nil {
				markTaskDone(wsPath, files)
			}
			reportExit(cfg, cmd, err)
			// Keep the sandbox up and inspectable until told to stop.
			<-ctx.Done()
		case <-ctx.Done():
			reportExit(cfg, cmd, stopCommand(cmd, exited))
		}
	}, nil
}

// taskWorkspacePath is where the task's workspace is set up and its command
// runs: the binding's path, or DefaultWorkspacePath.
func taskWorkspacePath(task *v1alpha1.Task) string {
	if p := task.GetSpec().GetWorkspace().GetPath(); p != "" {
		return p
	}
	return DefaultWorkspacePath
}

// setupWorkspace runs ws's maiden-run setup at wsPath, which does nothing when
// it already ran there. When drop is set, it hands the tree to UID 1000 on the
// maiden run or if wsPath is not yet owned by UID 1000, avoiding a redundant
// recursive walk on warm snapshots and resumes.
func setupWorkspace(ctx context.Context, ws *v1alpha1.Workspace, wsPath string, drop bool) error {
	return setupWorkspaceForUser(ctx, ws, wsPath, drop, unprivilegedUID, unprivilegedGID)
}

func setupWorkspaceForUser(ctx context.Context, ws *v1alpha1.Workspace, wsPath string, drop bool, uid, gid int) error {
	// Setup and ax ssh sessions get the runner's own environment.
	_ = os.Setenv(WorkspaceEnv, wsPath)
	res, err := workspace.SetupWorkspace(ctx, ws, wsPath)
	if err != nil {
		return err
	}
	if drop && (res.IsMaidenRun || !ownedBy(wsPath, uid, gid)) {
		// If a maiden run started on a workspace directory already owned by
		// uid:gid (for example, pre-created in the base image), reset root's
		// ownership first so an interrupted or failed chownTree still leaves
		// wsPath visibly incomplete for the next start.
		if res.IsMaidenRun && ownedBy(wsPath, uid, gid) {
			if euid, egid := os.Geteuid(), os.Getegid(); euid != uid || egid != gid {
				_ = os.Lchown(wsPath, euid, egid)
			}
		}
		if err := chownTreeFn(wsPath, uid, gid); err != nil {
			slog.Warn("failed to chown workspace directory", "path", wsPath, "error", err)
		}
	}
	return nil
}

func markWorkspaceReady(metaServer *metadata.Server, wsPath string) {
	metaServer.SetWorkspaceReady(true)
	slog.Info("workspace maiden run setup marked ready", "path", wsPath)
}

// stopCommand asks the command's process group to terminate, kills it if it has
// not exited within the grace period, and returns the command's exit result.
func stopCommand(cmd *exec.Cmd, exited <-chan error) error {
	pid := cmd.Process.Pid
	slog.Info("stopping task command", "pid", pid)
	_ = syscall.Kill(-pid, syscall.SIGTERM)

	timer := time.NewTimer(stopGracePeriod)
	defer timer.Stop()
	select {
	case err := <-exited:
		return err
	case <-timer.C:
		slog.Warn("task command did not exit within grace period; killing", "pid", pid, "gracePeriod", stopGracePeriod)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return <-exited
	}
}

// reportExit logs how the command finished and notifies the OnCommandExit hook.
func reportExit(cfg Config, cmd *exec.Cmd, err error) {
	exit := CommandExit{Pid: cmd.Process.Pid, ExitCode: -1, Err: err}
	if cmd.ProcessState != nil {
		exit.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		slog.Error("task command exited with error", "pid", exit.Pid, "exitCode", exit.ExitCode, "error", err)
	} else {
		slog.Info("task command completed successfully", "pid", exit.Pid)
	}
	if cfg.OnCommandExit != nil {
		cfg.OnCommandExit(exit)
	}
}

// commandEnv builds the environment for the task command: the runner's own
// environment, the metadata URL, the Task's spec.env entries, and the
// workspace path, which spec.env cannot change.
func commandEnv(task *v1alpha1.Task, metadataURL, wsPath string) []string {
	env := append(os.Environ(), "AX_METADATA_URL="+metadataURL)
	for _, e := range task.GetSpec().GetEnv() {
		env = append(env, fmt.Sprintf("%s=%s", e.GetName(), e.GetValue()))
	}
	return append(env, WorkspaceEnv+"="+wsPath)
}

// The user a pushed task's command runs as when the runner runs as root.
const (
	unprivilegedUID = 1000
	unprivilegedGID = 1000
)

// ensureWritableForUser hands the files the runner wrote under wsPath/.ax after
// setup to uid. It leaves wsPath itself untouched so a failed setupWorkspace
// chown is not masked on subsequent starts.
func ensureWritableForUser(wsPath string, uid, gid int) {
	axDir := filepath.Join(wsPath, ".ax")
	if _, err := os.Stat(axDir); err == nil {
		if err := chownTree(axDir, uid, gid); err != nil {
			slog.Warn("failed to chown .ax dir for unprivileged user", "path", axDir, "uid", uid, "error", err)
		}
	}
}

// chownTreeFn and chownFn are replaced in tests to observe chown calls without
// requiring root privileges.
var (
	chownTreeFn = chownTree
	chownFn     = os.Chown
)

// ownedBy reports whether path is a real directory owned by uid and gid.
func ownedBy(path string, uid, gid int) bool {
	if uid < 0 || gid < 0 {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(uid) && st.Gid == uint32(gid)
}

// chownTree changes the owner of root and everything below it, not following
// symbolic links. Directories are chowned bottom-up after the walk succeeds so
// root's ownership only flips once the entire tree is chowned and 0700
// directories remain traversable while walking without CAP_DAC_OVERRIDE.
func chownTree(root string, uid, gid int) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		return chownFn(p, uid, gid)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := chownFn(dirs[i], uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func hasTaskEnv(task *v1alpha1.Task, key string) bool {
	for _, e := range task.GetSpec().GetEnv() {
		if e.GetName() == key {
			return true
		}
	}
	return false
}
