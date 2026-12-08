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

package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

// ExecResult summarizes the outcome of a single POST /runner/v1alpha1/exec call.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Error    string
}

// ExecActor invokes POST /runner/v1alpha1/exec on a running task's ax-runner
// through atenet-router. It streams NDJSON chunks to onChunk (if non-nil) and
// returns the accumulated stdout, stderr, and exit status.
func (m *TaskManager) ExecActor(ctx context.Context, atespace, actor string, req *runnerexec.Request, onChunk func(runnerexec.Chunk)) (*ExecResult, error) {
	if m.RouterURL == "" {
		return nil, errNoRouter
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encoding exec request: %w", err)
	}

	// Build a streaming client sharing m.httpClient's transport (with mTLS to
	// atenet-router) but without the 2s probe Timeout; ctx bounds the turn.
	streamClient := &http.Client{Transport: m.httpClient.Transport}

	var resp *http.Response
	// Retry briefly on 503 right after Resume in case the runner is still
	// registering its exec handler or Envoy endpoints are converging.
	deadline := time.Now().Add(10 * time.Second)
	for {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.RouterURL+v1alpha1.RunnerExecPath, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("building exec request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("ate-target-actor", atespace+"/"+actor)
		resp, err = streamClient.Do(httpReq)
		if err == nil && resp.StatusCode == http.StatusServiceUnavailable && time.Now().Before(deadline) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("calling runner exec on %s/%s: %w", atespace, actor, err)
		}
		break
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxRunnerReplyBytes))
		return nil, fmt.Errorf("runner exec on %s/%s failed: HTTP %d: %s", atespace, actor, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var stdoutBuf, stderrBuf strings.Builder
	res := &ExecResult{}
	sawExit := false

	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var chunk runnerexec.Chunk
			if err := json.Unmarshal(trimmed, &chunk); err != nil {
				return nil, fmt.Errorf("decoding runner exec chunk: %w", err)
			}
			switch chunk.Type {
			case runnerexec.ChunkStdout:
				stdoutBuf.WriteString(chunk.Data)
			case runnerexec.ChunkStderr:
				stderrBuf.WriteString(chunk.Data)
			case runnerexec.ChunkExit:
				sawExit = true
				res.ExitCode = chunk.ExitCode
				res.Error = chunk.Error
			}
			if onChunk != nil {
				onChunk(chunk)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("reading runner exec stream: %w", readErr)
		}
	}

	res.Stdout = stdoutBuf.String()
	res.Stderr = stderrBuf.String()
	if !sawExit {
		return res, errors.New("runner exec stream ended without exit frame")
	}
	return res, nil
}
