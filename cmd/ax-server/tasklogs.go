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

package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/tasklogs"
)

// taskLogFlags are the flags of live task log streaming. The feature is
// experimental and off by default. The flags are kept together so that
// --enable-task-logs can become a feature gate
// (https://github.com/google/ax/issues/674) without a change elsewhere.
type taskLogFlags struct {
	enable     bool
	maxStreams int
	namespaces string
}

func (f *taskLogFlags) register(fs *flag.FlagSet) {
	fs.BoolVar(&f.enable, "enable-task-logs", false, "Serve AX/StreamTaskLogs by reading worker pod logs. Experimental and for trusted clients only; needs deploy/task-logs-rbac.yaml. See SECURITY.md")
	fs.IntVar(&f.maxStreams, "max-task-log-streams", server.DefaultMaxTaskLogStreams, "Number of task log streams this ax-server serves at a time")
	fs.StringVar(&f.namespaces, "task-logs-namespaces", "", "Comma-separated worker-pool namespaces whose pod logs may be read for task logs; empty allows each namespace that RBAC allows")
}

// source returns where task logs are read from. It is nil when the feature is
// off, and also when ax-server does not run in a Kubernetes cluster, where
// there are no worker pod logs to read; StreamTaskLogs then returns
// Unimplemented.
func (f *taskLogFlags) source() (tasklogs.Source, error) {
	if !f.enable {
		return nil, nil
	}
	if f.maxStreams < 1 {
		return nil, fmt.Errorf("--max-task-log-streams must be at least 1, got %d", f.maxStreams)
	}
	var namespaces []string
	for ns := range strings.SplitSeq(f.namespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			namespaces = append(namespaces, ns)
		}
	}
	logs, err := tasklogs.InCluster(namespaces)
	if errors.Is(err, tasklogs.ErrNotInCluster) {
		slog.Warn("--enable-task-logs is set, but task logs are read from worker pod logs and ax-server is not in a Kubernetes cluster; StreamTaskLogs stays unimplemented", "error", err)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slog.Info("task log streaming is enabled", "maxStreams", f.maxStreams, "namespaces", namespaces)
	return logs, nil
}
