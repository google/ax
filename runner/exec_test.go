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

package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

func TestRunnerExec_StreamsStdinStdoutStderrAndExitCode(t *testing.T) {
	wsDir := t.TempDir()
	task := &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: "exec-test"},
		Spec: &v1alpha1.TaskSpec{
			Env: []*v1alpha1.EnvVar{{Name: "FROM_TASK", Value: "hello-task"}},
		},
	}

	handler := newExecHandler(task, wsDir, "http://127.0.0.1:8099", nil, false)
	metaSrv := metadata.NewServer(0, task, nil, metadata.ServerOptions{WorkspacePath: wsDir})
	metaSrv.SetExecHandler(handler)

	// Run directly against httptest.ResponseRecorder via handler.
	reqBody, err := json.Marshal(runnerexec.Request{
		Command: []string{"/bin/sh", "-c", `read line; echo "out:$line:$FROM_TASK:$FROM_REQ"; echo "err:warn" >&2`},
		Stdin:   "ping-stdin\n",
		Env:     map[string]string{"FROM_REQ": "req-val"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, v1alpha1.RunnerExecPath, bytes.NewReader(reqBody))
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}

	var stdout, stderr strings.Builder
	var sawExit bool
	exitCode := -99
	sc := bufio.NewScanner(rec.Body)
	for sc.Scan() {
		var chunk runnerexec.Chunk
		if err := json.Unmarshal(sc.Bytes(), &chunk); err != nil {
			t.Fatalf("decoding chunk %q: %v", sc.Text(), err)
		}
		switch chunk.Type {
		case runnerexec.ChunkStdout:
			stdout.WriteString(chunk.Data)
		case runnerexec.ChunkStderr:
			stderr.WriteString(chunk.Data)
		case runnerexec.ChunkExit:
			sawExit = true
			exitCode = chunk.ExitCode
		}
	}
	if !sawExit || exitCode != 0 {
		t.Fatalf("sawExit=%v exitCode=%d", sawExit, exitCode)
	}
	if got := strings.TrimSpace(stdout.String()); got != "out:ping-stdin:hello-task:req-val" {
		t.Errorf("stdout = %q, want %q", got, "out:ping-stdin:hello-task:req-val")
	}
	if got := strings.TrimSpace(stderr.String()); got != "err:warn" {
		t.Errorf("stderr = %q, want %q", got, "err:warn")
	}
}

func TestRunnerExec_NonZeroExitCode(t *testing.T) {
	wsDir := t.TempDir()
	handler := newExecHandler(&v1alpha1.Task{}, wsDir, "", nil, false)
	reqBody, _ := json.Marshal(runnerexec.Request{
		Command: []string{"/bin/sh", "-c", "echo boom >&2; exit 42"},
	})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodPost, v1alpha1.RunnerExecPath, bytes.NewReader(reqBody)))

	var exitChunk runnerexec.Chunk
	sc := bufio.NewScanner(rec.Body)
	for sc.Scan() {
		var c runnerexec.Chunk
		if err := json.Unmarshal(sc.Bytes(), &c); err == nil && c.Type == runnerexec.ChunkExit {
			exitChunk = c
		}
	}
	if exitChunk.Type != runnerexec.ChunkExit || exitChunk.ExitCode != 42 {
		t.Fatalf("exitChunk = %+v, want exit_code=42", exitChunk)
	}
}
