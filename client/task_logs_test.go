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

package client

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// logServer serves StreamTaskLogs: it sends lines, and then ends the stream
// with err, or waits for the client to leave when hold is set.
type logServer struct {
	v1alpha1.UnimplementedAXServer
	lines []string
	err   error
	hold  bool

	requests chan *v1alpha1.StreamTaskLogsRequest
	// left is closed when a held stream sees its client leave.
	left chan struct{}
}

func (s *logServer) StreamTaskLogs(req *v1alpha1.StreamTaskLogsRequest, stream grpc.ServerStreamingServer[v1alpha1.StreamTaskLogsResponse]) error {
	s.requests <- req
	for _, line := range s.lines {
		if err := stream.Send(&v1alpha1.StreamTaskLogsResponse{
			Timestamp: timestamppb.New(time.Unix(1700000000, 0)),
			Container: "agent",
			Line:      line,
		}); err != nil {
			return err
		}
	}
	if s.hold {
		<-stream.Context().Done()
		close(s.left)
	}
	return s.err
}

func dialLogServer(t *testing.T, s *logServer) v1alpha1.AXClient {
	t.Helper()
	isolate(t)
	s.requests = make(chan *v1alpha1.StreamTaskLogsRequest, 1)
	s.left = make(chan struct{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	v1alpha1.RegisterAXServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	ax, conn, err := Dial(context.Background(), Options{ServerURL: "http://" + lis.Addr().String()})
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return ax
}

func TestTaskLogs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		server   logServer
		want     []string
		wantCode codes.Code
	}{
		{
			name:   "ends cleanly when the task stops",
			server: logServer{lines: []string{"one", "two"}},
			want:   []string{"one", "two"},
		},
		{
			name:     "refused",
			server:   logServer{err: status.Error(codes.FailedPrecondition, "task is Suspended")},
			wantCode: codes.FailedPrecondition,
		},
		{
			name:     "fails after some lines",
			server:   logServer{lines: []string{"one"}, err: status.Error(codes.Aborted, "replaced")},
			want:     []string{"one"},
			wantCode: codes.Aborted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ax := dialLogServer(t, &tc.server)
			var got []string
			var failure error
			for line, err := range TaskLogs(t.Context(), ax, "team", "demo") {
				if failure != nil {
					t.Fatalf("the sequence went on after the error %v", failure)
				}
				if err != nil {
					if line != nil {
						t.Errorf("the error came with the line %v", line)
					}
					failure = err
					continue
				}
				if line.GetContainer() != "agent" || !line.GetTimestamp().AsTime().Equal(time.Unix(1700000000, 0)) {
					t.Errorf("line = %v, want the container and the timestamp that the server sent", line)
				}
				got = append(got, line.GetLine())
			}
			if len(got) != len(tc.want) {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("lines = %q, want %q", got, tc.want)
				}
			}
			if code := status.Code(failure); code != tc.wantCode {
				t.Errorf("error = %v, want code %v", failure, tc.wantCode)
			}
			if req := <-tc.server.requests; req.GetAtespace() != "team" || req.GetName() != "demo" {
				t.Errorf("request = %v, want atespace team and name demo", req)
			}
		})
	}
}

func TestTaskLogsLeavingTheLoopEndsTheStream(t *testing.T) {
	server := &logServer{lines: []string{"one", "two"}, hold: true}
	ax := dialLogServer(t, server)
	for _, err := range TaskLogs(t.Context(), ax, "default", "demo") {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	select {
	case <-server.left:
	case <-time.After(10 * time.Second):
		t.Fatal("the server's stream stayed open after the caller left the loop")
	}
}

func TestTaskLogsEndsWithContext(t *testing.T) {
	server := &logServer{lines: []string{"one"}, hold: true}
	ax := dialLogServer(t, server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var failure error
	for _, err := range TaskLogs(ctx, ax, "default", "demo") {
		if err != nil {
			failure = err
			continue
		}
		cancel()
	}
	if code := status.Code(failure); code != codes.Canceled {
		t.Errorf("error = %v, want Canceled", failure)
	}
}
