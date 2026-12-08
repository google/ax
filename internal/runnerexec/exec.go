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

// Package runnerexec defines the NDJSON wire types for POST /runner/v1alpha1/exec
// between ax-server and ax-runner.
package runnerexec

// Chunk types emitted by POST /runner/v1alpha1/exec.
const (
	ChunkStdout    = "stdout"
	ChunkStderr    = "stderr"
	ChunkKeepalive = "keepalive"
	ChunkExit      = "exit"
)

// Request asks ax-runner to execute one command inside the running sandbox.
type Request struct {
	Command        []string          `json:"command"`
	Stdin          string            `json:"stdin,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	// WaitURL, if set, is polled locally (GET expecting 2xx) for up to 5s before
	// starting Command, so a background bootstrap daemon (such as a local proxy)
	// is guaranteed to be listening.
	WaitURL string `json:"wait_url,omitempty"`
}

// Chunk is one newline-delimited JSON frame streamed back by ax-runner.
type Chunk struct {
	Type     string `json:"type"`
	Data     string `json:"data,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`
}
