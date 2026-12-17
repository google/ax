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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// maxLineBytes is the longest line of a worker's log that is decoded,
	// with its timestamp. A longer line is read to its end and discarded. A
	// v1.1.0 worker writes records of at most about 200 KiB, but the log is
	// shared, so the limit must hold for whatever any writer puts there.
	maxLineBytes = 1 << 20
	// readBufferBytes is the size of the read buffer. A line that fits is
	// handled in place, with no copy.
	readBufferBytes = 64 << 10
	// workerContainer is the container of a worker pod that writes the
	// actors' output.
	workerContainer = "worker"

	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// PodLogs is the Source that reads worker pod logs from the Kubernetes API. It
// needs `get` on `pods/log` in each worker-pool namespace; see
// deploy/task-logs-rbac.yaml.
type PodLogs struct {
	// URL is the base URL of the Kubernetes API server.
	URL  string
	HTTP *http.Client
	// TokenFile holds the bearer token. It is read for each connection,
	// because the kubelet replaces a service-account token before it expires.
	TokenFile string
	// Namespaces, when not empty, are the only namespaces whose worker logs
	// are read.
	Namespaces []string
}

// ErrNotInCluster means the process does not run in a Kubernetes pod, so there
// are no worker pod logs for it to read.
var ErrNotInCluster = errors.New("tasklogs: not running in a Kubernetes cluster")

// InCluster returns a PodLogs that uses the pod's service account. namespaces
// is PodLogs.Namespaces. The error is ErrNotInCluster outside a cluster.
func InCluster(namespaces []string) (*PodLogs, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	if host == "" {
		return nil, fmt.Errorf("%w: KUBERNETES_SERVICE_HOST is not set", ErrNotInCluster)
	}
	port := os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = "443"
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("reading the Kubernetes CA bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the Kubernetes CA bundle holds no certificate")
	}
	return &PodLogs{
		URL:        "https://" + net.JoinHostPort(host, port),
		HTTP:       &http.Client{Transport: newTransport(roots), CheckRedirect: noRedirect},
		TokenFile:  serviceAccountDir + "/token",
		Namespaces: namespaces,
	}, nil
}

// newTransport returns the transport for log streams.
//
// It sets no ResponseHeaderTimeout. The API server sends its response headers
// only when the kubelet sends its own, and the kubelet sends them with the
// first log line. A worker that writes nothing therefore sends no headers,
// for as long as it is quiet, and that is not a failure.
//
// A connection that died is found another way. The dial and the TLS handshake
// keep the timeouts of http.DefaultTransport. After that, HTTP/2 pings the
// server when the connection carries nothing for 30 seconds, and closes the
// connection if no answer comes in 15.
func newTransport(roots *x509.CertPool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
	return transport
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Open implements Source.
func (c *PodLogs) Open(ctx context.Context, target Target, after time.Time) Stream {
	upstream, cancel := context.WithCancel(ctx)
	s := &podStream{records: make(chan Record), stop: cancel, position: after}
	go func() {
		defer close(s.records)
		defer cancel()
		err := c.follow(ctx, upstream, s, target, after)
		// The stream was stopped on purpose, so the read error that the
		// stop caused is not a failure.
		if s.closed.Load() || ctx.Err() != nil {
			return
		}
		s.err = err
	}()
	return s
}

// follow reads target's worker log until it ends. ctx bounds delivery and
// upstream bounds the request, so that Close can end the request and still
// have the lines that were read delivered.
func (c *PodLogs) follow(ctx, upstream context.Context, s *podStream, target Target, after time.Time) error {
	body, err := c.connect(upstream, target, after)
	if err != nil {
		return err
	}
	defer body.Close()
	return s.read(ctx, body, target.ActorUID, after)
}

// connect requests the worker container's log. It asks for the host timestamp
// of each line and for no history.
func (c *PodLogs) connect(ctx context.Context, target Target, after time.Time) (io.ReadCloser, error) {
	if target.ActorUID == "" || target.WorkerNamespace == "" || target.WorkerPod == "" {
		return nil, errors.New("tasklogs: target needs an actor UID and a worker pod")
	}
	if len(c.Namespaces) > 0 && !slices.Contains(c.Namespaces, target.WorkerNamespace) {
		return nil, fmt.Errorf("%w: namespace %q is not in the allowed list", ErrNotPermitted, target.WorkerNamespace)
	}
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the Kubernetes service-account token: %w", err)
	}

	query := url.Values{"container": {workerContainer}, "follow": {"true"}, "timestamps": {"true"}}
	if after.IsZero() {
		// The kubelet measures this second with the clock that stamps the
		// lines. A time from ax-server's clock could be ahead of that clock
		// and hide new lines, or behind it and replay old ones.
		query.Set("sinceSeconds", "1")
	} else {
		// after is one of the kubelet's own timestamps. The API server
		// passes whole seconds on, so read drops the lines that come again.
		query.Set("sinceTime", after.UTC().Format(time.RFC3339))
	}
	endpoint := c.URL + "/api/v1/namespaces/" + url.PathEscape(target.WorkerNamespace) +
		"/pods/" + url.PathEscape(target.WorkerPod) + "/log?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("building the worker log request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("requesting worker logs: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, nil
	case http.StatusForbidden:
		err = fmt.Errorf("%w: ax-server may not get pods/log in namespace %q", ErrNotPermitted, target.WorkerNamespace)
	case http.StatusNotFound:
		err = fmt.Errorf("%w: pod %s/%s", ErrWorkerGone, target.WorkerNamespace, target.WorkerPod)
	default:
		err = fmt.Errorf("worker logs returned HTTP %d", resp.StatusCode)
	}
	resp.Body.Close()
	return nil, err
}

// podStream is the Stream of PodLogs.
type podStream struct {
	records chan Record
	// stop ends the request to the API server.
	stop    context.CancelFunc
	closed  atomic.Bool
	dropped atomic.Int64
	// err and position are written before records is closed, and read after.
	err      error
	position time.Time
}

func (s *podStream) Records() <-chan Record { return s.records }
func (s *podStream) Err() error             { return s.err }
func (s *podStream) Position() time.Time    { return s.position }
func (s *podStream) Dropped() int64         { return s.dropped.Load() }

func (s *podStream) Close() {
	s.closed.Store(true)
	s.stop()
}

// read delivers the records for uid from a worker's log until the log ends,
// and returns the error that ended it. A line that was cut off by the end is
// not delivered, and Position stays before it.
//
// The log holds the output of each actor on the worker. A line of another
// actor costs one search for the UID and no allocation. A line longer than
// maxLineBytes, from any actor, is read to its end and counted, and the next
// line is read as usual. Thus the lines waiting to be decoded take at most
// maxLineBytes plus the read buffer. Decoding a record of this actor takes up
// to about twice the record's size more, until the record is delivered.
func (s *podStream) read(ctx context.Context, body io.Reader, uid string, after time.Time) error {
	needle := uidNeedle(uid)
	reader := bufio.NewReaderSize(body, readBufferBytes)
	var (
		// long joins a line that is longer than the read buffer.
		long      []byte
		oversized bool
		// last is the timestamp of the last complete line, not yet parsed.
		last []byte
		// replaying is set while lines that the earlier Stream read come
		// again.
		replaying = !after.IsZero()
	)
	defer func() {
		if stamp, err := time.Parse(time.RFC3339Nano, string(last)); err == nil {
			s.position = stamp
		}
	}()

	// isNew records the timestamp of a complete line and reports whether the
	// line is new, which is false for a line that the earlier Stream read.
	isNew := func(stamp []byte) bool {
		if replaying {
			at, err := time.Parse(time.RFC3339Nano, string(stamp))
			if err != nil || !at.After(after) {
				return false
			}
			replaying = false
		}
		last = append(last[:0], stamp...)
		return true
	}

	// deliver sends the record of a complete line, if the line is this
	// actor's. It reports false when ctx ended.
	deliver := func(line []byte) bool {
		stamp, payload, ok := splitTimestamp(line)
		if !ok || !isNew(stamp) || !bytes.Contains(payload, needle) {
			return true
		}
		at, err := time.Parse(time.RFC3339Nano, string(stamp))
		if err != nil {
			return true
		}
		container, text, ok := parseRecord(payload, uid)
		if !ok {
			return true
		}
		select {
		case s.records <- Record{Timestamp: at, Container: container, Line: text}:
			return true
		case <-ctx.Done():
			return false
		}
	}

	for {
		fragment, err := reader.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
		complete := err == nil
		if complete && len(long) == 0 {
			if !deliver(fragment) {
				return ctx.Err()
			}
			continue
		}
		// Once a line is too long, long keeps only its start, which holds
		// the timestamp.
		if !oversized {
			if len(long)+len(fragment) > maxLineBytes {
				oversized = true
			} else {
				long = appendBounded(long, fragment)
			}
		}
		if !complete {
			continue
		}
		if oversized {
			if stamp, _, ok := splitTimestamp(long); ok && isNew(stamp) {
				s.dropped.Add(1)
			}
		} else if !deliver(long) {
			return ctx.Err()
		}
		long, oversized = long[:0], false
	}
}

// appendBounded appends src to dst. Unlike append, it never makes the capacity
// of dst more than maxLineBytes, which the caller keeps the length within.
func appendBounded(dst, src []byte) []byte {
	if need := len(dst) + len(src); need > cap(dst) {
		grown := make([]byte, len(dst), min(max(2*cap(dst), need), maxLineBytes))
		copy(grown, dst)
		dst = grown
	}
	return append(dst, src...)
}

// maxTimestampBytes is more than the longest timestamp the kubelet writes.
const maxTimestampBytes = 40

// splitTimestamp splits a line of a log read with timestamps=true into the
// kubelet's RFC 3339 timestamp and the line that the container wrote, without
// its line ending. It reports false for a line that has no timestamp.
func splitTimestamp(line []byte) (stamp, payload []byte, ok bool) {
	head := line
	if len(head) > maxTimestampBytes {
		head = head[:maxTimestampBytes]
	}
	space := bytes.IndexByte(head, ' ')
	// The shortest timestamp is 2006-01-02T15:04:05Z.
	if space < 20 || line[4] != '-' || line[10] != 'T' {
		return nil, nil, false
	}
	payload = bytes.TrimSuffix(line[space+1:], []byte("\n"))
	payload = bytes.TrimSuffix(payload, []byte("\r"))
	return line[:space], payload, true
}
