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
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"time"

	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

//go:embed ui
var uiFiles embed.FS

// uiCSP lets the UI load only its own script and stylesheet and talk only to
// this server. No inline scripts or styles are allowed.
const uiCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var protoMarshal = protojson.MarshalOptions{UseProtoNames: true}

// newUIHandler serves the static web UI and its private JSON/SSE bridge under
// /ui/. It delegates session operations to AgentService while also exposing
// the server's registered agent list and per-input agent selection to the UI.
func (s *Server) newUIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /ui/", uiHandler())
	mux.Handle("GET /ui", http.RedirectHandler("/ui/", http.StatusFound))
	mux.HandleFunc("GET /ui/api/meta", s.uiMeta)
	mux.HandleFunc("POST /ui/api/sessions", s.uiCreateSession)
	mux.HandleFunc("POST /ui/api/send", s.uiSend)
	mux.HandleFunc("GET /ui/api/sessions/{id}", s.uiGetSession)
	mux.HandleFunc("GET /ui/api/sessions/{id}/events", s.uiStreamEvents)
	mux.HandleFunc("POST /ui/api/sessions/{id}/cancel", s.uiCancel)
	mux.HandleFunc("POST /ui/api/sessions/{id}/permission", s.uiAnswerPermission)
	mux.HandleFunc("POST /ui/api/sessions/{id}/compact", s.uiCompact)
	mux.HandleFunc("DELETE /ui/api/sessions/{id}", s.uiDeleteSession)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
	})
	return s.recoverer(s.logRequests(securityHeaders(localOnly(jsonErrors(mux)))))
}

// uiHandler serves the static web UI assets under /ui/.
func uiHandler() http.Handler {
	sub, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		panic(err) // the files are embedded at build time
	}
	files := http.StripPrefix("/ui/", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", uiCSP)
		files.ServeHTTP(w, r)
	})
}

type uiAgentInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Available   bool   `json:"available"`
	Binary      string `json:"binary,omitempty"`
}

func (s *Server) uiMeta(w http.ResponseWriter, r *http.Request) {
	agents := make([]uiAgentInfo, 0)
	for _, h := range s.mgr.Registry().List() {
		info := uiAgentInfo{Name: h.Name(), DisplayName: h.DisplayName()}
		if bin, err := h.Binary(); err == nil {
			info.Available, info.Binary = true, bin
		}
		agents = append(agents, info)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       Version,
		"workdir":       s.mgr.WorkDir(),
		"default_agent": s.agent.Name(),
		"agents":        agents,
	})
}

func (s *Server) uiCreateSession(w http.ResponseWriter, r *http.Request) {
	var req v1alpha1.CreateSessionRequest
	agent, ok := decodeProtoWithAgent(w, r, &req)
	if !ok {
		return
	}
	sess, activeAgent, err := s.createSession(&req, agent)
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	writeProtoWithAgent(w, http.StatusOK, sess, activeAgent)
}

func (s *Server) uiSend(w http.ResponseWriter, r *http.Request) {
	var req v1alpha1.SendRequest
	agent, ok := decodeProtoWithAgent(w, r, &req)
	if !ok {
		return
	}
	sess, activeAgent, err := s.send(&req, agent)
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	writeProtoWithAgent(w, http.StatusOK, sess, activeAgent)
}

func decodeProtoWithAgent(w http.ResponseWriter, r *http.Request, msg proto.Message) (string, bool) {
	body, ok := readBody(w, r)
	if !ok {
		return "", false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a valid JSON object")
		return "", false
	}
	var agent string
	if raw, has := fields["agent"]; has {
		if err := json.Unmarshal(raw, &agent); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "agent must be a string")
			return "", false
		}
		delete(fields, "agent")
		var err error
		if body, err = json.Marshal(fields); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a valid JSON object")
			return "", false
		}
	}
	if err := protojson.Unmarshal(body, msg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return "", false
	}
	return agent, true
}

func (s *Server) uiGetSession(w http.ResponseWriter, r *http.Request) {
	id, err := validateSessionRef("", r.PathValue("id"))
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	sess, err := s.mgr.Get(id)
	if err != nil {
		writeGRPCError(w, s.grpcError(err))
		return
	}
	info := sess.Info()
	writeProtoWithAgent(w, http.StatusOK, sessionToProto(info), info.Agent)
}

func (s *Server) uiCancel(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Cancel(r.Context(), &v1alpha1.CancelRequest{SessionId: r.PathValue("id")}); err != nil {
		writeGRPCError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) uiAnswerPermission(w http.ResponseWriter, r *http.Request) {
	var req v1alpha1.AnswerPermissionRequest
	if !decodeProto(w, r, &req) {
		return
	}
	req.SessionId = r.PathValue("id")
	if _, err := s.AnswerPermission(r.Context(), &req); err != nil {
		writeGRPCError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) uiCompact(w http.ResponseWriter, r *http.Request) {
	resp, err := s.CompactSession(r.Context(), &v1alpha1.CompactSessionRequest{SessionId: r.PathValue("id")})
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	writeProtoWithAgent(w, http.StatusOK, resp, "")
}

func (s *Server) uiDeleteSession(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DeleteSession(r.Context(), &v1alpha1.DeleteSessionRequest{SessionId: r.PathValue("id")}); err != nil {
		writeGRPCError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) uiStreamEvents(w http.ResponseWriter, r *http.Request) {
	id, err := validateSessionRef("", r.PathValue("id"))
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	var since int64
	if v := r.URL.Query().Get("since"); v != "" {
		since, err = strconv.ParseInt(v, 10, 64)
	} else if v := r.Header.Get("Last-Event-ID"); v != "" {
		since, err = strconv.ParseInt(v, 10, 64)
	}
	if err != nil || since < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "since must be a non-negative integer")
		return
	}
	sess, err := s.mgr.Get(id)
	if err != nil {
		writeGRPCError(w, s.grpcError(err))
		return
	}
	replay, ch, cancel := sess.Subscribe(since)
	defer cancel()

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	writeEvent := func(ev session.StreamEvent) (closed bool, err error) {
		pb, ok := eventToProto(ev)
		if !ok {
			return false, nil
		}
		data, err := marshalProtoWithAgent(pb, ev.Agent)
		if err != nil {
			return false, err
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", pb.GetSeq(), eventKind(pb), data); err != nil {
			return false, err
		}
		return ev.Type == session.EventStatus && ev.Status == string(session.StatusClosed), rc.Flush()
	}

	for _, ev := range replay {
		if closed, err := writeEvent(ev); closed || err != nil {
			return
		}
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if closed, err := writeEvent(ev); closed || err != nil {
				return
			}
		}
	}
}

func eventKind(ev *v1alpha1.Event) string {
	switch ev.GetType().(type) {
	case *v1alpha1.Event_State:
		return "state"
	case *v1alpha1.Event_Input:
		return "input"
	case *v1alpha1.Event_Output:
		return "output"
	case *v1alpha1.Event_Thinking:
		return "thinking"
	case *v1alpha1.Event_ToolUse:
		return "tool_use"
	case *v1alpha1.Event_ToolResult:
		return "tool_result"
	case *v1alpha1.Event_Error:
		return "error"
	case *v1alpha1.Event_PermissionRequest:
		return "permission_request"
	case *v1alpha1.Event_PermissionResponse:
		return "permission_response"
	default:
		return "event"
	}
}

// ---- JSON helpers -----------------------------------------------------------

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func marshalProtoWithAgent(msg proto.Message, agent string) ([]byte, error) {
	data, err := protoMarshal.Marshal(msg)
	if err != nil || agent == "" {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return nil, err
	}
	fields["agent"] = encoded
	return json.Marshal(fields)
}

func writeProtoWithAgent(w http.ResponseWriter, code int, msg proto.Message, agent string) {
	data, err := marshalProtoWithAgent(msg, agent)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, code int, errCode, msg string) {
	var e apiError
	e.Error.Code, e.Error.Message = errCode, msg
	writeJSON(w, code, e)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body too large")
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "could not read request body")
		return nil, false
	}
	return body, true
}

func decodeProto(w http.ResponseWriter, r *http.Request, msg proto.Message) bool {
	body, ok := readBody(w, r)
	if !ok {
		return false
	}
	if err := protojson.Unmarshal(body, msg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return false
	}
	return true
}

func writeGRPCError(w http.ResponseWriter, err error) {
	st := status.Convert(err)
	switch st.Code() {
	case codes.InvalidArgument:
		writeError(w, http.StatusBadRequest, "invalid_request", st.Message())
	case codes.NotFound:
		writeError(w, http.StatusNotFound, "not_found", st.Message())
	case codes.AlreadyExists:
		writeError(w, http.StatusConflict, "already_exists", st.Message())
	case codes.FailedPrecondition:
		writeError(w, http.StatusConflict, "failed_precondition", st.Message())
	case codes.ResourceExhausted:
		writeError(w, http.StatusTooManyRequests, "resource_exhausted", st.Message())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}
