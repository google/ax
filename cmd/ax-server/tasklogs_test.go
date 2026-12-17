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
	"flag"
	"testing"

	"github.com/google/ax/internal/server"
)

func parseTaskLogFlags(t *testing.T, args ...string) *taskLogFlags {
	t.Helper()
	var f taskLogFlags
	fs := flag.NewFlagSet("ax-server", flag.ContinueOnError)
	f.register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return &f
}

func TestTaskLogFlags(t *testing.T) {
	// Outside a cluster there are no worker pod logs.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")

	f := parseTaskLogFlags(t)
	if f.enable {
		t.Error("task logs are enabled with no flag, want them off by default")
	}
	if f.maxStreams != server.DefaultMaxTaskLogStreams {
		t.Errorf("--max-task-log-streams defaults to %d, want %d", f.maxStreams, server.DefaultMaxTaskLogStreams)
	}
	if source, err := f.source(); source != nil || err != nil {
		t.Errorf("source() = (%v, %v) with task logs off, want (nil, nil)", source, err)
	}

	// Enabled where there is nothing to read from: the server still starts,
	// and the RPC stays unimplemented.
	f = parseTaskLogFlags(t, "--enable-task-logs", "--task-logs-namespaces=ate-workers, default")
	if source, err := f.source(); source != nil || err != nil {
		t.Errorf("source() = (%v, %v) outside a cluster, want (nil, nil)", source, err)
	}

	f = parseTaskLogFlags(t, "--enable-task-logs", "--max-task-log-streams=0")
	if _, err := f.source(); err == nil {
		t.Error("source() accepted --max-task-log-streams=0")
	}
}
