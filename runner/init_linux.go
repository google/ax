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
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// RunAsInit runs a minimal init process when called as PID 1 inside a Linux
// container, and returns immediately otherwise.
//
// On Linux, PID 1 inherits all orphaned descendants and is responsible for
// reaping them; without a reaper, background commands or timed-out setup
// processes accumulate as zombies until the container hits its PID limit.
//
// When running as PID 1, RunAsInit re-executes the current binary as a child
// process (inheriting its arguments, environment, and standard streams),
// forwards signals to that child, reaps all exited children, and exits with
// the child's status once the child terminates. Running the reaper in a
// dedicated parent process prevents wait4(-1) from racing with os/exec in
// [Run]. Call RunAsInit at the start of main.
func RunAsInit() {
	if os.Getpid() != 1 {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ax-runner: finding own executable: %v\n", err)
		os.Exit(1)
	}
	os.Exit(superviseInit(exe, os.Args, os.Environ()))
}

// initForwardedSignals are forwarded from the PID 1 init process to the child runner.
var initForwardedSignals = []os.Signal{
	syscall.SIGTERM,
	syscall.SIGINT,
	syscall.SIGHUP,
	syscall.SIGQUIT,
	syscall.SIGUSR1,
	syscall.SIGUSR2,
}

// superviseInit launches path with argv and env as a child process, forwards
// initForwardedSignals to it, and reaps all exited child processes until the
// child terminates. It returns the child's exit code, or 128 + signal number
// if terminated by a signal.
func superviseInit(path string, argv, env []string) int {
	// Subscribe before starting the child so neither an immediate exit nor an
	// early signal can be missed.
	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, append([]os.Signal{syscall.SIGCHLD}, initForwardedSignals...)...)
	defer signal.Stop(sigs)

	child, err := os.StartProcess(path, argv, &os.ProcAttr{
		Env:   env,
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ax-runner: starting runner: %v\n", err)
		return 1
	}

	for sig := range sigs {
		if sig != syscall.SIGCHLD {
			_ = child.Signal(sig)
		}
		// Reap after every signal: os/signal drops signals if sigs is full,
		// so a SIGCHLD for the child's exit could otherwise be missed.
		if ws, exited := reapChildren(child.Pid); exited {
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return ws.ExitStatus()
		}
	}
	return 1
}

// reapChildren reaps all currently exited child processes and reports whether
// pid was among them. Because SIGCHLD signals can coalesce, it drains all
// exited children before returning.
func reapChildren(pid int) (syscall.WaitStatus, bool) {
	var childStatus syscall.WaitStatus
	childExited := false
	for {
		var ws syscall.WaitStatus
		reaped, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || reaped <= 0 {
			return childStatus, childExited
		}
		if reaped == pid {
			childStatus, childExited = ws, true
		}
	}
}
