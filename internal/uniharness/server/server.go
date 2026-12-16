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

// Package server exposes uniharness over the HTTP/REST + SSE Interactions API
// (/v1beta/interactions). Only foreground interactions (background=false) are
// supported.
package server

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/interactions"
	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/uuid"
)

// Version is reported in logs.
var Version = "0.1.0-dev"

const defaultKeepaliveInterval = 15 * time.Second

// Config configures the Interactions API server.
type Config struct {
	// Agent is the default registered harness name. Required.
	Agent string
	// PermissionMode is the permission mode passed to harnesses. Because the
	// Interactions API has no interactive approval endpoint, PermissionAsk is
	// rejected. Empty defaults to PermissionAcceptEdits.
	PermissionMode harness.PermissionMode
	// InteractionsDir, when non-empty, persists stored interactions across
	// restarts. Empty keeps them in memory.
	InteractionsDir string
	// KeepaliveInterval controls how often SSE comment keepalives are sent
	// while a streaming interaction is idle. Defaults to 15s.
	KeepaliveInterval time.Duration
	Logger            *slog.Logger
}

// Server serves the Interactions API backed by a uniharness session.Manager.
type Server struct {
	mgr               *session.Manager
	agent             harness.Harness
	permissionMode    harness.PermissionMode
	keepaliveInterval time.Duration
	log               *slog.Logger
	store             *recordStore
	handler           http.Handler

	mu      sync.Mutex
	records map[string]*record
	active  map[string]chan struct{}
}

// New builds the HTTP Interactions API server.
func New(mgr *session.Manager, cfg Config) (*Server, error) {
	if cfg.Agent == "" {
		return nil, errors.New("agent is required")
	}
	h, err := mgr.Registry().Get(cfg.Agent)
	if err != nil {
		return nil, fmt.Errorf("agent %q: %w", cfg.Agent, err)
	}
	pm := cfg.PermissionMode
	if pm == "" {
		pm = harness.PermissionAcceptEdits
	}
	switch pm {
	case harness.PermissionAcceptEdits, harness.PermissionBypass:
	case harness.PermissionAsk:
		return nil, errors.New("permission_mode \"ask\" is not supported by the Interactions API server")
	default:
		return nil, fmt.Errorf("invalid permission_mode %q", pm)
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = defaultKeepaliveInterval
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{
		mgr:               mgr,
		agent:             h,
		permissionMode:    pm,
		keepaliveInterval: cfg.KeepaliveInterval,
		log:               cfg.Logger,
		records:           make(map[string]*record),
		active:            make(map[string]chan struct{}),
	}
	if cfg.InteractionsDir != "" {
		st, err := newRecordStore(cfg.InteractionsDir)
		if err != nil {
			return nil, fmt.Errorf("interactions dir: %w", err)
		}
		s.store = st
		s.restore()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST "+interactions.BasePath, s.handleCreate)
	mux.HandleFunc("GET "+interactions.BasePath+"/{id}", s.handleGet)
	mux.HandleFunc("DELETE "+interactions.BasePath+"/{id}", s.handleDelete)
	mux.HandleFunc("POST "+interactions.BasePath+"/{id}/cancel", s.handleCancel)
	s.handler = s.withMiddleware(mux)
	return s, nil
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) restore() {
	now := interactions.FormatTime(time.Now())
	for _, rec := range s.store.loadAll(func(id string, err error) {
		s.log.Warn("skipping persisted interaction", "interaction", id, "err", err)
	}) {
		if rec.Interaction.Status == interactions.StatusInProgress {
			rec.Interaction.Status = interactions.StatusFailed
			rec.Interaction.Errors = append(rec.Interaction.Errors, interactions.Error{
				Code:    "interrupted",
				Message: "interaction interrupted by server restart",
			})
			rec.Interaction.Updated = now
			if err := s.store.save(rec); err != nil {
				s.log.Warn("updating interrupted interaction", "interaction", rec.Interaction.ID, "err", err)
			}
		}
		s.records[rec.Interaction.ID] = rec
	}
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	req, err := interactions.ReadCreateRequest(r)
	if err != nil {
		interactions.WriteHTTPError(w, err)
		return
	}
	if err := req.ValidateUnsupported(); err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	var model string
	if req.AgentConfig != nil {
		if req.AgentConfig.Gateway != nil || req.AgentConfig.Resources != nil {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", "agent_config.gateway and agent_config.resources are only supported by ax-server")
			return
		}
		if err := session.ValidateModel(req.AgentConfig.Model); err != nil {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
		model = req.AgentConfig.Model
	}
	prompt, err := interactions.ExtractInputText(req.Input)
	if err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	if err := session.ValidateInput(prompt); err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	shouldStore := req.ShouldStore()
	shouldStream := req.ShouldStream()
	if !shouldStore && req.PreviousInteractionID != "" {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", "store=false cannot be used with previous_interaction_id")
		return
	}

	p, rec, ix, done, ok := s.startInteraction(w, req, model, prompt, shouldStore)
	if !ok {
		return
	}
	sessionID := p.Session().ID()
	sess := p.Session()

	var (
		sb         stepBuilder
		sse        *interactions.SSEWriter
		clientGone bool
	)
	if shouldStream {
		sse = interactions.NewSSEWriter(w)
		if err := sse.Event(interactions.SSEEvent{
			EventType:   interactions.EventInteractionCreated,
			EventID:     sb.nextID(),
			Interaction: ix.ToSSE(),
		}); err != nil {
			clientGone = true
		}
	}

	emit := func(evs []interactions.SSEEvent) {
		if sse == nil || clientGone {
			return
		}
		for _, ev := range evs {
			if err := sse.Event(ev); err != nil {
				clientGone = true
				return
			}
		}
	}

	var keepalive <-chan time.Time
	if shouldStream {
		ticker := time.NewTicker(s.keepaliveInterval)
		defer ticker.Stop()
		keepalive = ticker.C
	}

	lastSeq := p.FirstSeq() - 1
	ctx := r.Context()
	terminal := false
	for !terminal {
		if clientGone || ctx.Err() != nil {
			clientGone = true
			_ = s.mgr.Cancel(sessionID)
			<-p.Done()
			break
		}
		replay, ch, unsub := sess.Subscribe(lastSeq)
		for _, ev := range replay {
			lastSeq = ev.Seq
			if ev.Type == session.EventStatus && (ev.Status == string(session.StatusIdle) || ev.Status == string(session.StatusClosed)) {
				terminal = true
				break
			}
			emit(sb.onEvent(ev))
		}
		for !terminal {
			select {
			case <-ctx.Done():
				clientGone = true
				_ = s.mgr.Cancel(sessionID)
				<-p.Done()
				terminal = true
			case <-keepalive:
				if !clientGone {
					if err := sse.Keepalive(); err != nil {
						clientGone = true
						_ = s.mgr.Cancel(sessionID)
						<-p.Done()
						terminal = true
					}
				}
			case ev, open := <-ch:
				if !open {
					// Either the session closed/shut down or this subscriber
					// lagged behind. Re-subscribe from lastSeq while running.
					if sess.Info().Status == session.StatusClosed {
						<-p.Done()
						terminal = true
					} else if _, err := s.mgr.Get(sessionID); err != nil {
						<-p.Done()
						terminal = true
					}
					goto resubscribe
				}
				lastSeq = ev.Seq
				if ev.Type == session.EventStatus && (ev.Status == string(session.StatusIdle) || ev.Status == string(session.StatusClosed)) {
					terminal = true
					break
				}
				emit(sb.onEvent(ev))
				if clientGone {
					_ = s.mgr.Cancel(sessionID)
					<-p.Done()
					terminal = true
				}
			}
		}
	resubscribe:
		unsub()
	}
	<-p.Done()

	res := p.Result()
	finalStatus, tailEvents := sb.finish(res)
	ix.Status = finalStatus
	ix.Steps = sb.steps
	ix.Errors = sb.errs
	ix.Usage = usageFromHarness(res.Usage)
	ix.Updated = interactions.FormatTime(time.Now())

	s.mu.Lock()
	if shouldStore && rec != nil {
		rec.Interaction = *ix.Clone()
		if s.store != nil {
			if err := s.store.save(rec); err != nil {
				s.log.Error("persisting completed interaction", "interaction", ix.ID, "err", err)
			}
		}
	}
	delete(s.active, ix.ID)
	close(done)
	s.mu.Unlock()

	if !shouldStore {
		_ = s.mgr.Delete(sessionID)
	}
	if clientGone || ctx.Err() != nil {
		return
	}
	if shouldStream {
		emit(tailEvents)
		if !clientGone {
			_ = sse.Event(interactions.SSEEvent{
				EventType:   interactions.EventInteractionCompleted,
				EventID:     sb.nextID(),
				Interaction: ix.ToSSE(),
			})
			_ = sse.Done()
		}
		return
	}
	interactions.WriteJSON(w, http.StatusOK, ix.WithoutInput())
}

func (s *Server) startInteraction(
	w http.ResponseWriter,
	req *interactions.CreateRequest,
	model, prompt string,
	shouldStore bool,
) (*session.Pending, *record, *interactions.Interaction, chan struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		prev      *record
		sessionID string
		agentName string
	)
	if req.PreviousInteractionID == "" {
		agentName = cmp.Or(req.Agent, s.agent.Name())
	} else {
		if !interactions.IsCanonicalUUID(req.PreviousInteractionID) {
			interactions.WriteError(w, http.StatusNotFound, "not_found", "previous interaction not found")
			return nil, nil, nil, nil, false
		}
		prev = s.records[req.PreviousInteractionID]
		if prev == nil {
			interactions.WriteError(w, http.StatusNotFound, "not_found", "previous interaction not found")
			return nil, nil, nil, nil, false
		}
		if prev.Interaction.Status == interactions.StatusInProgress {
			interactions.WriteError(w, http.StatusConflict, "conflict", "previous interaction is still in progress")
			return nil, nil, nil, nil, false
		}
		if !prev.Head {
			interactions.WriteError(w, http.StatusConflict, "conflict", "previous interaction is not the latest in its conversation; branching is not supported")
			return nil, nil, nil, nil, false
		}
		sessionID = prev.SessionID
		agentName = cmp.Or(req.Agent, prev.Interaction.Agent)
	}
	if req.AgentConfig != nil && req.AgentConfig.Type == interactions.AgentConfigAntigravity && agentName != "agy" {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", `agent_config.type "antigravity" requires agent "agy"`)
		return nil, nil, nil, nil, false
	}

	opts := session.CreateOptions{
		Agent:          agentName,
		Model:          model,
		PermissionMode: string(s.permissionMode),
	}
	var (
		p   *session.Pending
		err error
	)
	if prev == nil {
		p, err = s.mgr.Input("", opts, prompt)
	} else {
		p, err = s.mgr.SendWithOptions(sessionID, opts, prompt)
	}
	if err != nil {
		s.writeSessionError(w, err)
		return nil, nil, nil, nil, false
	}

	sessionID = p.Session().ID()
	now := interactions.FormatTime(time.Now())
	ix := &interactions.Interaction{
		ID:                    uuid.NewString(),
		Agent:                 p.Session().Info().Agent,
		AgentConfig:           req.AgentConfig.Clone(),
		PreviousInteractionID: req.PreviousInteractionID,
		Status:                interactions.StatusInProgress,
		Input:                 bytes.Clone(req.Input),
		Created:               now,
		Updated:               now,
	}

	var rec *record
	if shouldStore {
		rec = &record{
			SessionID:   sessionID,
			Head:        true,
			Interaction: *ix.Clone(),
		}
		if prev != nil {
			prev.Head = false
			if s.store != nil {
				if err := s.store.save(prev); err != nil {
					prev.Head = true
					_ = s.mgr.Cancel(sessionID)
					s.log.Error("updating previous interaction", "interaction", prev.Interaction.ID, "err", err)
					interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
					return nil, nil, nil, nil, false
				}
			}
		}
		if s.store != nil {
			if err := s.store.save(rec); err != nil {
				if prev != nil {
					prev.Head = true
					_ = s.store.save(prev)
				}
				_ = s.mgr.Cancel(sessionID)
				if prev == nil {
					_ = s.mgr.Delete(sessionID)
				}
				s.log.Error("persisting interaction", "interaction", ix.ID, "err", err)
				interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
				return nil, nil, nil, nil, false
			}
		}
		s.records[ix.ID] = rec
	}

	done := make(chan struct{})
	s.active[ix.ID] = done
	return p, rec, ix, done, true
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !interactions.IsCanonicalUUID(id) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	includeInput, err := interactions.ParseGetQuery(r)
	if err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	s.mu.Lock()
	rec := s.records[id]
	var ix *interactions.Interaction
	if rec != nil {
		ix = rec.Interaction.Clone()
	}
	s.mu.Unlock()
	if ix == nil {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	if !includeInput {
		ix.Input = nil
	}
	interactions.WriteJSON(w, http.StatusOK, ix)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !interactions.IsCanonicalUUID(id) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	s.mu.Lock()
	rec := s.records[id]
	if rec == nil {
		s.mu.Unlock()
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	if rec.Interaction.Status != interactions.StatusInProgress {
		s.mu.Unlock()
		interactions.WriteError(w, http.StatusConflict, "conflict", "interaction is not in progress")
		return
	}
	sessionID := rec.SessionID
	done := s.active[id]
	s.mu.Unlock()

	if err := s.mgr.Cancel(sessionID); err != nil && !errors.Is(err, session.ErrNotRunning) && !errors.Is(err, session.ErrNotFound) {
		s.writeSessionError(w, err)
		return
	}
	if done != nil {
		select {
		case <-done:
		case <-r.Context().Done():
			return
		}
	}
	s.mu.Lock()
	rec = s.records[id]
	var ix *interactions.Interaction
	if rec != nil {
		ix = rec.Interaction.Clone()
	}
	s.mu.Unlock()
	if ix == nil {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	interactions.WriteJSON(w, http.StatusOK, ix.WithoutInput())
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !interactions.IsCanonicalUUID(id) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	s.mu.Lock()
	rec := s.records[id]
	if rec == nil {
		s.mu.Unlock()
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	if rec.Interaction.Status == interactions.StatusInProgress {
		s.mu.Unlock()
		interactions.WriteError(w, http.StatusConflict, "conflict", "cannot delete an in-progress interaction; cancel it first")
		return
	}
	if s.store != nil {
		if err := s.store.remove(id); err != nil {
			s.mu.Unlock()
			s.log.Error("removing interaction", "interaction", id, "err", err)
			interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
			return
		}
	}
	delete(s.records, id)
	sessionID := rec.SessionID
	hasMore := false
	for _, other := range s.records {
		if other.SessionID == sessionID {
			hasMore = true
			break
		}
	}
	s.mu.Unlock()

	if !hasMore {
		_ = s.mgr.Delete(sessionID)
	}
	interactions.WriteJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) writeSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, session.ErrNotFound):
		interactions.WriteError(w, http.StatusNotFound, "not_found", "session not found")
	case errors.Is(err, session.ErrBusy), errors.Is(err, session.ErrExists), errors.Is(err, session.ErrClosed), errors.Is(err, session.ErrNotRunning):
		interactions.WriteError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, session.ErrConflict):
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", strings.TrimPrefix(err.Error(), "conflict: "))
	case errors.Is(err, session.ErrInvalid):
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
	default:
		s.log.Error("unexpected session error", "err", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
	}
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic in http handler", "method", r.Method, "path", r.URL.Path, "panic", v)
				if !rw.wrote {
					interactions.WriteError(rw, http.StatusInternalServerError, "internal", "internal server error")
				}
			}
			// Never log request payloads: they contain user prompts.
			s.log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rw.status, "dur", time.Since(start).Round(time.Millisecond))
		}()
		next.ServeHTTP(rw, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying Flusher for SSE.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// stepBuilder converts uniharness session events for one turn into
// Interactions API steps and SSE events, coalescing adjacent text and thinking
// chunks into single steps.
type stepBuilder struct {
	steps    []interactions.Step
	errs     []interactions.Error
	openType interactions.StepType
	openIdx  int
	openBuf  strings.Builder
	seq      int
}

func (b *stepBuilder) nextID() string {
	b.seq++
	return strconv.Itoa(b.seq)
}

func (b *stepBuilder) closeOpen() []interactions.SSEEvent {
	if b.openType == "" {
		return nil
	}
	text := b.openBuf.String()
	switch b.openType {
	case interactions.StepModelOutput:
		b.steps[b.openIdx].Content = []interactions.Content{interactions.TextContent(text)}
	case interactions.StepThought:
		b.steps[b.openIdx].Summary = []interactions.Content{interactions.TextContent(text)}
	}
	ev := interactions.SSEEvent{
		EventType: interactions.EventStepStop,
		EventID:   b.nextID(),
		Index:     interactions.IntPtr(b.openIdx),
	}
	b.openType = ""
	b.openBuf.Reset()
	return []interactions.SSEEvent{ev}
}

func (b *stepBuilder) onEvent(ev session.StreamEvent) []interactions.SSEEvent {
	var out []interactions.SSEEvent
	switch ev.Type {
	case harness.EventText:
		if ev.Text == "" {
			return nil
		}
		if b.openType != interactions.StepModelOutput {
			out = append(out, b.closeOpen()...)
			b.openIdx = len(b.steps)
			b.openType = interactions.StepModelOutput
			st := interactions.Step{Type: interactions.StepModelOutput}
			b.steps = append(b.steps, st)
			out = append(out, interactions.SSEEvent{
				EventType: interactions.EventStepStart,
				EventID:   b.nextID(),
				Index:     interactions.IntPtr(b.openIdx),
				Step:      &st,
			})
		}
		b.openBuf.WriteString(ev.Text)
		out = append(out, interactions.SSEEvent{
			EventType: interactions.EventStepDelta,
			EventID:   b.nextID(),
			Index:     interactions.IntPtr(b.openIdx),
			Delta:     &interactions.Delta{Type: interactions.DeltaText, Text: ev.Text},
		})
	case harness.EventThinking:
		if ev.Text == "" {
			return nil
		}
		if b.openType != interactions.StepThought {
			out = append(out, b.closeOpen()...)
			b.openIdx = len(b.steps)
			b.openType = interactions.StepThought
			st := interactions.Step{Type: interactions.StepThought}
			b.steps = append(b.steps, st)
			out = append(out, interactions.SSEEvent{
				EventType: interactions.EventStepStart,
				EventID:   b.nextID(),
				Index:     interactions.IntPtr(b.openIdx),
				Step:      &st,
			})
		}
		b.openBuf.WriteString(ev.Text)
		c := interactions.TextContent(ev.Text)
		out = append(out, interactions.SSEEvent{
			EventType: interactions.EventStepDelta,
			EventID:   b.nextID(),
			Index:     interactions.IntPtr(b.openIdx),
			Delta:     &interactions.Delta{Type: interactions.DeltaThoughtSummary, Content: &c},
		})
	case harness.EventToolUse:
		out = append(out, b.closeOpen()...)
		idx := len(b.steps)
		callID := cmp.Or(ev.CallID, fmt.Sprintf("call-%d", idx))
		args := map[string]any{}
		if ev.Text != "" {
			args["summary"] = ev.Text
		}
		st := interactions.Step{
			Type:      interactions.StepFunctionCall,
			ID:        callID,
			Name:      ev.Tool,
			Arguments: args,
		}
		b.steps = append(b.steps, st)
		cp := st.Clone()
		out = append(out,
			interactions.SSEEvent{EventType: interactions.EventStepStart, EventID: b.nextID(), Index: interactions.IntPtr(idx), Step: &cp},
			interactions.SSEEvent{EventType: interactions.EventStepStop, EventID: b.nextID(), Index: interactions.IntPtr(idx)},
		)
	case harness.EventToolDone:
		out = append(out, b.closeOpen()...)
		idx := len(b.steps)
		callID := cmp.Or(ev.CallID, fmt.Sprintf("call-%d", idx))
		st := interactions.Step{
			Type:    interactions.StepFunctionResult,
			CallID:  callID,
			Name:    ev.Tool,
			IsError: ev.IsError,
			Result:  ev.Text,
		}
		b.steps = append(b.steps, st)
		cp := st.Clone()
		out = append(out,
			interactions.SSEEvent{EventType: interactions.EventStepStart, EventID: b.nextID(), Index: interactions.IntPtr(idx), Step: &cp},
			interactions.SSEEvent{EventType: interactions.EventStepStop, EventID: b.nextID(), Index: interactions.IntPtr(idx)},
		)
	case harness.EventError:
		if ev.Text == "" {
			return nil
		}
		e := interactions.Error{Code: "agent_error", Message: ev.Text}
		b.errs = append(b.errs, e)
		out = append(out, interactions.SSEEvent{
			EventType: interactions.EventError,
			EventID:   b.nextID(),
			Error:     &e,
		})
	}
	return out
}

func (b *stepBuilder) finish(res session.Result) (interactions.Status, []interactions.SSEEvent) {
	out := b.closeOpen()
	switch res.Status {
	case session.ResultCompleted:
		return interactions.StatusCompleted, out
	case session.ResultCanceled:
		return interactions.StatusCancelled, out
	default:
		msg := res.Error
		if msg == "agent reported an error" && res.Output != "" {
			msg = res.Output
		}
		if msg == "" {
			msg = "agent failed"
		}
		if len(b.errs) == 0 || b.errs[len(b.errs)-1].Message != msg {
			e := interactions.Error{Code: "agent_error", Message: msg}
			b.errs = append(b.errs, e)
			out = append(out, interactions.SSEEvent{
				EventType: interactions.EventError,
				EventID:   b.nextID(),
				Error:     &e,
			})
		}
		return interactions.StatusFailed, out
	}
}

func usageFromHarness(u *harness.Usage) *interactions.Usage {
	if u == nil || *u == (harness.Usage{}) {
		return nil
	}
	return &interactions.Usage{
		TotalInputTokens:  u.InputTokens,
		TotalOutputTokens: u.OutputTokens,
		TotalCachedTokens: u.CachedTokens,
		TotalTokens:       u.TotalTokens,
	}
}
