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

package tasklogs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUID  = "11111111-2222-3333-4444-555555555555"
	otherUID = "99999999-2222-3333-4444-555555555555"
)

var (
	testTarget = Target{Atespace: "default", Actor: "task", ActorUID: testUID, WorkerNamespace: "workers", WorkerPod: "worker-0", WorkerPodUID: "pod-uid"}
	// t0 is the host time of the first line of a test log.
	t0 = time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.UTC)
)

// logLine is one line of a pod log read with timestamps=true.
func logLine(at time.Time, record string) string {
	return at.UTC().Format(time.RFC3339Nano) + " " + record + "\n"
}

// actorRecord is the record a worker writes for one line of text.
func actorRecord(uid, message string) string {
	return `{"time":"2020-01-01T00:00:00Z","message":"` + message + `","labels":{"ate.actor.uid":"` + uid + `","ate.actor.container.name":"main"}}`
}

// readAll runs read over input and returns the records, the stream, and the
// error that ended the read.
func readAll(t *testing.T, input io.Reader, after time.Time) ([]Record, *podStream, error) {
	t.Helper()
	s := &podStream{records: make(chan Record), stop: func() {}, position: after}
	var records []Record
	done := make(chan struct{})
	go func() {
		defer close(done)
		for record := range s.records {
			records = append(records, record)
		}
	}()
	err := s.read(t.Context(), input, testUID, after)
	close(s.records)
	<-done
	return records, s, err
}

func lines(records []Record) []string {
	out := make([]string, len(records))
	for i, record := range records {
		out[i] = record.Line
	}
	return out
}

func wantLines(t *testing.T, records []Record, want ...string) {
	t.Helper()
	got := lines(records)
	if len(got) != len(want) {
		t.Fatalf("got %d records %q, want %q", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("record %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestReadSelectsActorAndUsesHostTimestamp(t *testing.T) {
	input := "not a log line\n" +
		logLine(t0, "worker text that is not JSON") +
		logLine(t0.Add(1), actorRecord(otherUID, "foreign "+testUID)) +
		logLine(t0.Add(2), actorRecord(testUID, "first")) +
		logLine(t0.Add(3), `{"level":"INFO","msg":"worker record","ate.actor.uid":"`+testUID+`"}`) +
		strings.TrimSuffix(logLine(t0.Add(4), actorRecord(testUID, "second")), "\n") + "\r\n" +
		// The log ended inside this line.
		strings.TrimSuffix(logLine(t0.Add(5), actorRecord(testUID, "cut off")), "\n")

	records, s, err := readAll(t, strings.NewReader(input), time.Time{})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("read error = %v, want io.EOF", err)
	}
	wantLines(t, records, "first", "second")
	if got, want := records[0].Timestamp, t0.Add(2); !got.Equal(want) {
		t.Errorf("timestamp = %v, want the host's %v", got, want)
	}
	if records[0].Container != "main" {
		t.Errorf("container = %q, want main", records[0].Container)
	}
	if got, want := s.Position(), t0.Add(4); !got.Equal(want) {
		t.Errorf("position = %v, want %v, the last complete line", got, want)
	}
}

func TestReadSkipsOversizedLines(t *testing.T) {
	stamp := t0.UTC().Format(time.RFC3339Nano) + " "
	match := actorRecord(testUID, "kept")
	// pad returns a line of exactly size bytes, with its timestamp and its
	// line ending, that holds a record for uid.
	pad := func(uid string, size int, ending string) string {
		record := actorRecord(uid, "")
		filler := size - len(stamp) - len(record) - len(ending)
		return stamp + strings.Replace(record, `"message":""`, `"message":"`+strings.Repeat("x", filler)+`"`, 1) + ending
	}
	atLimit := pad(testUID, maxLineBytes, "\n")
	if len(atLimit) != maxLineBytes {
		t.Fatalf("test line is %d bytes, want %d", len(atLimit), maxLineBytes)
	}

	for _, tt := range []struct {
		name        string
		input       string
		wantRecords int
		wantDropped int64
	}{
		{"another actor's line", pad(otherUID, maxLineBytes+1, "\n") + logLine(t0.Add(1), match), 1, 1},
		{"this actor's line", pad(testUID, maxLineBytes+1, "\n") + logLine(t0.Add(1), match), 1, 1},
		{"several times the limit", pad(otherUID, 5*maxLineBytes, "\n") + logLine(t0.Add(1), match), 1, 1},
		{"two in a row", pad(otherUID, 2*maxLineBytes, "\n") + pad(otherUID, 2*maxLineBytes, "\n") + logLine(t0.Add(1), match), 1, 2},
		{"at the limit", atLimit + logLine(t0.Add(1), match), 2, 0},
		{"cut off by the end of the log", logLine(t0, match) + strings.TrimSuffix(pad(otherUID, 2*maxLineBytes, "\n"), "\n"), 1, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			records, s, err := readAll(t, strings.NewReader(tt.input), time.Time{})
			if !errors.Is(err, io.EOF) {
				t.Fatalf("read error = %v, want io.EOF: an oversized line must not end the stream", err)
			}
			if len(records) != tt.wantRecords {
				t.Errorf("got %d records, want %d", len(records), tt.wantRecords)
			}
			if got := records[len(records)-1].Line; len(got) < 100 && got != "kept" {
				t.Errorf("last record = %q, want the line after the oversized one", got)
			}
			if got := s.Dropped(); got != tt.wantDropped {
				t.Errorf("dropped = %d, want %d", got, tt.wantDropped)
			}
		})
	}
}

// TestLineBufferIsBounded checks that joining the fragments of a long line
// never makes the buffer larger than the limit, as append can.
func TestLineBufferIsBounded(t *testing.T) {
	var long []byte
	fragment := make([]byte, readBufferBytes-1)
	for len(long)+len(fragment) <= maxLineBytes {
		long = appendBounded(long, fragment)
		if cap(long) > maxLineBytes {
			t.Fatalf("line buffer grew to %d bytes at length %d, want at most %d", cap(long), len(long), maxLineBytes)
		}
	}
	if len(long) < maxLineBytes-len(fragment) {
		t.Fatalf("line buffer holds %d bytes, want it filled to about %d", len(long), maxLineBytes)
	}
}

// TestReadDoesNotDecodeOtherActors checks the UID search that comes before
// decoding: a line of another actor must cost no allocation.
func TestReadDoesNotDecodeOtherActors(t *testing.T) {
	const foreignLines = 2000
	var input strings.Builder
	for i := range foreignLines {
		input.WriteString(logLine(t0.Add(time.Duration(i)), actorRecord(otherUID, "noise")))
	}
	log := input.String()
	s := &podStream{records: make(chan Record), stop: func() {}}
	reader := strings.NewReader(log)
	allocs := testing.AllocsPerRun(5, func() {
		reader.Reset(log)
		if err := s.read(t.Context(), reader, testUID, time.Time{}); !errors.Is(err, io.EOF) {
			t.Fatalf("read error = %v", err)
		}
	})
	// The read buffer and the UID to search for are allocated once for each
	// read. Decoding would allocate several times for each line.
	if allocs > 50 {
		t.Errorf("reading %d lines of another actor made %.0f allocations, want a number that does not grow with the lines", foreignLines, allocs)
	}
}

func TestReadResumesAfterPosition(t *testing.T) {
	// The API server passes whole seconds to the kubelet, so the lines of
	// the last second come again.
	after := t0.Add(2)
	input := logLine(t0, actorRecord(testUID, "old 0")) +
		logLine(t0.Add(1), actorRecord(testUID, "old 1")) +
		logLine(after, actorRecord(testUID, "old 2")) +
		logLine(t0.Add(3), actorRecord(testUID, "new 3")) +
		logLine(t0.Add(4), actorRecord(otherUID, "foreign"))

	records, s, _ := readAll(t, strings.NewReader(input), after)
	wantLines(t, records, "new 3")
	if got, want := s.Position(), t0.Add(4); !got.Equal(want) {
		t.Errorf("position = %v, want %v", got, want)
	}

	// A reconnect that reads nothing new must keep the position.
	records, s, _ = readAll(t, strings.NewReader(logLine(t0, actorRecord(testUID, "old 0"))), after)
	wantLines(t, records)
	if got := s.Position(); !got.Equal(after) {
		t.Errorf("position = %v, want it kept at %v", got, after)
	}
}

// blockingReader returns its data in one Read and then blocks until release
// is closed, as a connection does after Close cancelled its request.
type blockingReader struct {
	data    string
	release chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if r.data != "" {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	<-r.release
	return 0, context.Canceled
}

func TestCloseDeliversLinesAlreadyRead(t *testing.T) {
	upstream := &blockingReader{
		data: logLine(t0, actorRecord(testUID, "one")) + logLine(t0.Add(1), actorRecord(testUID, "two")) +
			strings.TrimSuffix(logLine(t0.Add(2), actorRecord(testUID, "cut off")), "\n"),
		release: make(chan struct{}),
	}
	s := &podStream{records: make(chan Record), stop: func() { close(upstream.release) }}
	done := make(chan error, 1)
	go func() {
		err := s.read(t.Context(), upstream, testUID, time.Time{})
		close(s.records)
		done <- err
	}()

	// The reader holds both lines and waits for a receiver. Close must not
	// lose them.
	s.Close()
	var got []Record
	for record := range s.Records() {
		got = append(got, record)
	}
	wantLines(t, got, "one", "two")
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("read error = %v, want the cancellation", err)
	}
}

// fakeAPI is a Kubernetes API server that serves one pod's log.
type fakeAPI struct {
	mu       sync.Mutex
	requests []*http.Request
	// serve writes the response. It is called with the request.
	serve func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	f.serve(w, r)
}

func (f *fakeAPI) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeAPI) request(t *testing.T, i int) *http.Request {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.requests) {
		t.Fatalf("the API server got %d requests, want more than %d", len(f.requests), i)
	}
	return f.requests[i]
}

func newPodLogs(t *testing.T, api *fakeAPI, token string) *PodLogs {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &PodLogs{URL: server.URL, HTTP: server.Client(), TokenFile: tokenFile}
}

// collect returns the records of a stream that ends by itself.
func collect(t *testing.T, s Stream) []Record {
	t.Helper()
	var records []Record
	timeout := time.After(10 * time.Second)
	for {
		select {
		case record, ok := <-s.Records():
			if !ok {
				return records
			}
			records = append(records, record)
		case <-timeout:
			t.Fatal("the stream did not end")
		}
	}
}

func TestOpenRequestsLiveWorkerLog(t *testing.T) {
	api := &fakeAPI{serve: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, logLine(t0, actorRecord(testUID, "hello")))
	}}
	c := newPodLogs(t, api, "token-1")

	s := c.Open(t.Context(), testTarget, time.Time{})
	wantLines(t, collect(t, s), "hello")
	if err := s.Err(); !errors.Is(err, io.EOF) {
		t.Errorf("Err = %v, want io.EOF when the log ends", err)
	}
	r := api.request(t, 0)
	if got, want := r.URL.Path, "/api/v1/namespaces/workers/pods/worker-0/log"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	wantQuery := url.Values{"container": {"worker"}, "follow": {"true"}, "timestamps": {"true"}, "sinceSeconds": {"1"}}
	if got := r.URL.Query(); got.Encode() != wantQuery.Encode() {
		t.Errorf("query = %q, want %q", got.Encode(), wantQuery.Encode())
	}
	if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
		t.Errorf("Authorization = %q, want the service-account token", got)
	}

	// A resumed stream asks for the lines from the last host timestamp, in
	// whole seconds, and never for a number of seconds.
	collect(t, c.Open(t.Context(), testTarget, s.Position()))
	wantQuery = url.Values{"container": {"worker"}, "follow": {"true"}, "timestamps": {"true"}, "sinceTime": {"2026-12-01T10:00:00Z"}}
	if got := api.request(t, 1).URL.Query(); got.Encode() != wantQuery.Encode() {
		t.Errorf("resume query = %q, want %q", got.Encode(), wantQuery.Encode())
	}
}

func TestOpenReadsTokenForEachConnection(t *testing.T) {
	api := &fakeAPI{serve: func(http.ResponseWriter, *http.Request) {}}
	c := newPodLogs(t, api, "before-rotation")
	collect(t, c.Open(t.Context(), testTarget, time.Time{}))
	if err := os.WriteFile(c.TokenFile, []byte("after-rotation"), 0o600); err != nil {
		t.Fatal(err)
	}
	collect(t, c.Open(t.Context(), testTarget, time.Time{}))

	for i, want := range []string{"Bearer before-rotation", "Bearer after-rotation"} {
		if got := api.request(t, i).Header.Get("Authorization"); got != want {
			t.Errorf("request %d: Authorization = %q, want %q", i, got, want)
		}
	}

	c.TokenFile = filepath.Join(t.TempDir(), "missing")
	s := c.Open(t.Context(), testTarget, time.Time{})
	collect(t, s)
	if s.Err() == nil {
		t.Error("Err = nil, want an error when the token cannot be read")
	}
}

func TestOpenErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		want   error
	}{
		{"forbidden", http.StatusForbidden, ErrNotPermitted},
		{"pod not found", http.StatusNotFound, ErrWorkerGone},
		{"unauthorized", http.StatusUnauthorized, nil},
		{"server error", http.StatusInternalServerError, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{serve: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, "upstream-detail")
			}}
			s := newPodLogs(t, api, "token").Open(t.Context(), testTarget, time.Time{})
			if records := collect(t, s); len(records) != 0 {
				t.Errorf("got %d records from an error response", len(records))
			}
			err := s.Err()
			if err == nil {
				t.Fatal("Err = nil, want an error")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("Err = %v, want %v", err, tt.want)
			}
			if tt.want == nil && (errors.Is(err, ErrNotPermitted) || errors.Is(err, ErrWorkerGone)) {
				t.Errorf("Err = %v, want an error a retry can fix", err)
			}
			if strings.Contains(err.Error(), "upstream-detail") {
				t.Errorf("Err = %v, which repeats the response body", err)
			}
		})
	}
}

func TestOpenChecksNamespaceBeforeRequest(t *testing.T) {
	api := &fakeAPI{serve: func(http.ResponseWriter, *http.Request) {}}
	c := newPodLogs(t, api, "token")
	c.Namespaces = []string{"other-workers"}
	s := c.Open(t.Context(), testTarget, time.Time{})
	collect(t, s)
	if err := s.Err(); !errors.Is(err, ErrNotPermitted) {
		t.Errorf("Err = %v, want ErrNotPermitted", err)
	}
	if got := api.requestCount(); got != 0 {
		t.Errorf("the API server got %d requests for a namespace that is not allowed", got)
	}

	c.Namespaces = []string{"other-workers", "workers"}
	s = c.Open(t.Context(), testTarget, time.Time{})
	collect(t, s)
	if err := s.Err(); !errors.Is(err, io.EOF) {
		t.Errorf("Err = %v for an allowed namespace, want io.EOF", err)
	}
}

func TestOpenNeedsTarget(t *testing.T) {
	api := &fakeAPI{serve: func(http.ResponseWriter, *http.Request) {}}
	c := newPodLogs(t, api, "token")
	for _, target := range []Target{
		{WorkerNamespace: "workers", WorkerPod: "worker-0"},
		{ActorUID: testUID, WorkerPod: "worker-0"},
		{ActorUID: testUID, WorkerNamespace: "workers"},
	} {
		s := c.Open(t.Context(), target, time.Time{})
		collect(t, s)
		if s.Err() == nil {
			t.Errorf("Err = nil for target %+v", target)
		}
	}
}

// TestQuietWorker serves a worker that writes nothing at first. The API server
// then sends no response headers, and the stream must wait.
func TestQuietWorker(t *testing.T) {
	const quiet = 500 * time.Millisecond
	protocol := make(chan int, 1)
	api := &fakeAPI{serve: func(w http.ResponseWriter, r *http.Request) {
		protocol <- r.ProtoMajor
		select {
		case <-time.After(quiet):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, logLine(t0, actorRecord(testUID, "after the quiet time")))
	}}
	server := httptest.NewUnstartedServer(api)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := newTransport(roots)
	t.Cleanup(transport.CloseIdleConnections)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &PodLogs{URL: server.URL, HTTP: &http.Client{Transport: transport, CheckRedirect: noRedirect}, TokenFile: tokenFile}

	start := time.Now()
	s := c.Open(t.Context(), testTarget, time.Time{})
	if elapsed := time.Since(start); elapsed > quiet/2 {
		t.Errorf("Open took %v: it must not wait for the worker's first line", elapsed)
	}
	wantLines(t, collect(t, s), "after the quiet time")
	if got := <-protocol; got != 2 {
		t.Errorf("the request used HTTP/%d, want HTTP/2, which has the health pings", got)
	}
}

func TestTransportHasNoHeaderTimeout(t *testing.T) {
	transport := newTransport(x509.NewCertPool())
	if transport.ResponseHeaderTimeout != 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want none: a quiet worker sends no headers", transport.ResponseHeaderTimeout)
	}
	if transport.HTTP2 == nil || transport.HTTP2.SendPingTimeout <= 0 || transport.HTTP2.PingTimeout <= 0 {
		t.Errorf("HTTP2 = %+v, want health pings, which find a dead connection", transport.HTTP2)
	}
	if transport.TLSHandshakeTimeout <= 0 {
		t.Error("TLSHandshakeTimeout is not set")
	}
	if got := transport.TLSClientConfig.MinVersion; got < tls.VersionTLS12 {
		t.Errorf("TLS MinVersion = %#x, want TLS 1.2 or later", got)
	}
}

func TestCancellationClosesUpstream(t *testing.T) {
	for _, tt := range []struct {
		name string
		// end stops the stream, by its Close or by the caller's context.
		end func(s Stream, cancel context.CancelFunc)
	}{
		{"Close", func(s Stream, _ context.CancelFunc) { s.Close() }},
		{"context", func(_ Stream, cancel context.CancelFunc) { cancel() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstreamClosed := make(chan struct{})
			api := &fakeAPI{serve: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, logLine(t0, actorRecord(testUID, "first")))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(upstreamClosed)
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := newPodLogs(t, api, "token").Open(ctx, testTarget, time.Time{})
			select {
			case record := <-s.Records():
				if record.Line != "first" {
					t.Fatalf("record = %q, want first", record.Line)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no record from a live stream")
			}

			tt.end(s, cancel)
			select {
			case <-upstreamClosed:
			case <-time.After(10 * time.Second):
				t.Fatal("the request to the API server stayed open")
			}
			collect(t, s)
			if err := s.Err(); err != nil {
				t.Errorf("Err = %v, want nil after the stream was stopped", err)
			}
			s.Close()
		})
	}
}

func TestInClusterNeedsServiceAccount(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := InCluster(nil); !errors.Is(err, ErrNotInCluster) {
		t.Fatalf("InCluster error = %v outside a cluster, want ErrNotInCluster", err)
	}
}
