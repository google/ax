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

package interactions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// HTTPError is a request error mapped to an HTTP status and Interactions error code.
type HTTPError struct {
	Status  int
	Code    string
	Message string
}

func (e *HTTPError) Error() string { return e.Message }

// ReadCreateRequest validates Content-Type, drains r.Body to EOF (capped at
// MaxBodyBytes) so Go's HTTP/1.1 server enables disconnect detection on
// r.Context(), and decodes a CreateRequest.
func ReadCreateRequest(r *http.Request) (*CreateRequest, error) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			return nil, &HTTPError{
				Status:  http.StatusUnsupportedMediaType,
				Code:    "invalid_argument",
				Message: "Content-Type must be application/json",
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, &HTTPError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_argument",
			Message: "failed to read request body",
		}
	}
	if len(data) > MaxBodyBytes {
		return nil, &HTTPError{
			Status:  http.StatusRequestEntityTooLarge,
			Code:    "invalid_argument",
			Message: fmt.Sprintf("request body exceeds %d bytes", MaxBodyBytes),
		}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, &HTTPError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_argument",
			Message: "request body is required",
		}
	}
	var req CreateRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, &HTTPError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_argument",
			Message: fmt.Sprintf("invalid JSON body: %v", err),
		}
	}
	return &req, nil
}

// ParseGetQuery validates the query parameters of GET /v1beta/interactions/{id}.
func ParseGetQuery(r *http.Request) (includeInput bool, err error) {
	q := r.URL.Query()
	if raw := q.Get("stream"); raw != "" {
		stream, err := strconv.ParseBool(raw)
		if err != nil {
			return false, errors.New("stream must be a boolean")
		}
		if stream {
			return false, errors.New("streaming GET is not supported yet")
		}
	}
	if q.Get("last_event_id") != "" {
		return false, errors.New("last_event_id requires stream=true")
	}
	if raw := q.Get("include_input"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return false, errors.New("include_input must be a boolean")
		}
		includeInput = v
	}
	return includeInput, nil
}

// WriteJSON writes v as JSON with standard response headers.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError writes a JSON ErrorResponse matching the Interactions API schema.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	body, _ := json.Marshal(ErrorResponse{Error: Error{Code: code, Message: message}})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteHTTPError writes err as an HTTP error response if it is an *HTTPError,
// or a 400 invalid_argument response otherwise.
func WriteHTTPError(w http.ResponseWriter, err error) {
	var he *HTTPError
	if errors.As(err, &he) {
		WriteError(w, he.Status, he.Code, he.Message)
		return
	}
	WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
}

// SSEWriter writes Interactions API Server-Sent Events to an http.ResponseWriter.
type SSEWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

// NewSSEWriter sends the SSE response headers and flushes them immediately.
func NewSSEWriter(w http.ResponseWriter) *SSEWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	sw := &SSEWriter{w: w, rc: http.NewResponseController(w)}
	_ = sw.rc.Flush()
	return sw
}

// Event writes one SSE event and flushes it.
func (s *SSEWriter) Event(ev SSEEvent) error {
	if !validSSEField(ev.EventType) || (ev.EventID != "" && !validSSEField(ev.EventID)) {
		return errors.New("invalid SSE event header field")
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if ev.EventID != "" {
		buf.WriteString("id: ")
		buf.WriteString(ev.EventID)
		buf.WriteByte('\n')
	}
	buf.WriteString("event: ")
	buf.WriteString(ev.EventType)
	buf.WriteString("\ndata: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	if _, err := s.w.Write(buf.Bytes()); err != nil {
		return err
	}
	_ = s.rc.Flush()
	return nil
}

// Keepalive writes an SSE comment frame to keep idle connections alive.
func (s *SSEWriter) Keepalive() error {
	if _, err := io.WriteString(s.w, ": keepalive\n\n"); err != nil {
		return err
	}
	_ = s.rc.Flush()
	return nil
}

// Done writes the terminal [DONE] sentinel expected by GenAI SDKs.
func (s *SSEWriter) Done() error {
	if _, err := io.WriteString(s.w, "event: done\ndata: [DONE]\n\n"); err != nil {
		return err
	}
	_ = s.rc.Flush()
	return nil
}

func validSSEField(v string) bool {
	return v != "" && !strings.ContainsAny(v, "\r\n\x00")
}

// SSEReader reads Interactions API SSE frames from an io.Reader, enforcing
// MaxSSEEventBytes per frame and requiring the [DONE] sentinel for a clean EOF.
type SSEReader struct {
	r    *bufio.Reader
	done bool
}

// NewSSEReader wraps r as an SSEReader.
func NewSSEReader(r io.Reader) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// Next reads the next SSE frame. It returns keepalive=true for comment-only
// frames, io.EOF after the [DONE] sentinel, and io.ErrUnexpectedEOF if the
// stream closes before [DONE].
func (s *SSEReader) Next() (ev SSEEvent, keepalive bool, err error) {
	if s.done {
		return SSEEvent{}, false, io.EOF
	}
	var (
		data       bytes.Buffer
		hasData    bool
		hasComment bool
		frameBytes int
	)
	for {
		line, readErr := s.readLine(MaxSSEEventBytes - frameBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return SSEEvent{}, false, readErr
		}
		frameBytes += len(line)
		line = strings.TrimRight(line, "\r\n")

		if line == "" {
			if hasData {
				payload := data.String()
				if payload == "[DONE]" {
					s.done = true
					return SSEEvent{}, false, io.EOF
				}
				var parsed SSEEvent
				if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
					return SSEEvent{}, false, fmt.Errorf("decoding SSE event: %w", err)
				}
				return parsed, false, nil
			}
			if hasComment {
				return SSEEvent{}, true, nil
			}
			if errors.Is(readErr, io.EOF) {
				return SSEEvent{}, false, io.ErrUnexpectedEOF
			}
			frameBytes = 0
			continue
		}

		if strings.HasPrefix(line, ":") {
			hasComment = true
		} else if field, val, ok := strings.Cut(line, ":"); ok && field == "data" {
			val = strings.TrimPrefix(val, " ")
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(val)
			hasData = true
		}

		if errors.Is(readErr, io.EOF) {
			return SSEEvent{}, false, io.ErrUnexpectedEOF
		}
	}
}

func (s *SSEReader) readLine(limit int) (string, error) {
	if limit <= 0 {
		return "", fmt.Errorf("SSE event exceeds %d bytes", MaxSSEEventBytes)
	}
	var buf []byte
	for {
		frag, err := s.r.ReadSlice('\n')
		if len(buf)+len(frag) > limit {
			return "", fmt.Errorf("SSE event exceeds %d bytes", MaxSSEEventBytes)
		}
		buf = append(buf, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(buf), err
	}
}
