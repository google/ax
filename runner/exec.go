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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

const (
	// maxExecRequestBytes caps the JSON body accepted by POST /runner/v1alpha1/exec.
	// Sized above coreagentwire.MaxEnvelopeBytes (16 MiB) so multi-turn history fits.
	maxExecRequestBytes = 20 << 20
	execKeepalivePeriod = 10 * time.Second
)

func newExecHandler(task *v1alpha1.Task, wsPath, metadataURL string, filesEnv []string, drop bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req runnerexec.Request
		dec := json.NewDecoder(io.LimitReader(r.Body, maxExecRequestBytes))
		if err := dec.Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("decoding exec request: %v", err), http.StatusBadRequest)
			return
		}
		if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
			http.Error(w, "command must not be empty", http.StatusBadRequest)
			return
		}

		execCtx := r.Context()
		var cancel context.CancelFunc
		if req.TimeoutSeconds > 0 {
			execCtx, cancel = context.WithTimeout(execCtx, time.Duration(req.TimeoutSeconds)*time.Second)
			defer cancel()
		}

		if req.WaitURL != "" {
			waitForLocalURL(execCtx, req.WaitURL, 5*time.Second)
		}

		cmd := exec.Command(req.Command[0], req.Command[1:]...)
		cmd.Dir = cmp.Or(req.Cwd, wsPath)
		env := append(commandEnv(task, metadataURL, wsPath), filesEnv...)
		for k, v := range req.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if drop {
			ensureWritableForUser(wsPath, unprivilegedUID, unprivilegedGID)
			cmd.SysProcAttr.Credential = &syscall.Credential{Uid: unprivilegedUID, Gid: unprivilegedGID}
			if !hasTaskEnv(task, "HOME") {
				if _, ok := req.Env["HOME"]; !ok {
					if home := os.Getenv("HOME"); home == "" || home == "/root" {
						cmd.Env = append(cmd.Env, "HOME="+wsPath)
					}
				}
			}
		}
		if req.Stdin != "" {
			cmd.Stdin = strings.NewReader(req.Stdin)
		}

		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			http.Error(w, fmt.Sprintf("creating stdout pipe: %v", err), http.StatusInternalServerError)
			return
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			http.Error(w, fmt.Sprintf("creating stderr pipe: %v", err), http.StatusInternalServerError)
			return
		}
		if err := cmd.Start(); err != nil {
			http.Error(w, fmt.Sprintf("starting command %v: %v", req.Command, err), http.StatusInternalServerError)
			return
		}
		slog.Info("started runner exec command", "pid", cmd.Process.Pid, "command", req.Command)

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}

		var writeMu sync.Mutex
		enc := json.NewEncoder(w)
		emit := func(c runnerexec.Chunk) {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = enc.Encode(c)
			if flusher != nil {
				flusher.Flush()
			}
		}

		doneCh := make(chan struct{})
		go func() {
			ticker := time.NewTicker(execKeepalivePeriod)
			defer ticker.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-execCtx.Done():
					return
				case <-ticker.C:
					emit(runnerexec.Chunk{Type: runnerexec.ChunkKeepalive})
				}
			}
		}()

		var pipesWG sync.WaitGroup
		streamPipe := func(pipe io.ReadCloser, kind string) {
			defer pipesWG.Done()
			buf := make([]byte, 32*1024)
			for {
				n, readErr := pipe.Read(buf)
				if n > 0 {
					emit(runnerexec.Chunk{Type: kind, Data: string(buf[:n])})
				}
				if readErr != nil {
					return
				}
			}
		}
		pipesWG.Add(2)
		go streamPipe(stdoutPipe, runnerexec.ChunkStdout)
		go streamPipe(stderrPipe, runnerexec.ChunkStderr)

		waitDone := make(chan error, 1)
		go func() {
			pipesWG.Wait()
			waitDone <- cmd.Wait()
		}()

		var waitErr error
		select {
		case waitErr = <-waitDone:
		case <-execCtx.Done():
			waitErr = stopCommand(cmd, waitDone)
		}
		close(doneCh)

		exitCode := 0
		var errMsg string
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
			errMsg = waitErr.Error()
		}
		emit(runnerexec.Chunk{
			Type:     runnerexec.ChunkExit,
			ExitCode: exitCode,
			Error:    errMsg,
		})
	}
}

func waitForLocalURL(ctx context.Context, rawURL string, maxWait time.Duration) {
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	for {
		req, err := http.NewRequestWithContext(waitCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return
			}
		}
		select {
		case <-waitCtx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}
