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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/ax/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logsUsageLine is the hint printed with a usage error.
const logsUsageLine = `Usage: ax logs <task-name> -f [-a <atespace>] [-o json]`

const logsUsage = logsUsageLine + `

Follow the output of a running task until the task stops running or you press
Ctrl-C. Only live output is available, so -f is required. Following a task
never resumes it: a suspended task stays suspended.

The ax-server must run with --enable-task-logs.

Flags:
  -f, --follow       Follow the task's output
  -o, --output json  Print one JSON object per line with container, line,
                     and timestamp when available
  --json             Alias for -o json

Examples:
  ax logs task123 -f
  ax logs -a my-atespace task123 -f -o json`

// logsFlags are the arguments of `ax logs`.
type logsFlags struct {
	task   string
	follow bool
	json   bool
	help   bool
}

// parseLogsArgs reads the arguments of `ax logs`. Flags may come before or
// after the task name, which may follow the word "task" as in the other
// commands.
func parseLogsArgs(args []string) (logsFlags, error) {
	var flags logsFlags
	var names []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, hasValue := strings.Cut(arg, "=")
		switch {
		case arg == "-h" || arg == "--help":
			flags.help = true
			return flags, nil
		case arg == "-f" || arg == "--follow":
			flags.follow = true
		case key == "-o" || key == "--output":
			if !hasValue {
				i++
				if i == len(args) {
					return flags, fmt.Errorf("%s requires a value", key)
				}
				value = args[i]
			}
			if value != "json" {
				return flags, fmt.Errorf("unsupported output format %q (expected: json)", value)
			}
			flags.json = true
		case arg == "--json":
			flags.json = true
		case strings.HasPrefix(arg, "-"):
			return flags, fmt.Errorf("unknown flag %q", arg)
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 2 && (names[0] == "task" || names[0] == "tasks") {
		names = names[1:]
	}
	switch len(names) {
	case 0:
		return flags, errors.New("missing task name")
	case 1:
		flags.task = names[0]
	default:
		return flags, fmt.Errorf("want one task name, got %q", names)
	}
	if !flags.follow {
		return flags, errors.New("ax logs shows only live output; add -f to follow the task")
	}
	return flags, nil
}

// runLogsCommand is `ax logs`: it follows the task until it stops running or
// the user interrupts the command.
func runLogsCommand(serverURL, atespace string, flags logsFlags) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runLogs(ctx, serverURL, atespace, flags, os.Stdout, os.Stderr)
}

// logLine is one line of `ax logs -o json`.
type logLine struct {
	Timestamp string `json:"timestamp,omitempty"`
	Container string `json:"container"`
	Line      string `json:"line"`
}

// runLogs follows a task's output until the task stops running or ctx ends.
// The task's lines go to stdout and nothing else does; what the command has
// to say itself goes to stderr.
func runLogs(ctx context.Context, serverURL, atespace string, flags logsFlags, stdout, stderr io.Writer) error {
	ax, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	for line, err := range client.TaskLogs(ctx, ax, atespace, flags.task) {
		if err != nil {
			if ctx.Err() != nil {
				// The user stopped following.
				return nil
			}
			if status.Code(err) == codes.Unimplemented {
				return errors.New("this ax-server does not serve task logs; an operator turns them on with --enable-task-logs")
			}
			return fmt.Errorf("following task logs: %w", err)
		}
		if flags.json {
			record := logLine{Container: line.GetContainer(), Line: line.GetLine()}
			if ts := line.GetTimestamp(); ts != nil {
				record.Timestamp = ts.AsTime().Format(time.RFC3339Nano)
			}
			err = encoder.Encode(record)
		} else {
			_, err = fmt.Fprintln(stdout, line.GetLine())
		}
		if err != nil {
			return fmt.Errorf("writing output: %w", err)
		}
	}
	fmt.Fprintf(stderr, "task %q is no longer running; the log stream ended\n", flags.task)
	return nil
}
