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

// Command ax-runner is the entrypoint of every AX task container. It
// loads the Task and Workspace specs and hands them to the runner package,
// which does everything else.
//
// Without a Task, the runner waits for ax-server to push one to its probe port
// (see v1alpha1.RunnerTaskPath), as it does in every actor AX starts. A Task
// can instead be given as YAML in AX_TASK_YAML, with the bound Workspace, if
// any, as YAML in AX_WORKSPACE_YAML, or read from files with --task-file and
// --workspace-file for local runs.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/ax/runner"
)

func main() {
	// When running as container PID 1, re-exec as a child so PID 1 can stay
	// behind as a minimal init process that reaps orphaned descendants.
	runner.RunAsInit()

	var (
		cfg      runner.Config
		taskFile string
		wsFile   string
	)
	flag.IntVar(&cfg.Port, "port", runner.DefaultPort, "Port for the probe and guest server")
	flag.IntVar(&cfg.MetadataPort, "metadata-port", runner.DefaultMetadataPort, "Loopback-only port for the metadata endpoints")
	flag.StringVar(&taskFile, "task-file", "", "Read the Task YAML from this file instead of AX_TASK_YAML")
	flag.StringVar(&wsFile, "workspace-file", "", "Read the Workspace YAML from this file instead of AX_WORKSPACE_YAML")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	var task v1alpha1.Task
	if err := runner.LoadSpec(taskFile, "AX_TASK_YAML", &task); err != nil {
		fatal(err)
	} else if task.GetMetadata() != nil {
		cfg.Task = &task
	}
	if cfg.Task == nil && taskFile == "" && os.Getenv("AX_TASK_YAML") == "" {
		cfg.AwaitPush = true
	}

	var ws v1alpha1.Workspace
	if err := runner.LoadSpec(wsFile, "AX_WORKSPACE_YAML", &ws); err != nil {
		fatal(err)
	} else if ws.GetMetadata() != nil {
		cfg.Workspace = &ws
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runner.Run(ctx, cfg); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	slog.Error("task runner failed", "error", err)
	os.Exit(1)
}
