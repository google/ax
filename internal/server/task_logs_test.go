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

package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/internal/substrate/substratetest"
	"github.com/google/ax/internal/tasklogs"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	logTask     = "demo"
	logActorUID = "actor-uid-1"
	// logPoll is the poll interval of the servers under test.
	logPoll = 10 * time.Millisecond
	// logWait bounds each wait of a test for the server.
	logWait = 10 * time.Second
)

// fakeLogSource is a tasklogs.Source that tests drive by hand.
type fakeLogSource struct {
	mu      sync.Mutex
	streams []*fakeLogStream
	opened  chan *fakeLogStream
	// failWith, when set, ends each stream with this error, after failAfter.
	failWith  error
	failAfter time.Duration
}

func newFakeLogSource() *fakeLogSource {
	return &fakeLogSource{opened: make(chan *fakeLogStream, 64)}
}

func (f *fakeLogSource) Open(ctx context.Context, target tasklogs.Target, after time.Time) tasklogs.Stream {
	s := &fakeLogStream{
		target:  target,
		after:   after,
		records: make(chan tasklogs.Record),
		events:  make(chan func() bool),
		closed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	f.mu.Lock()
	f.streams = append(f.streams, s)
	f.mu.Unlock()
	if f.failWith != nil {
		s.err = f.failWith
		go func() {
			select {
			case <-time.After(f.failAfter):
			case <-ctx.Done():
			}
			close(s.records)
			close(s.done)
		}()
		return s
	}
	go s.run(ctx)
	f.opened <- s
	return s
}

func (f *fakeLogSource) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streams)
}

// next returns the next stream that the server opened.
func (f *fakeLogSource) next(t *testing.T) *fakeLogStream {
	t.Helper()
	select {
	case s := <-f.opened:
		return s
	case <-time.After(logWait):
		t.Fatal("the server did not open a log stream")
		return nil
	}
}

// fakeLogStream is one connection of a fakeLogSource.
type fakeLogStream struct {
	target tasklogs.Target
	after  time.Time

	records chan tasklogs.Record
	// events are run by the stream's goroutine. One that returns false ends
	// the stream.
	events    chan func() bool
	closed    chan struct{}
	closeOnce sync.Once
	// done is closed when the stream has ended.
	done chan struct{}

	// The fields below are written by the stream's goroutine before records
	// is closed.
	err      error
	position time.Time
	dropped  int64
	// buffered are lines that the stream has read but not delivered. They
	// are delivered when the server closes the stream.
	buffered []tasklogs.Record
	// byServer is true when the server's Close ended the stream.
	byServer bool
}

func (s *fakeLogStream) Records() <-chan tasklogs.Record { return s.records }
func (s *fakeLogStream) Err() error                      { return s.err }
func (s *fakeLogStream) Position() time.Time             { return s.position }
func (s *fakeLogStream) Dropped() int64                  { return s.dropped }
func (s *fakeLogStream) Close()                          { s.closeOnce.Do(func() { close(s.closed) }) }

func (s *fakeLogStream) run(ctx context.Context) {
	defer close(s.done)
	defer close(s.records)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			s.byServer = true
			for _, record := range s.buffered {
				select {
				case s.records <- record:
				case <-ctx.Done():
					return
				}
			}
			return
		case event := <-s.events:
			if !event() {
				return
			}
		}
	}
}

// do runs event on the stream's goroutine.
func (s *fakeLogStream) do(t *testing.T, event func() bool) {
	t.Helper()
	select {
	case s.events <- event:
	case <-s.done:
		t.Fatal("the log stream has already ended")
	case <-time.After(logWait):
		t.Fatal("the log stream did not take an event")
	}
}

// emit delivers one record to the server.
func (s *fakeLogStream) emit(t *testing.T, record tasklogs.Record) {
	t.Helper()
	sent := make(chan struct{})
	s.do(t, func() bool {
		select {
		case s.records <- record:
			close(sent)
		case <-s.closed:
		}
		return true
	})
	select {
	case <-sent:
	case <-time.After(logWait):
		t.Fatal("the server did not take a record")
	}
}

// buffer holds records back until the server closes the stream.
func (s *fakeLogStream) buffer(t *testing.T, records ...tasklogs.Record) {
	t.Helper()
	s.do(t, func() bool {
		s.buffered = append(s.buffered, records...)
		return true
	})
}

// end ends the stream as a backend does, with err, its position and its count
// of dropped lines.
func (s *fakeLogStream) end(t *testing.T, err error, position time.Time, dropped int64) {
	t.Helper()
	s.do(t, func() bool {
		s.err, s.position, s.dropped = err, position, dropped
		return false
	})
}

// waitEnded waits for the stream to end and reports whether the server's Close
// ended it.
func (s *fakeLogStream) waitEnded(t *testing.T) bool {
	t.Helper()
	select {
	case <-s.done:
		return s.byServer
	case <-time.After(logWait):
		t.Fatal("the log stream stayed open")
		return false
	}
}

// logFixture is an ax-server with one stored task, a Substrate, and a log
// source.
type logFixture struct {
	client v1alpha1.AXClient
	sub    *substratetest.Server
	source *fakeLogSource
}

func newLogFixture(t *testing.T, opts server.Options) *logFixture {
	t.Helper()
	st := memory.NewStore()
	if err := st.SaveTask(t.Context(), &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: logTask, Atespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	sub := substratetest.NewServer(t)
	f := &logFixture{sub: sub}
	if opts.TaskLogs == nil {
		f.source = newFakeLogSource()
		opts.TaskLogs = f.source
	}
	opts.TaskLogPollInterval = logPoll
	srv := server.NewServer(st, newTestTaskManager(sub), opts)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.GRPCServer().Serve(listener) }()
	t.Cleanup(srv.GRPCServer().Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	f.client = v1alpha1.NewAXClient(conn)
	return f
}

// logActor is the actor of the stored task, in state on the worker pod.
func logActor(state ateapipb.ActorState, pod string) *ateapipb.Actor {
	actor := &ateapipb.Actor{
		Metadata: &ateapipb.ResourceMetadata{Name: logTask, Atespace: "default", Uid: logActorUID},
		Status:   &ateapipb.ActorStatus{State: state},
	}
	if pod != "" {
		actor.Status.WorkerAssignment = &ateapipb.WorkerAssignment{WorkerNamespace: "workers", WorkerPod: pod, WorkerPodUid: pod + "-uid"}
	}
	return actor
}

func runningActor(pod string) *ateapipb.Actor {
	return logActor(ateapipb.ActorState_ACTOR_STATE_RUNNING, pod)
}

// follow opens a log stream for the stored task.
func (f *logFixture) follow(t *testing.T) grpc.ServerStreamingClient[v1alpha1.StreamTaskLogsResponse] {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*logWait)
	t.Cleanup(cancel)
	stream, err := f.client.StreamTaskLogs(ctx, &v1alpha1.StreamTaskLogsRequest{Name: logTask})
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

// wantLine receives one response and checks its line.
func wantLine(t *testing.T, stream grpc.ServerStreamingClient[v1alpha1.StreamTaskLogsResponse], want string) *v1alpha1.StreamTaskLogsResponse {
	t.Helper()
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv = %v, want line %q", err, want)
	}
	if resp.GetLine() != want {
		t.Fatalf("line = %q, want %q", resp.GetLine(), want)
	}
	return resp
}

// wantEnd receives the end of the stream and checks its status code. codes.OK
// is a clean end.
func wantEnd(t *testing.T, stream grpc.ServerStreamingClient[v1alpha1.StreamTaskLogsResponse], want codes.Code) error {
	t.Helper()
	resp, err := stream.Recv()
	if err == nil {
		t.Fatalf("Recv = line %q, want the stream to end with %v", resp.GetLine(), want)
	}
	if want == codes.OK {
		if !errors.Is(err, io.EOF) {
			t.Fatalf("stream ended with %v, want a clean end", err)
		}
		return nil
	}
	if got := status.Code(err); got != want {
		t.Fatalf("stream ended with %v, want %v", err, want)
	}
	return err
}

func line(text string) tasklogs.Record {
	return tasklogs.Record{Timestamp: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), Container: "main", Line: text}
}

func TestStreamTaskLogs_DisabledByDefault(t *testing.T) {
	sub := substratetest.NewServer(t)
	sub.SetActor(runningActor("worker-a"))
	srv := server.NewServer(memory.NewStore(), newTestTaskManager(sub))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.GRPCServer().Serve(listener) }()
	t.Cleanup(srv.GRPCServer().Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	stream, err := v1alpha1.NewAXClient(conn).StreamTaskLogs(t.Context(), &v1alpha1.StreamTaskLogsRequest{Name: logTask})
	if err != nil {
		t.Fatal(err)
	}
	wantEnd(t, stream, codes.Unimplemented)
	if got := sub.GetActorCalls(); got != 0 {
		t.Errorf("a disabled server read the actor %d times, want none", got)
	}
}

// TestStreamTaskLogs_Admission checks which tasks get a stream. A task that is
// not running gets none, and asking does not resume it.
func TestStreamTaskLogs_Admission(t *testing.T) {
	noUID := runningActor("worker-a")
	noUID.Metadata.Uid = ""
	for _, tt := range []struct {
		name  string
		task  string
		actor *ateapipb.Actor
		want  codes.Code
		// wantMessage is a part of the status message.
		wantMessage string
	}{
		{"task does not exist", "missing", runningActor("worker-a"), codes.NotFound, "not found"},
		{"task has no actor", logTask, nil, codes.FailedPrecondition, "has no actor"},
		{"suspended", logTask, logActor(ateapipb.ActorState_ACTOR_STATE_SUSPENDED, ""), codes.FailedPrecondition, `task "demo" is Suspended;`},
		{"suspending", logTask, logActor(ateapipb.ActorState_ACTOR_STATE_SUSPENDING, "worker-a"), codes.FailedPrecondition, "is Suspending;"},
		{"resuming", logTask, logActor(ateapipb.ActorState_ACTOR_STATE_RESUMING, "worker-a"), codes.FailedPrecondition, "is Resuming;"},
		{"crashed", logTask, logActor(ateapipb.ActorState_ACTOR_STATE_CRASHED, ""), codes.FailedPrecondition, "is Crashed;"},
		{"running without a worker", logTask, runningActor(""), codes.FailedPrecondition, "no worker"},
		{"running without a UID", logTask, noUID, codes.FailedPrecondition, "no worker"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLogFixture(t, server.Options{})
			if tt.actor != nil {
				f.sub.SetActor(tt.actor)
			}
			stream, err := f.client.StreamTaskLogs(t.Context(), &v1alpha1.StreamTaskLogsRequest{Name: tt.task})
			if err != nil {
				t.Fatal(err)
			}
			if err := wantEnd(t, stream, tt.want); !strings.Contains(status.Convert(err).Message(), tt.wantMessage) {
				t.Errorf("stream ended with %v, want a message with %q", err, tt.wantMessage)
			}

			if got := f.source.openCount(); got != 0 {
				t.Errorf("the server opened %d log streams for a request it refused", got)
			}
			if got := f.sub.ResumeActorCalls(); got != 0 {
				t.Errorf("the request resumed the actor %d times, want never", got)
			}
			if tt.actor != nil {
				after, _ := f.sub.Actor("default", logTask)
				if got, want := after.GetStatus().GetState(), tt.actor.GetStatus().GetState(); got != want {
					t.Errorf("actor state = %v after the request, want it left at %v", got, want)
				}
			}
		})
	}
}

func TestStreamTaskLogs_DeliversRecords(t *testing.T) {
	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	upstream := f.source.next(t)

	want := tasklogs.Target{Atespace: "default", Actor: logTask, ActorUID: logActorUID, WorkerNamespace: "workers", WorkerPod: "worker-a", WorkerPodUID: "worker-a-uid"}
	if upstream.target != want {
		t.Errorf("target = %+v, want %+v", upstream.target, want)
	}
	if !upstream.after.IsZero() {
		t.Errorf("after = %v, want zero: a new stream starts at the present", upstream.after)
	}

	upstream.emit(t, line("first"))
	resp := wantLine(t, stream, "first")
	if got := resp.GetTimestamp().AsTime(); !got.Equal(line("").Timestamp) {
		t.Errorf("timestamp = %v, want the record's %v", got, line("").Timestamp)
	}
	if resp.GetContainer() != "main" {
		t.Errorf("container = %q, want main", resp.GetContainer())
	}
	upstream.emit(t, line("second"))
	wantLine(t, stream, "second")
}

// TestStreamTaskLogs_EndsWhenActorStops checks that a stream ends cleanly when
// its actor stops running, after the lines that were already read, and that
// it neither waits for a resume nor causes one.
func TestStreamTaskLogs_EndsWhenActorStops(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(sub *substratetest.Server)
	}{
		{"suspended", func(sub *substratetest.Server) {
			sub.SetActor(logActor(ateapipb.ActorState_ACTOR_STATE_SUSPENDED, ""))
		}},
		{"suspending", func(sub *substratetest.Server) {
			sub.SetActor(logActor(ateapipb.ActorState_ACTOR_STATE_SUSPENDING, "worker-a"))
		}},
		{"crashed", func(sub *substratetest.Server) {
			sub.SetActor(logActor(ateapipb.ActorState_ACTOR_STATE_CRASHED, ""))
		}},
		{"deleted", func(sub *substratetest.Server) { sub.RemoveActor("default", logTask) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLogFixture(t, server.Options{MaxTaskLogStreams: 1})
			f.sub.SetActor(runningActor("worker-a"))
			stream := f.follow(t)
			upstream := f.source.next(t)
			upstream.emit(t, line("before"))
			wantLine(t, stream, "before")

			upstream.buffer(t, line("already read 1"), line("already read 2"))
			tt.stop(f.sub)
			wantLine(t, stream, "already read 1")
			wantLine(t, stream, "already read 2")
			wantEnd(t, stream, codes.OK)

			if !upstream.waitEnded(t) {
				t.Error("the server did not close the worker log stream")
			}
			if got := f.source.openCount(); got != 1 {
				t.Errorf("the server opened %d log streams, want 1: it must not reconnect to a stopped actor", got)
			}
			if got := f.sub.ResumeActorCalls(); got != 0 {
				t.Errorf("the stream resumed the actor %d times, want never", got)
			}

			// The stream gave its slot back: with a limit of one, another
			// request is refused for the actor's state, not for the limit.
			again, err := f.client.StreamTaskLogs(t.Context(), &v1alpha1.StreamTaskLogsRequest{Name: logTask})
			if err != nil {
				t.Fatal(err)
			}
			wantEnd(t, again, codes.FailedPrecondition)
		})
	}
}

func TestStreamTaskLogs_AbortsWhenActorIsReplaced(t *testing.T) {
	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	upstream := f.source.next(t)
	upstream.emit(t, line("old actor"))
	wantLine(t, stream, "old actor")

	replaced := runningActor("worker-a")
	replaced.Metadata.Uid = "actor-uid-2"
	f.sub.SetActor(replaced)
	wantEnd(t, stream, codes.Aborted)
	upstream.waitEnded(t)
	if got := f.source.openCount(); got != 1 {
		t.Errorf("the server opened %d log streams, want 1: it must not follow another actor", got)
	}
}

func TestStreamTaskLogs_FollowsWorkerMove(t *testing.T) {
	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	first := f.source.next(t)
	first.emit(t, line("on a"))
	wantLine(t, stream, "on a")

	first.buffer(t, line("last on a"))
	f.sub.SetActor(runningActor("worker-b"))
	second := f.source.next(t)
	if !first.waitEnded(t) {
		t.Error("the server did not close the old worker's log stream")
	}
	if second.target.WorkerPod != "worker-b" || second.target.ActorUID != logActorUID {
		t.Errorf("target after the move = %+v, want the same actor on worker-b", second.target)
	}
	if !second.after.IsZero() {
		t.Errorf("after = %v on the new worker, want zero: a position of the old worker's log means nothing there", second.after)
	}
	second.emit(t, line("on b"))
	wantLine(t, stream, "last on a")
	wantLine(t, stream, "on b")
}

func TestStreamTaskLogs_ReconnectsFromPosition(t *testing.T) {
	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	first := f.source.next(t)
	first.emit(t, line("before the drop"))
	wantLine(t, stream, "before the drop")

	position := time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	first.end(t, io.ErrUnexpectedEOF, position, 0)
	second := f.source.next(t)
	if second.target != first.target {
		t.Errorf("target = %+v after a drop, want the same %+v", second.target, first.target)
	}
	if !second.after.Equal(position) {
		t.Errorf("after = %v, want the old stream's position %v", second.after, position)
	}
	second.emit(t, line("after the drop"))
	wantLine(t, stream, "after the drop")
}

func TestStreamTaskLogs_NotPermitted(t *testing.T) {
	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	f.source.next(t).end(t, fmt.Errorf("%w: namespace %q", tasklogs.ErrNotPermitted, "workers"), time.Time{}, 0)

	err := wantEnd(t, stream, codes.FailedPrecondition)
	if strings.Contains(err.Error(), "workers") {
		t.Errorf("status %q names the worker namespace to the caller", err)
	}
	if got := f.source.openCount(); got != 1 {
		t.Errorf("the server opened %d log streams, want 1: a retry cannot fix a missing grant", got)
	}
}

func TestStreamTaskLogs_GivesUpOnFailingConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failAfter is how long each connection takes to fail.
		failAfter time.Duration
	}{
		{name: "at once"},
		// Each connection is still open at several polls before it fails.
		{name: "slowly", failAfter: 5 * logPoll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newFakeLogSource()
			source.failWith = errors.New("connection refused")
			source.failAfter = tc.failAfter
			f := newLogFixture(t, server.Options{TaskLogs: source})
			f.sub.SetActor(runningActor("worker-a"))
			wantEnd(t, f.follow(t), codes.Unavailable)
			if got := source.openCount(); got != 10 {
				t.Errorf("the server opened %d log streams, want 10 and then no more", got)
			}
		})
	}
}

func TestStreamTaskLogs_LimitsStreams(t *testing.T) {
	f := newLogFixture(t, server.Options{MaxTaskLogStreams: 2})
	f.sub.SetActor(runningActor("worker-a"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, err := f.client.StreamTaskLogs(ctx, &v1alpha1.StreamTaskLogsRequest{Name: logTask})
	if err != nil {
		t.Fatal(err)
	}
	firstUpstream := f.source.next(t)
	f.follow(t)
	f.source.next(t)

	// The limit comes first: it also covers a request that would be refused
	// for another reason.
	third, err := f.client.StreamTaskLogs(t.Context(), &v1alpha1.StreamTaskLogsRequest{Name: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	wantEnd(t, third, codes.ResourceExhausted)
	if got := f.source.openCount(); got != 2 {
		t.Errorf("the server opened %d log streams, want 2", got)
	}

	// A stream that the client ends gives its slot back.
	cancel()
	if _, err := first.Recv(); status.Code(err) != codes.Canceled {
		t.Fatalf("cancelled stream ended with %v, want Canceled", err)
	}
	firstUpstream.waitEnded(t)
	deadline := time.Now().Add(logWait)
	for {
		stream, err := f.client.StreamTaskLogs(t.Context(), &v1alpha1.StreamTaskLogsRequest{Name: logTask})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case upstream := <-f.source.opened:
			upstream.emit(t, line("admitted"))
			wantLine(t, stream, "admitted")
			return
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no stream was admitted after another one ended")
		}
	}
}

func TestStreamTaskLogs_Metrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })
	// sum returns the value of a metric, which must have no attributes.
	sum := func(name string) int64 {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(t.Context(), &rm); err != nil {
			t.Fatal(err)
		}
		for _, scope := range rm.ScopeMetrics {
			for _, m := range scope.Metrics {
				if m.Name != name {
					continue
				}
				data, ok := m.Data.(metricdata.Sum[int64])
				if !ok || len(data.DataPoints) != 1 {
					t.Fatalf("%s = %+v, want one int64 sum", name, m.Data)
				}
				if n := data.DataPoints[0].Attributes.Len(); n != 0 {
					t.Errorf("%s has %d attributes, want none: a task or an actor must not label a metric", name, n)
				}
				return data.DataPoints[0].Value
			}
		}
		return 0
	}

	f := newLogFixture(t, server.Options{})
	f.sub.SetActor(runningActor("worker-a"))
	stream := f.follow(t)
	upstream := f.source.next(t)
	upstream.emit(t, line("x"))
	wantLine(t, stream, "x")
	if got := sum("ax.task.logs.active_streams"); got != 1 {
		t.Errorf("active streams = %d while one is open, want 1", got)
	}

	upstream.end(t, io.EOF, time.Time{}, 3)
	second := f.source.next(t)
	f.sub.SetActor(logActor(ateapipb.ActorState_ACTOR_STATE_SUSPENDED, ""))
	wantEnd(t, stream, codes.OK)
	second.waitEnded(t)
	deadline := time.Now().Add(logWait)
	for sum("ax.task.logs.active_streams") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("active streams did not return to 0")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := sum("ax.task.logs.dropped_lines"); got != 3 {
		t.Errorf("dropped lines = %d, want the 3 that the log stream reported", got)
	}
}
