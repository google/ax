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

//go:build unix

package harness

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunCommandStreamsAndParses(t *testing.T) {
	script := `echo 'not json'; echo '{"type":"thread.started","thread_id":"t1"}'; ` +
		`echo '{"type":"item.completed","item":{"type":"agent_message","text":"hello"}}'; ` +
		`echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}'`
	var got []Event
	res, err := runCommand(context.Background(), command{bin: "/bin/sh", args: []string{"-c", script}, dir: t.TempDir()},
		&codexParser{}, func(e Event) { got = append(got, e) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hello" || res.NativeSessionID != "t1" || len(got) != 3 {
		t.Fatalf("res=%+v events=%d", res, len(got))
	}
}

func TestRunCommandExitError(t *testing.T) {
	_, err := runCommand(context.Background(), command{bin: "/bin/sh", args: []string{"-c", "echo 'not logged in' >&2; exit 3"}},
		&codexParser{}, func(Event) {})
	if err == nil || !strings.Contains(err.Error(), "not logged in") || !strings.Contains(err.Error(), "code 3") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunCommandCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runCommand(ctx, command{bin: "/bin/sh", args: []string{"-c", "sleep 30"}}, &codexParser{}, func(Event) {})
	if err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancel did not interrupt the process promptly")
	}
}

func TestRunCommandEnv(t *testing.T) {
	t.Setenv("UNIHARNESS_TEST_SERVER_VAR", "server")
	script := `printf '{"type":"item.completed","item":{"type":"agent_message","text":"%s %s"}}\n' "$UNIHARNESS_TEST_SERVER_VAR" "$UNIHARNESS_TEST_SESSION_VAR"`
	res, err := runCommand(context.Background(), command{bin: "/bin/sh", args: []string{"-c", script},
		env: map[string]string{"UNIHARNESS_TEST_SERVER_VAR": "overridden", "UNIHARNESS_TEST_SESSION_VAR": "session"}},
		&codexParser{}, func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "overridden session" {
		t.Fatalf("text = %q", res.Text)
	}
}

// alive reports whether the process whose pid is in file is still running.
func alive(t *testing.T, file string) bool {
	t.Helper()
	var pid int
	for range 50 { // the script writes the file in the background
		b, _ := os.ReadFile(file)
		if pid, _ = strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid <= 0 {
		t.Fatalf("no pid in %s", file)
	}
	for range 100 { // give the kill a moment to land
		if syscall.Kill(pid, 0) != nil {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func TestRunCommandReapsLeftoverChildren(t *testing.T) {
	// The agent exits but leaves a tool process behind that still holds
	// its stdout. The run must finish and the leftover must be killed.
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 300 * time.Millisecond
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `sleep 300 & echo $! > ` + pidFile + `; ` +
		`echo '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'`
	done := make(chan struct{})
	var res Result
	var err error
	go func() {
		defer close(done)
		res, err = runCommand(context.Background(), command{bin: "/bin/sh", args: []string{"-c", script}}, &codexParser{}, func(Event) {})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish while a leftover child held stdout")
	}
	if err != nil || res.Text != "done" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if alive(t, pidFile) {
		t.Fatal("leftover child process was not killed")
	}
}

func TestRunCommandCancelKillsProcessGroup(t *testing.T) {
	// The agent ignores SIGINT and has a child: cancel must still end both.
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 300 * time.Millisecond
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `trap '' INT; sleep 300 & echo $! > ` + pidFile + `; while :; do sleep 1; done`
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runCommand(ctx, command{bin: "/bin/sh", args: []string{"-c", script}}, &codexParser{}, func(Event) {})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled run did not finish")
	}
	if alive(t, pidFile) {
		t.Fatal("child process survived cancellation")
	}
}

func TestProcessStdinWriteErrorReaps(t *testing.T) {
	// If writing an input fails, the process must still be killed and
	// reaped rather than left behind.
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 300 * time.Millisecond
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `trap '' INT; sleep 300 & echo $! > ` + pidFile + `; exec 0<&-; while :; do sleep 1; done`
	lp, err := startProcess(command{bin: "/bin/sh", args: []string{"-c", script}}, &claudeParser{})
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 1<<20) // larger than a pipe buffer
	if _, err := lp.Send(context.Background(), Request{Prompt: big}, func(Event) {}); err == nil {
		t.Fatal("expected a stdin write error")
	}
	select {
	case <-lp.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("process was not reaped")
	}
	if alive(t, pidFile) {
		t.Fatal("process group survived a stdin write error")
	}
}
