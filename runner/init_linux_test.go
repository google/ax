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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// prSetChildSubreaper is PR_SET_CHILD_SUBREAPER from <linux/prctl.h>.
const prSetChildSubreaper = 36

// initHelperEnv instructs the test binary to run as an isolated init helper
// process so wait4(-1) cannot interfere with subprocesses started by other tests.
const initHelperEnv = "AX_RUNNER_INIT_TEST_HELPER"

func init() {
	if script := os.Getenv(initHelperEnv); script != "" {
		os.Exit(initHelper(script))
	}
}

// initHelper simulates PID 1 using PR_SET_CHILD_SUBREAPER so orphaned
// descendants are reparented to it. It runs script under superviseInit and
// prints the child's exit code along with any remaining zombie or unreaped
// child counts.
func initHelper(script string) int {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		fmt.Println("prctl:", errno)
		return 1
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		fmt.Println("lookpath sh:", err)
		return 1
	}
	code := superviseInit(shPath, []string{"sh", "-c", script}, os.Environ())
	var ws syscall.WaitStatus
	unreaped := 0
	if pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil); err != syscall.ECHILD || pid > 0 {
		unreaped = 1
	}
	fmt.Printf("code=%d zombies=%d unreaped=%d\n", code, zombieChildren(os.Getpid()), unreaped)
	return 0
}

// zombieChildren counts the zombie processes whose parent is ppid.
func zombieChildren(ppid int) int {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	n := 0
	for _, p := range stats {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may contain spaces.
		idx := bytes.LastIndexByte(data, ')')
		if idx < 0 || idx+1 >= len(data) {
			continue
		}
		fields := strings.Fields(string(data[idx+1:]))
		if len(fields) < 2 {
			continue
		}
		if parent, _ := strconv.Atoi(fields[1]); parent == ppid && fields[0] == "Z" {
			n++
		}
	}
	return n
}

func runInitHelper(t *testing.T, script string, signal syscall.Signal) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(),
		initHelperEnv+"="+script,
		// Under -race, every exiting helper process otherwise sleeps 1s.
		"GORACE=atexit_sleep_ms=0",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var lastLine string
	signaled := false
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if signal != 0 && !signaled && line == "ready" {
			signaled = true
			if err := cmd.Process.Signal(signal); err != nil {
				t.Fatalf("signaling init helper: %v", err)
			}
			continue
		}
		lastLine = line
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading init helper stdout: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("init helper: %v\nstderr:\n%s", err, &stderr)
	}
	if signal != 0 && !signaled {
		t.Fatalf("init helper exited without printing ready; lastLine=%q stderr=%q", lastLine, stderr.String())
	}
	return lastLine
}

func TestSuperviseInit_ReapsOrphans(t *testing.T) {
	// Each inner shell exits immediately, reparenting its background sleep to init.
	script := "for i in 1 2 3 4 5 6 7 8 9 10; do sh -c 'sleep 0.05 &'; done; sleep 0.5; exit 3"
	if got, want := runInitHelper(t, script, 0), "code=3 zombies=0 unreaped=0"; got != want {
		t.Errorf("init output = %q, want %q", got, want)
	}
}

func TestSuperviseInit_ForwardsSignals(t *testing.T) {
	script := "trap 'exit 7' TERM; echo ready; while :; do sleep 0.1; done"
	if got, want := runInitHelper(t, script, syscall.SIGTERM), "code=7 zombies=0 unreaped=0"; got != want {
		t.Errorf("init output after SIGTERM = %q, want %q", got, want)
	}
}

func TestSuperviseInit_ReportsSignalExit(t *testing.T) {
	if got, want := runInitHelper(t, "kill -KILL $$", 0), "code=137 zombies=0 unreaped=0"; got != want {
		t.Errorf("init output = %q, want %q", got, want)
	}
}
