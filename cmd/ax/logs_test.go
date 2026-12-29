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
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestParseLogsArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    logsFlags
		wantErr string
	}{
		{args: []string{"demo", "-f"}, want: logsFlags{task: "demo", follow: true}},
		{args: []string{"-f", "demo"}, want: logsFlags{task: "demo", follow: true}},
		{args: []string{"--follow", "task", "demo"}, want: logsFlags{task: "demo", follow: true}},
		{args: []string{"demo", "-f", "-o", "json"}, want: logsFlags{task: "demo", follow: true, json: true}},
		{args: []string{"--output", "json", "task", "demo", "-f"}, want: logsFlags{task: "demo", follow: true, json: true}},
		{args: []string{"-o=json", "demo", "-f"}, want: logsFlags{task: "demo", follow: true, json: true}},
		{args: []string{"demo", "--output=json", "-f"}, want: logsFlags{task: "demo", follow: true, json: true}},
		{args: []string{"demo", "-f", "--json"}, want: logsFlags{task: "demo", follow: true, json: true}},
		// A task may be named "task".
		{args: []string{"task", "-f"}, want: logsFlags{task: "task", follow: true}},
		{args: []string{"--help"}, want: logsFlags{help: true}},
		{args: []string{"demo", "-h"}, want: logsFlags{help: true}},
		{args: []string{"demo"}, wantErr: "add -f"},
		{args: []string{"demo", "--json"}, wantErr: "add -f"},
		{args: []string{"demo", "-f", "-o"}, wantErr: "requires a value"},
		{args: []string{"demo", "-f", "--output", "yaml"}, wantErr: `unsupported output format "yaml"`},
		{args: []string{"demo", "-f", "--output="}, wantErr: `unsupported output format ""`},
		{args: nil, wantErr: "missing task name"},
		{args: []string{"-f"}, wantErr: "missing task name"},
		{args: []string{"one", "two", "-f"}, wantErr: "want one task name"},
		{args: []string{"demo", "-f", "--tail=5"}, wantErr: `unknown flag "--tail=5"`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got, err := parseLogsArgs(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseLogsArgs(%q) error = %v, want one with %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseLogsArgs(%q) error = %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("parseLogsArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

// logsServer serves StreamTaskLogs: it sends lines, and then ends the stream
// with err, or waits for the client to leave when hold is set.
type logsServer struct {
	v1alpha1.UnimplementedAXServer
	lines []*v1alpha1.StreamTaskLogsResponse
	err   error
	hold  bool

	requests chan *v1alpha1.StreamTaskLogsRequest
	headers  chan metadata.MD
	// sent is closed when a held stream has sent its lines.
	sent chan struct{}
}

func (s *logsServer) StreamTaskLogs(req *v1alpha1.StreamTaskLogsRequest, stream grpc.ServerStreamingServer[v1alpha1.StreamTaskLogsResponse]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	s.headers <- md
	s.requests <- req
	for _, line := range s.lines {
		if err := stream.Send(line); err != nil {
			return err
		}
	}
	if s.hold {
		close(s.sent)
		<-stream.Context().Done()
	}
	return s.err
}

func startLogsServer(t *testing.T, s *logsServer) string {
	t.Helper()
	s.requests = make(chan *v1alpha1.StreamTaskLogsRequest, 1)
	s.headers = make(chan metadata.MD, 1)
	s.sent = make(chan struct{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	v1alpha1.RegisterAXServer(srv, s)
	t.Cleanup(srv.Stop)
	go func() { _ = srv.Serve(listener) }()
	return listener.Addr().String()
}

func logResponse(sec int64, nanos int, container, line string) *v1alpha1.StreamTaskLogsResponse {
	return &v1alpha1.StreamTaskLogsResponse{
		Timestamp: timestamppb.New(time.Unix(sec, int64(nanos))),
		Container: container,
		Line:      line,
	}
}

func TestRunLogs(t *testing.T) {
	lines := []*v1alpha1.StreamTaskLogsResponse{
		logResponse(1700000000, 123456789, "agent", "first line"),
		logResponse(1700000001, 0, "sidecar", `{"level":"info","msg":"a <b> & c"}`),
	}
	const ended = "task \"demo\" is no longer running; the log stream ended\n"
	for _, tc := range []struct {
		name       string
		server     logsServer
		json       bool
		wantStdout string
		wantStderr string
		wantErr    string
	}{
		{
			name:       "text",
			server:     logsServer{lines: lines},
			wantStdout: "first line\n" + `{"level":"info","msg":"a <b> & c"}` + "\n",
			wantStderr: ended,
		},
		{
			name:   "json",
			server: logsServer{lines: lines},
			json:   true,
			wantStdout: `{"timestamp":"2023-11-14T22:13:20.123456789Z","container":"agent","line":"first line"}` + "\n" +
				`{"timestamp":"2023-11-14T22:13:21Z","container":"sidecar","line":"{\"level\":\"info\",\"msg\":\"a <b> & c\"}"}` + "\n",
			wantStderr: ended,
		},
		{
			name: "json distinguishes a missing timestamp from the Unix epoch",
			server: logsServer{lines: []*v1alpha1.StreamTaskLogsResponse{
				{Container: "agent", Line: "no timestamp"},
				logResponse(0, 0, "agent", "epoch"),
			}},
			json: true,
			wantStdout: `{"container":"agent","line":"no timestamp"}` + "\n" +
				`{"timestamp":"1970-01-01T00:00:00Z","container":"agent","line":"epoch"}` + "\n",
			wantStderr: ended,
		},
		{
			name:    "task is not running",
			server:  logsServer{err: status.Error(codes.FailedPrecondition, `task "demo" is Suspended`)},
			wantErr: `task "demo" is Suspended`,
		},
		{
			name:    "server without task logs",
			server:  logsServer{err: status.Error(codes.Unimplemented, "task log streaming is not enabled on this server")},
			wantErr: "--enable-task-logs",
		},
		{
			name:       "fails after a line",
			server:     logsServer{lines: lines[:1], err: status.Error(codes.Aborted, "the actor was replaced")},
			wantStdout: "first line\n",
			wantErr:    "the actor was replaced",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := startLogsServer(t, &tc.server)
			var stdout, stderr bytes.Buffer
			err := runLogs(t.Context(), addr, "team", logsFlags{task: "demo", follow: true, json: tc.json}, &stdout, &stderr)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("runLogs() error = %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("runLogs() error = %v, want one with %q", err, tc.wantErr)
			}
			if got := stdout.String(); got != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", got, tc.wantStdout)
			}
			if got := stderr.String(); got != tc.wantStderr {
				t.Errorf("stderr = %q, want %q", got, tc.wantStderr)
			}
			if req := <-tc.server.requests; req.GetAtespace() != "team" || req.GetName() != "demo" {
				t.Errorf("request = %v, want atespace team and name demo", req)
			}
		})
	}
}

// lineSignal is a stdout that reports each write.
type lineSignal struct {
	bytes.Buffer
	wrote chan struct{}
}

func (w *lineSignal) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	select {
	case w.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func TestRunLogsStopsOnInterrupt(t *testing.T) {
	server := &logsServer{lines: []*v1alpha1.StreamTaskLogsResponse{logResponse(1700000000, 0, "agent", "first line")}, hold: true}
	addr := startLogsServer(t, server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stdout := &lineSignal{wrote: make(chan struct{}, 1)}
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runLogs(ctx, addr, "default", logsFlags{task: "demo", follow: true}, stdout, &stderr)
	}()
	select {
	case <-stdout.wrote:
	case <-time.After(10 * time.Second):
		t.Fatal("no line arrived")
	}
	// What an interrupt does: the command's context ends.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runLogs() error = %v, want none after an interrupt", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runLogs did not return after the interrupt")
	}
	if got := stdout.String(); got != "first line\n" {
		t.Errorf("stdout = %q, want the line", got)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr = %q, want nothing: the task did not stop", got)
	}
}

func TestRunLogsJoinsCommandTrace(t *testing.T) {
	server := &logsServer{}
	addr := startLogsServer(t, server)
	ct := newCommandTrace("logs", nil, io.Discard)
	useTrace(t, ct)
	defer ct.end(nil)

	if err := runLogs(t.Context(), addr, "default", logsFlags{task: "demo", follow: true}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	traceID, _, _ := traceparent(t, <-server.headers)
	if want := ct.span.SpanContext().TraceID().String(); traceID != want {
		t.Errorf("the stream's traceparent has trace ID %s, want the command's %s", traceID, want)
	}
}

func TestRunLogsSendsNoTraceContextByDefault(t *testing.T) {
	server := &logsServer{}
	addr := startLogsServer(t, server)
	if err := runLogs(t.Context(), addr, "default", logsFlags{task: "demo", follow: true}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := (<-server.headers).Get("traceparent"); len(got) != 0 {
		t.Errorf("traceparent = %q, want none without --trace", got)
	}
}
