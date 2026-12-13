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

package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// maxLineBytes bounds a single JSON line emitted by a harness. Tool results
// can be large, so this is generous.
const maxLineBytes = 16 << 20

// stderrTailBytes is how much trailing stderr we keep for error reporting.
const stderrTailBytes = 4 << 10

// lineParser converts harness stdout lines into normalized events and keeps
// the state needed to build the final Result.
type lineParser interface {
	parseLine(line []byte) []Event
	result() Result
}

// command describes a single subprocess invocation. Binaries are always
// resolved by the adapter (never taken from API input) and arguments are
// passed directly to execve without a shell, so prompt text cannot be
// interpreted as shell syntax.
type command struct {
	bin   string
	args  []string
	dir   string
	stdin string // runCommand only
	// env is added to the server's environment (overriding same names).
	env map[string]string
}

// stdinWriter serializes lines written to a harness' stdin.
type stdinWriter struct {
	mu     sync.Mutex
	w      io.WriteCloser
	closed bool
}

// marshalLine returns v as a JSON line.
func marshalLine(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (s *stdinWriter) writeJSON(v any) error {
	b, err := marshalLine(v)
	if err != nil {
		return err
	}
	return s.writeRaw(b)
}

// writeRaw writes b, which must end with a newline.
func (s *stdinWriter) writeRaw(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	_, err := s.w.Write(b)
	return err
}

func (s *stdinWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.w.Close()
	}
}

// waitDelay is how long a canceled harness gets to exit after SIGINT, and
// how long a finished harness' leftover children may hold its output open,
// before the whole process group is killed.
var waitDelay = 10 * time.Second

// runCommand executes cmd, streams parsed events to emit and returns the
// result. Cancelling ctx interrupts the harness (SIGINT to its process group,
// then SIGKILL after waitDelay). It is for CLIs that handle one input per
// process; harnesses that keep a process across inputs use startProcess.
//
// The harness runs in its own process group. When it exits, whatever it left
// behind in that group (tool commands, MCP servers, ...) is killed, and the
// harness is always reaped, so no orphaned or zombie processes remain.
func runCommand(ctx context.Context, c command, p lineParser, emit func(Event)) (Result, error) {
	cmd := exec.CommandContext(ctx, c.bin, c.args...)
	cmd.Dir = c.dir
	cmd.Env = environ(os.Environ(), c.env)
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return interruptProcess(cmd) }
	cmd.WaitDelay = waitDelay
	if c.stdin != "" {
		cmd.Stdin = strings.NewReader(c.stdin)
	}
	// stdout goes through an io.Pipe rather than cmd.StdoutPipe: Wait then
	// owns the OS pipe and, via WaitDelay, stops waiting for it even if a
	// leftover child still holds it open. We close pw once Wait returns, so
	// the reader below always sees EOF.
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	stderr := &tailBuffer{max: stderrTailBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("starting %s: %w", c.bin, err)
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		killProcessGroup(cmd) // leftovers of the harness
		pw.Close()
		close(exited)
	}()

	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue // ignore non-JSON noise (banners, warnings)
		}
		for _, ev := range p.parseLine(line) {
			emit(ev)
		}
	}
	scanErr := sc.Err()
	if scanErr != nil {
		// Drain so the harness does not block on a full pipe.
		_, _ = io.Copy(io.Discard, pr)
	}
	<-exited
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		// The harness exited cleanly; only a leftover child kept its
		// output open, and that child has been killed.
		waitErr = nil
	}
	res := p.result()

	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if scanErr != nil {
		return res, fmt.Errorf("reading agent output: %w", scanErr)
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			// The CLI's own stderr is the most useful diagnostic (e.g. "not
			// logged in"). The API is only reachable by the authenticated
			// operator of this machine, so surfacing a bounded tail is OK.
			return res, fmt.Errorf("%s exited with code %d: %s", c.bin, ee.ExitCode(), strings.TrimSpace(stderr.String()))
		}
		return res, waitErr
	}
	return res, nil
}

// tailBuffer is an io.Writer that keeps only the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String returns the tail as valid UTF-8: it ends up in error messages sent
// in protobuf string fields, which reject anything else. A character cut in
// half at the start of the tail is dropped, as are bytes that are not text.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.buf), "")
}

// lookBinary resolves the executable for a harness: an explicit override
// path (from server configuration) wins, otherwise PATH lookup of name.
func lookBinary(override, name string) (string, error) {
	if override != "" {
		return exec.LookPath(override)
	}
	return exec.LookPath(name)
}
