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

package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/ax/internal/axattr"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/tasklogs"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// DefaultMaxTaskLogStreams is the number of StreamTaskLogs calls that one
	// ax-server serves at a time, unless Options.MaxTaskLogStreams says
	// otherwise. Each call reads the actor from Substrate once per second and
	// holds one connection to its worker's log.
	DefaultMaxTaskLogStreams = 64

	// defaultTaskLogPoll is how often a stream reads its actor from Substrate.
	defaultTaskLogPoll = time.Second

	// maxTaskLogFailures is how many connections to a worker's log may fail
	// in a row, with no line delivered in between, before the call ends.
	maxTaskLogFailures = 10
)

// taskLogs is the state of the StreamTaskLogs RPC.
type taskLogs struct {
	// source is nil when task logs are disabled.
	source tasklogs.Source
	// slots holds one token for each stream that is open.
	slots chan struct{}
	poll  time.Duration

	// active is the number of open streams. dropped counts the lines that
	// were discarded for their length. Neither has attributes: the task and
	// the actor identify a stream only on its span.
	active  metric.Int64UpDownCounter
	dropped metric.Int64Counter
}

func newTaskLogs(source tasklogs.Source, maxStreams int, poll time.Duration) *taskLogs {
	if maxStreams <= 0 {
		maxStreams = DefaultMaxTaskLogStreams
	}
	if poll <= 0 {
		poll = defaultTaskLogPoll
	}
	meter := otel.Meter("github.com/google/ax/internal/server")
	active, err := meter.Int64UpDownCounter("ax.task.logs.active_streams",
		metric.WithDescription("StreamTaskLogs calls that are open."),
		metric.WithUnit("{stream}"))
	if err != nil {
		otel.Handle(err)
	}
	dropped, err := meter.Int64Counter("ax.task.logs.dropped_lines",
		metric.WithDescription("Worker log lines discarded by open StreamTaskLogs calls because they were too long."),
		metric.WithUnit("{line}"))
	if err != nil {
		otel.Handle(err)
	}
	return &taskLogs{source: source, slots: make(chan struct{}, maxStreams), poll: poll, active: active, dropped: dropped}
}

// StreamTaskLogs follows the output of a running task.
//
// It reads the task's actor from Substrate with GetActor and nothing else. It
// sends no request to the actor and never resumes it, so a suspended task
// stays suspended.
//
// The stream ends without an error when the actor stops running, whether it
// was suspended, crashed, or deleted. It does not wait for a resume: a client
// that wants the output after one starts a new stream.
func (s *Server) StreamTaskLogs(req *v1alpha1.StreamTaskLogsRequest, stream grpc.ServerStreamingServer[v1alpha1.StreamTaskLogsResponse]) error {
	logs := s.taskLogs
	if logs.source == nil {
		return status.Error(codes.Unimplemented, "task log streaming is not enabled on this server")
	}
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	atespace := atespaceOrDefault(req.Atespace)

	// The limit comes before any lookup, so that it also bounds the calls to
	// the store and to Substrate.
	select {
	case logs.slots <- struct{}{}:
		defer func() { <-logs.slots }()
	default:
		return status.Errorf(codes.ResourceExhausted, "%d task log streams are open, which is the limit; try again later", cap(logs.slots))
	}

	// Ending ctx ends each log connection that this call opened.
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	if _, err := s.getStoredTask(ctx, atespace, req.Name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return status.Errorf(codes.NotFound, "task %q not found in atespace %q", req.Name, atespace)
		}
		return status.Errorf(codes.Internal, "getting task: %v", err)
	}
	actor, err := s.substrate.GetActor(ctx, atespace, req.Name)
	if status.Code(err) == codes.NotFound {
		return status.Errorf(codes.FailedPrecondition, "task %q has no actor, so it has no output to follow", req.Name)
	}
	if err != nil {
		return substrateError(err, "reading the task's actor")
	}
	if state := actor.GetStatus().GetState(); state != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		taskState, _ := actorTaskState(state)
		shown := v1alpha1.FormatTaskState(&v1alpha1.Task{Status: &v1alpha1.TaskStatus{State: taskState}})
		return status.Errorf(codes.FailedPrecondition, "task %q is %s; logs are available only while it is running, and reading them does not resume it", req.Name, shown)
	}
	target, ok := taskLogTarget(actor)
	if !ok {
		return status.Errorf(codes.FailedPrecondition, "task %q is running but Substrate reports no worker for it yet", req.Name)
	}
	// The actor UID stays the same for the whole stream. An actor that was
	// recreated under the same name is another actor.
	uid := target.ActorUID

	trace.SpanFromContext(ctx).SetAttributes(
		axattr.Atespace.String(atespace),
		axattr.TaskName.String(req.Name),
		axattr.ActorUID.String(uid),
	)
	logs.active.Add(ctx, 1)
	defer logs.active.Add(context.WithoutCancel(ctx), -1)

	send := func(record tasklogs.Record) error {
		return stream.Send(&v1alpha1.StreamTaskLogsResponse{
			Timestamp: timestamppb.New(record.Timestamp),
			Container: record.Container,
			Line:      record.Line,
		})
	}
	// current is the connection to the worker's log, or nil between two
	// connections. resume is where the next connection to the same worker
	// continues. failures counts the connections that failed since the last
	// line.
	current := logs.source.Open(ctx, target, time.Time{})
	var resume time.Time
	failures := 0
	// ended records the end of current, once its Records is closed.
	ended := func() error {
		err := current.Err()
		resume = current.Position()
		logs.dropped.Add(context.WithoutCancel(ctx), current.Dropped())
		current = nil
		return err
	}
	// retire stops current and delivers the lines that it had already read.
	retire := func() error {
		if current == nil {
			return nil
		}
		current.Close()
		var sendErr error
		for record := range current.Records() {
			if sendErr == nil {
				sendErr = send(record)
			}
		}
		_ = ended()
		return sendErr
	}
	defer func() { _ = retire() }()

	// A poll is not part of the caller's trace: a span for each second would
	// fill it.
	pollCtx := untraced(ctx)
	ticker := time.NewTicker(logs.poll)
	defer ticker.Stop()
	for {
		var records <-chan tasklogs.Record
		if current != nil {
			records = current.Records()
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()

		case record, open := <-records:
			if open {
				if err := send(record); err != nil {
					return err
				}
				failures = 0
				continue
			}
			// The connection ended by itself. The next poll opens another,
			// after the last line of this one.
			err := ended()
			if errors.Is(err, tasklogs.ErrNotPermitted) {
				slog.WarnContext(ctx, "task logs are enabled, but ax-server may not read this worker's logs",
					"atespace", atespace, "task", req.Name, "workerNamespace", target.WorkerNamespace, "error", err)
				return status.Error(codes.FailedPrecondition, "task logs are not available for the worker pool that runs this task")
			}
			if err != nil {
				failures++
				slog.DebugContext(ctx, "worker log connection ended", "atespace", atespace, "task", req.Name, "error", err)
			}

		case <-ticker.C:
			actor, err := s.substrate.GetActor(pollCtx, atespace, req.Name)
			if status.Code(err) == codes.NotFound {
				return retire()
			}
			if err != nil {
				return substrateError(err, "reading the task's actor")
			}
			if actor.GetMetadata().GetUid() != uid {
				return status.Errorf(codes.Aborted, "the actor of task %q was replaced; start a new stream to follow the new one", req.Name)
			}
			if actor.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
				return retire()
			}
			next, ok := taskLogTarget(actor)
			if !ok {
				// Substrate has not named the new worker yet.
				if err := retire(); err != nil {
					return err
				}
				continue
			}
			if next != target {
				// The actor moved. What the old worker wrote comes first,
				// and the new worker is followed from the present.
				if err := retire(); err != nil {
					return err
				}
				target, resume, failures = next, time.Time{}, 0
			}
			if current != nil {
				continue
			}
			if failures >= maxTaskLogFailures {
				return status.Error(codes.Unavailable, "the connection to the task's worker logs keeps failing; try again later")
			}
			current = logs.source.Open(ctx, target, resume)
		}
	}
}

// taskLogTarget returns the log target of a running actor. It reports false
// when Substrate gives the actor no UID or no worker pod.
func taskLogTarget(actor *ateapipb.Actor) (tasklogs.Target, bool) {
	worker := actor.GetStatus().GetWorkerAssignment()
	target := tasklogs.Target{
		Atespace:        actor.GetMetadata().GetAtespace(),
		Actor:           actor.GetMetadata().GetName(),
		ActorUID:        actor.GetMetadata().GetUid(),
		WorkerNamespace: worker.GetWorkerNamespace(),
		WorkerPod:       worker.GetWorkerPod(),
		WorkerPodUID:    worker.GetWorkerPodUid(),
	}
	return target, target.ActorUID != "" && target.WorkerNamespace != "" && target.WorkerPod != ""
}

// untraced returns ctx with its span marked as not sampled, so that a call
// made with it records no span here or in Substrate.
func untraced(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsSampled() {
		return ctx
	}
	return trace.ContextWithSpanContext(ctx, sc.WithTraceFlags(sc.TraceFlags()&^trace.FlagsSampled))
}
