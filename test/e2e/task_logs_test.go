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

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logTaskManifest is a Task whose command writes to stdout. The script is a
// YAML block scalar, so it may hold quotes.
const logTaskManifest = `apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: {{.Name}}
  atespace: {{.Atespace}}
spec:
  profile:
    image: {{taskImage}}
  commands:
  - sh
  - -c
  - |
    {{.Script}}
`

// tickScript writes a numbered line each second, with the given tag.
func tickScript(tag string) string {
	return `i=0; while true; do i=$((i+1)); echo "` + tag + ` $i"; sleep 1; done`
}

// createLogTask creates a suspended Task that runs script when it is resumed.
func createLogTask(t *testing.T, ns, name, script string) {
	t.Helper()
	env.deleteOnCleanup(t, ns, "task", name)
	env.create(t, ns, renderYAML(t, logTaskManifest, map[string]string{"Name": name, "Atespace": ns, "Script": script}))
}

type taskLogStream = grpc.ServerStreamingClient[v1alpha1.StreamTaskLogsResponse]

// followTaskLogs opens a log stream that lives for at most timeout.
func followTaskLogs(t *testing.T, ns, name string, timeout time.Duration) taskLogStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	stream, err := env.AXClient.StreamTaskLogs(ctx, &v1alpha1.StreamTaskLogsRequest{Name: name, Atespace: ns})
	if err != nil {
		t.Fatalf("StreamTaskLogs(%s/%s): %v", ns, name, err)
	}
	return stream
}

// recvUntil reads the stream until match accepts a line, or one of
// matchResponse accepts a response, and returns that response.
func recvUntil(t *testing.T, stream taskLogStream, what string, match func(line string) bool, matchResponse ...func(*v1alpha1.StreamTaskLogsResponse) bool) *v1alpha1.StreamTaskLogsResponse {
	t.Helper()
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream ended with %v before %s", err, what)
		}
		if resp.GetContainer() == "" || resp.GetTimestamp() == nil {
			t.Fatalf("response has container %q and timestamp %v, want both set: %q", resp.GetContainer(), resp.GetTimestamp(), resp.GetLine())
		}
		// The worker's identity labels must not reach the client.
		if strings.Contains(resp.GetLine(), "ate.actor.uid") {
			t.Fatalf("line holds the worker's labels: %q", resp.GetLine())
		}
		if match(resp.GetLine()) {
			return resp
		}
		for _, m := range matchResponse {
			if m(resp) {
				return resp
			}
		}
	}
}

// wantCleanEnd reads the stream until it ends, and fails unless it ends
// without an error.
func wantCleanEnd(t *testing.T, stream taskLogStream, what string) {
	t.Helper()
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatalf("%s: stream ended with %v, want a clean end", what, err)
		}
	}
}

func workerPod(actor *ateapipb.Actor) string {
	worker := actor.GetStatus().GetWorkerAssignment()
	return worker.GetWorkerNamespace() + "/" + worker.GetWorkerPod()
}

// TestE2E_TaskLogs follows a task's output across its lifecycle: a suspended
// task is refused and stays suspended, a running task streams its own lines,
// a suspend ends the stream cleanly, and a new stream follows the task on the
// worker that it resumes on.
func TestE2E_TaskLogs(t *testing.T) {
	ns, name := defaultAtespace, uniqueName("task-logs")
	createLogTask(t, ns, name, tickScript("AX-LIVE-LOG"))

	// 1. A suspended task has no stream, and the request does not wake it.
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
	refused := followTaskLogs(t, ns, name, 15*time.Second)
	_, err := refused.Recv()
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("log request for a suspended task: got %v, want FailedPrecondition", err)
	}
	time.Sleep(2 * time.Second)
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
	t.Logf("suspended task: request refused with %v", status.Code(err))
	t.Logf("suspended task: 2 s later the actor is still SUSPENDED")

	// 2. A running task streams its lines, with the host's time and the
	// container's name, and without the worker's envelope.
	env.mustRunAX(t, ns, "resume", "task", name)
	first := env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)
	stream := followTaskLogs(t, ns, name, 2*time.Minute)
	for range 3 {
		resp := recvUntil(t, stream, "a live line", func(line string) bool { return strings.HasPrefix(line, "AX-LIVE-LOG ") })
		if age := time.Since(resp.GetTimestamp().AsTime()); age < -time.Minute || age > time.Minute {
			t.Errorf("timestamp %v is %v from now, want the time the line was written", resp.GetTimestamp().AsTime(), age)
		}
		t.Logf("%s [%s] %s", resp.GetTimestamp().AsTime().Format(time.RFC3339Nano), resp.GetContainer(), resp.GetLine())
	}

	// 3. A suspend ends the stream without an error, and the stream leaves
	// the task suspended.
	env.mustRunAX(t, ns, "suspend", "task", name)
	wantCleanEnd(t, stream, "after the suspend")
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
	t.Logf("ax suspend: the stream ended without an error, and the actor is SUSPENDED")

	// 4. A new stream follows the task where it resumes. Substrate chooses
	// the worker, so resume a few times to see a move.
	moved := false
	for attempt := 1; attempt <= 5 && !moved; attempt++ {
		env.mustRunAX(t, ns, "resume", "task", name)
		actor := env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)
		if actor.GetMetadata().GetUid() != first.GetMetadata().GetUid() {
			t.Fatalf("actor UID changed from %s to %s across a suspend", first.GetMetadata().GetUid(), actor.GetMetadata().GetUid())
		}
		moved = workerPod(actor) != workerPod(first)
		stream = followTaskLogs(t, ns, name, 2*time.Minute)
		recvUntil(t, stream, "a line after the resume", func(line string) bool { return strings.HasPrefix(line, "AX-LIVE-LOG ") })
		t.Logf("resume %d: a new stream follows the actor on %s (it first ran on %s)", attempt, workerPod(actor), workerPod(first))
		env.mustRunAX(t, ns, "suspend", "task", name)
		wantCleanEnd(t, stream, "after the suspend")
	}
	if !moved {
		t.Logf("NOTE: Substrate resumed the task on its first worker each time, so no worker move was observed")
	}
}

// TestE2E_TaskLogsQuietWorker follows a task that writes nothing for longer
// than 10 seconds. The stream must stay open and deliver the next line.
func TestE2E_TaskLogsQuietWorker(t *testing.T) {
	const quiet = 15 * time.Second
	ns, name := defaultAtespace, uniqueName("task-logs-quiet")
	createLogTask(t, ns, name, `sleep 20; echo AX-QUIET-OVER; exec sleep 300`)
	env.mustRunAX(t, ns, "resume", "task", name)
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)

	opened := time.Now()
	stream := followTaskLogs(t, ns, name, 2*time.Minute)
	recvUntil(t, stream, "the line after the quiet time", func(line string) bool { return line == "AX-QUIET-OVER" })
	waited := time.Since(opened)
	if waited < quiet-5*time.Second {
		t.Fatalf("the line came after %v, so the stream was not quiet for longer than 10 s", waited)
	}
	t.Logf("stream stayed open for %v with no output, then delivered the line", waited.Round(time.Second))
}

// TestE2E_TaskLogsLongLine checks that a line of 2 MiB does not end the
// stream. A v1.1.0 worker splits such a line into records of 32 KiB, so the
// reader's 1 MiB limit is not reached here; internal/tasklogs tests that.
func TestE2E_TaskLogsLongLine(t *testing.T) {
	ns, name := defaultAtespace, uniqueName("task-logs-long")
	createLogTask(t, ns, name, `sleep 8; head -c 2097152 /dev/zero | tr '\0' x; echo; echo AX-AFTER-LONG-LINE; exec sleep 300`)
	env.mustRunAX(t, ns, "resume", "task", name)
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)

	stream := followTaskLogs(t, ns, name, 2*time.Minute)
	longBytes := 0
	recvUntil(t, stream, "the line after the long one", func(line string) bool {
		if strings.HasPrefix(line, "xxxx") {
			longBytes += len(line)
		}
		return line == "AX-AFTER-LONG-LINE"
	})
	t.Logf("received %d bytes of the long line, then the next line", longBytes)
	if longBytes == 0 {
		t.Error("received nothing of the long line")
	}
}

// TestE2E_TaskLogsOtherActor follows a task while another actor on the same
// worker writes 2 MiB lines. The stream must stay open and show none of the
// other actor's output. A v1.1.0 worker splits such a line into records of
// 32 KiB, so the reader's 1 MiB limit is not reached here;
// internal/tasklogs tests that.
func TestE2E_TaskLogsOtherActor(t *testing.T) {
	ns := defaultAtespace
	noisy := uniqueName("task-logs-noisy")
	createLogTask(t, ns, noisy, `while true; do head -c 2097152 /dev/zero | tr '\0' x; echo; echo AX-NOISY-DONE; sleep 2; done`)
	env.mustRunAX(t, ns, "resume", "task", noisy)
	worker := workerPod(env.getActor(t, ns, noisy, ateapipb.ActorState_ACTOR_STATE_RUNNING))

	// Substrate chooses the worker of each task. Start tasks, and leave them
	// running, until one shares the noisy task's worker.
	viewer := ""
	for attempt := 1; attempt <= 20 && viewer == ""; attempt++ {
		name := uniqueName("task-logs-viewer")
		createLogTask(t, ns, name, tickScript("AX-VIEWER"))
		env.mustRunAX(t, ns, "resume", "task", name)
		if workerPod(env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)) == worker {
			viewer = name
			t.Logf("task %d shares worker %s with the task that writes 2 MiB lines", attempt, worker)
		}
	}
	if viewer == "" {
		t.Skipf("Substrate put none of 20 tasks on worker %s, so no stream had another actor's long lines to skip", worker)
	}

	stream := followTaskLogs(t, ns, viewer, 2*time.Minute)
	recvUntil(t, stream, "a line of the followed task", func(line string) bool { return strings.HasPrefix(line, "AX-VIEWER ") })

	// The other task's own stream shows when it has written two more long
	// lines, both while the first stream was open.
	other := followTaskLogs(t, ns, noisy, 2*time.Minute)
	longBytes, bursts := 0, 0
	last := recvUntil(t, other, "two long lines of the other task", func(line string) bool {
		if strings.HasPrefix(line, "xxxx") {
			longBytes += len(line)
		}
		if line == "AX-NOISY-DONE" {
			bursts++
		}
		return bursts == 3
	})

	// The followed task's stream is still open after them, and holds only
	// its own lines.
	lines := 0
	recvUntil(t, stream, "a line written after the other task's long lines", func(line string) bool {
		if strings.Contains(line, "xxxx") || strings.Contains(line, "AX-NOISY") {
			t.Fatalf("the stream of %s shows the output of %s: %.80q", viewer, noisy, line)
		}
		lines++
		return false
	}, func(resp *v1alpha1.StreamTaskLogsResponse) bool {
		return strings.HasPrefix(resp.GetLine(), "AX-VIEWER ") && resp.GetTimestamp().AsTime().After(last.GetTimestamp().AsTime())
	})
	t.Logf("the other task wrote %d bytes in long lines; the followed task's stream stayed open and delivered %d lines, all its own", longBytes, lines)
}

// TestE2E_TaskLogsRecreatedTask deletes a task and creates another under its
// name while a stream follows the first. A stream follows one actor: it ends
// with Aborted when it finds the new actor, and a new stream shows only the
// new actor's output.
func TestE2E_TaskLogsRecreatedTask(t *testing.T) {
	ns, name := defaultAtespace, uniqueName("task-logs-reuse")
	create := func(tag string) error {
		_, err := env.runAX(ns, "create", "-f", writeManifest(t, renderYAML(t, logTaskManifest,
			map[string]string{"Name": name, "Atespace": ns, "Script": tickScript(tag)})))
		return err
	}
	env.deleteOnCleanup(t, ns, "task", name)
	if err := create("AX-ACTOR-0"); err != nil {
		t.Fatalf("creating the task: %v", err)
	}

	// The server reads the actor once per second, counted from the start of
	// the stream. It ends the stream cleanly when a read finds the actor
	// being deleted or gone, and with Aborted when a read finds another
	// actor. So the delete and the create must both fall between two reads:
	// start them just after one. A slow delete can still miss, so try a few
	// times.
	const attempts = 5
	aborted := false
	generation := 0
	for attempt := 1; attempt <= attempts && !aborted; attempt++ {
		tag := "AX-ACTOR-" + strconv.Itoa(generation)
		env.mustRunAX(t, ns, "resume", "task", name)
		oldUID := env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING).GetMetadata().GetUid()
		opened := time.Now()
		old := followTaskLogs(t, ns, name, 3*time.Minute)
		recvUntil(t, old, "a line of the actor", func(line string) bool { return strings.HasPrefix(line, tag+" ") })

		sinceRead := (time.Since(opened) - 150*time.Millisecond) % time.Second
		time.Sleep(time.Second - sinceRead)
		started := time.Now()
		env.mustRunAX(t, ns, "delete", "task", name)
		generation++
		if err := poll(2*time.Minute, 50*time.Millisecond, func() error { return create("AX-ACTOR-" + strconv.Itoa(generation)) }); err != nil {
			t.Fatalf("creating the task again: %v", err)
		}
		replaced := time.Since(started)
		if newUID := env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED).GetMetadata().GetUid(); newUID == oldUID {
			t.Fatalf("the new actor has the old UID %s", oldUID)
		}

		for {
			_, err := old.Recv()
			if err == nil {
				continue
			}
			switch {
			case status.Code(err) == codes.Aborted:
				aborted = true
				t.Logf("attempt %d: the task was deleted and created again in %v; its stream ended with: %v", attempt, replaced.Round(time.Millisecond), err)
			case errors.Is(err, io.EOF):
				t.Logf("attempt %d: the task was deleted and created again in %v; the server saw the old actor stop first, so its stream ended cleanly", attempt, replaced.Round(time.Millisecond))
			default:
				t.Fatalf("old stream ended with %v, want Aborted or a clean end", err)
			}
			break
		}
	}
	if !aborted {
		t.Errorf("no stream ended with Aborted in %d attempts to replace the actor between two reads", attempts)
	}

	// A new stream follows the new actor only.
	env.mustRunAX(t, ns, "resume", "task", name)
	current := "AX-ACTOR-" + strconv.Itoa(generation)
	stream := followTaskLogs(t, ns, name, 2*time.Minute)
	for range 3 {
		recvUntil(t, stream, "a line of the new actor", func(line string) bool {
			if strings.Contains(line, "AX-ACTOR-") && !strings.HasPrefix(line, current+" ") && !strings.Contains(line, "command=") {
				t.Fatalf("the new stream shows an earlier actor's output: %q", line)
			}
			return strings.HasPrefix(line, current+" ")
		})
	}
}

// TestE2E_LogsCommand follows a task with `ax logs -f`. The command refuses a
// suspended task and leaves it suspended, prints the task's lines to stdout
// as JSON and nothing else there, and exits without an error when the task is
// suspended.
func TestE2E_LogsCommand(t *testing.T) {
	ns, name := defaultAtespace, uniqueName("task-logs-cli")
	createLogTask(t, ns, name, tickScript("AX-CLI-LOG"))

	if out, err := env.runAX(ns, "logs", name); err == nil || !strings.Contains(out, "add -f") {
		t.Fatalf("ax logs without -f: err = %v, output %q; want the hint to add -f", err, out)
	}
	if out, err := env.runAX(ns, "logs", name, "-f"); err == nil || !strings.Contains(out, "is Suspended") {
		t.Fatalf("ax logs -f for a suspended task: err = %v, output %q; want it refused", err, out)
	}
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)

	env.mustRunAX(t, ns, "resume", "task", name)
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_RUNNING)
	cmd, cancel := env.axCommand(env.axHome, "--server", env.AXServerURL, "--context", env.KubeContext, "-a", ns, "logs", name, "-f", "--json")
	defer cancel()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Suspend the task once the command has printed three of its lines.
	own, suspended := 0, false
	lines := bufio.NewScanner(stdout)
	lines.Buffer(nil, 2<<20)
	for lines.Scan() {
		var entry struct {
			Timestamp time.Time `json:"timestamp"`
			Container string    `json:"container"`
			Line      string    `json:"line"`
		}
		if err := json.Unmarshal(lines.Bytes(), &entry); err != nil {
			t.Fatalf("stdout line is not a JSON object: %v: %q", err, lines.Text())
		}
		if entry.Timestamp.IsZero() || entry.Container == "" {
			t.Fatalf("stdout line has no timestamp or no container: %q", lines.Text())
		}
		if !strings.HasPrefix(entry.Line, "AX-CLI-LOG ") {
			continue
		}
		if own++; own <= 3 {
			t.Logf("stdout: %s", lines.Text())
		}
		if own == 3 && !suspended {
			suspended = true
			env.mustRunAX(t, ns, "suspend", "task", name)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatalf("reading the command's stdout: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("ax logs -f ended with %v after the suspend, want exit status 0; stderr: %s", err, stderr.String())
	}
	if !suspended {
		t.Fatalf("ax logs -f ended after %d of the task's lines, before the suspend; stderr: %s", own, stderr.String())
	}
	if !strings.Contains(stderr.String(), "no longer running") {
		t.Errorf("stderr = %q, want the notice that the task is no longer running", stderr.String())
	}
	t.Logf("stderr: %s", strings.TrimSpace(stderr.String()))
	env.getActor(t, ns, name, ateapipb.ActorState_ACTOR_STATE_SUSPENDED)
}
