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

// Package session implements uniharness's session model: a long-lived
// conversation with one harness, bound to a working directory. Clients send
// inputs to a session one at a time; the resulting events can be observed by
// any number of subscribers.
//
// WARNING: internal/uniharness is temporary and will be replaced soon.
// Avoid building new dependencies on this package.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
)

// Errors returned by the manager. The HTTP layer maps them onto status codes.
var (
	ErrNotFound     = errors.New("session not found")
	ErrBusy         = errors.New("session is busy with another input")
	ErrClosed       = errors.New("session is closed")
	ErrExists       = errors.New("a session with this id already exists")
	ErrConflict     = errors.New("conflict")
	ErrNotRunning   = errors.New("session is not processing an input")
	ErrInvalid      = errors.New("invalid request")
	ErrNoPermission = errors.New("no such pending permission request")
)

// Status of a session.
type Status string

const (
	StatusIdle    Status = "idle"
	StatusRunning Status = "running"
	StatusClosed  Status = "closed"
)

// ResultStatus describes how far an input has been processed.
type ResultStatus string

const (
	ResultRunning   ResultStatus = "running"
	ResultCompleted ResultStatus = "completed"
	ResultFailed    ResultStatus = "failed"
	ResultCanceled  ResultStatus = "canceled"
)

// Lifecycle event types, in addition to the harness.EventType values.
const (
	// EventStatus reports a session state change; see StreamEvent.Status.
	EventStatus harness.EventType = "status"
	// EventInput records the prompt text accepted for an input.
	EventInput harness.EventType = "input"
	// EventPermissionRequest asks the client to approve a tool use
	// (permission_mode "ask"). Answer it with Manager.Respond.
	EventPermissionRequest harness.EventType = "permission_request"
	// EventPermissionResponse records the decision ("allowed" or "denied").
	EventPermissionResponse harness.EventType = "permission_response"
)

// Config controls manager behaviour.
type Config struct {
	// WorkDir is the directory every session's agent works in. Empty means
	// the current directory.
	WorkDir string
	// AllowBypass permits the "bypass" permission mode.
	AllowBypass bool
	// AllowMCPStdio permits MCP servers that spawn local commands.
	AllowMCPStdio bool
	// RunTimeout bounds how long a harness may spend on one input or compaction (0 = 30m).
	RunTimeout time.Duration
	// AgentIdleTimeout stops a session's agent process after it has been idle
	// this long (0 = 10m). Agents that support it (see harness.Live) keep
	// one process per session between inputs so follow-ups start faster;
	// a stopped process is restarted, resuming the conversation, on the
	// next input.
	AgentIdleTimeout time.Duration
	// EventBuffer is the number of past events retained per session for
	// replay to late subscribers (0 = 10000).
	EventBuffer int
	// SessionsDir, when set, persists sessions there (one directory per
	// session) so they survive restarts. Empty keeps sessions in memory.
	SessionsDir string
	Logger      *slog.Logger
}

// CreateOptions are the user-supplied parameters for a new session.
type CreateOptions struct {
	// ID is the session id chosen by the client. When empty, a random UUID
	// is generated.
	ID             string
	Agent          string
	Model          string
	PermissionMode string
	MCPServers     map[string]harness.MCPServer
	Env            map[string]string
}

// Result is the outcome of one input sent to a session.
type Result struct {
	SessionID  string         `json:"session_id"`
	Status     ResultStatus   `json:"status"`
	Input      string         `json:"input"`
	Output     string         `json:"output,omitempty"`
	Usage      *harness.Usage `json:"usage,omitempty"`
	Error      string         `json:"error,omitempty"`
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
}

// Pending tracks an input while the harness processes it.
type Pending struct {
	compact bool // a compaction, not an input

	s        *Session
	res      *Result // guarded by s.mu
	firstSeq int64
	done     chan struct{}
}

// Session returns the session the input was sent to.
func (p *Pending) Session() *Session { return p.s }

// Done is closed when the harness has finished with the input.
func (p *Pending) Done() <-chan struct{} { return p.done }

// FirstSeq is the sequence number of the first event caused by the input.
func (p *Pending) FirstSeq() int64 { return p.firstSeq }

// Result returns a snapshot of the input's current result.
func (p *Pending) Result() Result {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return *p.res
}

// StreamEvent is an event in a session's event log.
type StreamEvent struct {
	Seq  int64     `json:"seq"`
	Time time.Time `json:"time"`
	// Status is set on "status" events: "running" when the session accepts
	// an input or compaction; "idle" when it finishes (carrying error and
	// usage); and "closed" when the session goes away.
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
	// Agent is set on "running" status events: the agent handling the input.
	Agent string `json:"agent,omitempty"`
	// Compaction marks the status events of a compaction: the running
	// event that starts it and the event that ends it.
	Compaction bool `json:"compaction,omitempty"`
	// ID (the permission request id) and Input are set on
	// permission_request and permission_response events.
	RequestID string          `json:"id,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	harness.Event
}

// Session is a conversation with a harness. An input may move it to another
// harness (see Manager.Input); the new one is given the conversation so far.
type Session struct {
	mu sync.Mutex

	id             string
	h              harness.Harness
	workDir        string
	model          string
	permissionMode harness.PermissionMode
	mcpServers     map[string]harness.MCPServer
	env            map[string]string
	nativeID       string
	handoff        bool // the agent changed and has not been given the conversation yet
	status         Status
	createdAt      time.Time
	updatedAt      time.Time
	last           *Result
	cancel         context.CancelFunc
	proc           harness.Process // running agent process kept between inputs, if any
	procUsed       time.Time       // when proc last finished an input
	permissions    map[string]*pendingPermission
	closedSeq      int64 // seq of the closed event, once published

	store  *store   // nil when sessions are not persisted
	evFile *os.File // events.jsonl, open for appending
	log    *slog.Logger

	events  []StreamEvent
	maxEv   int
	nextSeq int64
	subs    map[chan StreamEvent]struct{}
}

// Info is a JSON-friendly snapshot of a session.
type Info struct {
	ID             string                 `json:"id"`
	Agent          string                 `json:"agent"`
	WorkDir        string                 `json:"workdir"`
	Model          string                 `json:"model,omitempty"`
	PermissionMode harness.PermissionMode `json:"permission_mode"`
	MCPServers     []string               `json:"mcp_servers,omitempty"`
	// Env lists the names of the session's env variables; values may be
	// secrets and are never returned.
	Env        []string `json:"env,omitempty"`
	Status     Status   `json:"status"`
	LastSeq    int64    `json:"last_seq"`
	LastResult *Result  `json:"last_result,omitempty"`
	// PendingPermissions lists permission requests waiting for an answer.
	PendingPermissions []PermissionInfo `json:"pending_permissions,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// ID returns the session id.
func (s *Session) ID() string { return s.id }

// Info returns a snapshot of the session.
func (s *Session) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := Info{
		ID: s.id, Agent: s.h.Name(), WorkDir: s.workDir, Model: s.model,
		PermissionMode: s.permissionMode, Status: s.status,
		CreatedAt: s.createdAt, UpdatedAt: s.updatedAt, LastSeq: s.nextSeq,
	}
	if s.last != nil {
		r := *s.last
		in.LastResult = &r
	}
	for _, pp := range s.permissions {
		in.PendingPermissions = append(in.PendingPermissions, pp.info)
	}
	sort.Slice(in.PendingPermissions, func(i, j int) bool {
		return in.PendingPermissions[i].CreatedAt.Before(in.PendingPermissions[j].CreatedAt)
	})
	// Only names are exposed: server configs may contain secrets.
	for name := range s.mcpServers {
		in.MCPServers = append(in.MCPServers, name)
	}
	sort.Strings(in.MCPServers)
	for name := range s.env {
		in.Env = append(in.Env, name)
	}
	sort.Strings(in.Env)
	return in
}

// Subscribe returns past events with Seq > after plus a channel receiving
// future events. The channel is closed when the session closes or when the
// subscriber falls too far behind; call cancel to unsubscribe.
func (s *Session) Subscribe(after int64) (replay []StreamEvent, ch <-chan StreamEvent, cancel func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if ev.Seq > after {
			replay = append(replay, ev)
		}
	}
	c := make(chan StreamEvent, 512)
	if s.status == StatusClosed {
		close(c)
		return replay, c, func() {}
	}
	s.subs[c] = struct{}{}
	var once sync.Once
	return replay, c, func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if _, ok := s.subs[c]; ok {
				delete(s.subs, c)
				close(c)
			}
		})
	}
}

// publishLocked appends an event to the log and fans it out. s.mu must be held.
func (s *Session) publishLocked(ev harness.Event) int64 {
	return s.publishStatusLocked("", "", false, ev)
}

// setStatusLocked changes the session status and publishes a status event
// when it actually changes. s.mu must be held.
func (s *Session) setStatusLocked(st Status) int64 {
	if s.status == st {
		return 0
	}
	s.status = st
	return s.publishStatusLocked(string(st), "", false, harness.Event{Type: EventStatus})
}

// publishPermissionLocked publishes a permission_request/response event.
func (s *Session) publishPermissionLocked(typ harness.EventType, id, status, text string, tool string, input json.RawMessage) {
	s.nextSeq++
	se := StreamEvent{Seq: s.nextSeq, Time: time.Now().UTC(), Status: status, RequestID: id, Input: input,
		Event: harness.Event{Type: typ, Tool: tool, Text: text}}
	s.appendLocked(se)
}

// publishStatusLocked is publishLocked with a status attached. It returns
// the event's sequence number.
func (s *Session) publishStatusLocked(status, errMsg string, compaction bool, ev harness.Event) int64 {
	s.nextSeq++
	se := StreamEvent{Seq: s.nextSeq, Time: time.Now().UTC(), Status: status, Error: errMsg, Compaction: compaction, Event: ev}
	s.appendLocked(se)
	return se.Seq
}

// publishRunningLocked publishes the status event that starts an input or
// a compaction, followed by an EventInput for non-compaction inputs. It
// returns the running status event's sequence number. s.mu must be held.
func (s *Session) publishRunningLocked(input string, compaction bool) int64 {
	now := time.Now().UTC()
	s.nextSeq++
	se := StreamEvent{Seq: s.nextSeq, Time: now, Status: string(StatusRunning), Agent: s.h.Name(), Compaction: compaction,
		Event: harness.Event{Type: EventStatus}}
	s.appendLocked(se)
	if !compaction {
		s.nextSeq++
		s.appendLocked(StreamEvent{Seq: s.nextSeq, Time: now, Event: harness.Event{Type: EventInput, Text: input}})
	}
	return se.Seq
}

// appendLocked adds an event to the log and fans it out. s.mu must be held.
// Nothing is published after the session's closed event, so it is always
// the last event.
func (s *Session) appendLocked(se StreamEvent) {
	if s.closedSeq != 0 {
		return
	}
	if se.Type == EventStatus && se.Status == string(StatusClosed) {
		s.closedSeq = se.Seq
	}
	s.events = append(s.events, se)
	if s.evFile != nil {
		if b, err := json.Marshal(se); err == nil {
			if _, err := s.evFile.Write(append(b, '\n')); err != nil {
				s.log.Warn("could not persist event", "session", s.id, "err", err)
			}
		}
	}
	if over := len(s.events) - s.maxEv; over > 0 {
		s.events = append(s.events[:0:0], s.events[over:]...)
	}
	for c := range s.subs {
		select {
		case c <- se:
		default:
			// Slow consumer: disconnect it rather than block the harness.
			// It can reconnect and resume from its last seq.
			delete(s.subs, c)
			close(c)
		}
	}
	s.updatedAt = se.Time
}

// Manager owns all sessions.
type Manager struct {
	cfg      Config
	registry *harness.Registry
	log      *slog.Logger

	mu       sync.RWMutex
	sessions map[string]*Session
	store    *store

	baseCtx context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
}

// NewManager validates cfg and starts the janitor that stops idle agent
// processes.
func NewManager(cfg Config, reg *harness.Registry) (*Manager, error) {
	abs, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, err
	}
	wd, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("workdir %q: %w", cfg.WorkDir, err)
	}
	if fi, err := os.Stat(wd); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("workdir %q is not a directory", cfg.WorkDir)
	}
	cfg.WorkDir = wd
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = 30 * time.Minute
	}
	if cfg.AgentIdleTimeout <= 0 {
		cfg.AgentIdleTimeout = 10 * time.Minute
	}
	if cfg.EventBuffer <= 0 {
		cfg.EventBuffer = 10000
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ctx, stop := context.WithCancel(context.Background())
	m := &Manager{cfg: cfg, registry: reg, log: cfg.Logger, sessions: make(map[string]*Session), baseCtx: ctx, stop: stop}
	if cfg.SessionsDir != "" {
		st, err := newStore(cfg.SessionsDir)
		if err != nil {
			stop()
			return nil, fmt.Errorf("sessions dir: %w", err)
		}
		m.store = st
		m.restore()
	}
	m.wg.Add(1)
	go m.janitor()
	return m, nil
}

// Registry exposes the harness registry.
func (m *Manager) Registry() *harness.Registry { return m.registry }

// WorkDir returns the directory agents work in, with symlinks resolved.
func (m *Manager) WorkDir() string { return m.cfg.WorkDir }

// Shutdown cancels all in-flight inputs and stops the manager. Persisted
// sessions are kept on disk and restored by the next manager; in-memory
// sessions are closed.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	ss := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		ss = append(ss, s)
	}
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
	for _, s := range ss {
		if s.store == nil {
			m.closeSession(s)
			continue
		}
		s.mu.Lock()
		if s.cancel != nil {
			s.cancel() // the input ends as canceled and is persisted as such
		}
		m.stopProc(s.takeProcLocked())
		s.mu.Unlock()
	}
	m.stop()
	m.wg.Wait()
	for _, s := range ss {
		s.mu.Lock()
		for c := range s.subs {
			close(c)
		}
		s.subs = map[chan StreamEvent]struct{}{}
		if s.evFile != nil {
			s.evFile.Close()
			s.evFile = nil
		}
		s.mu.Unlock()
	}
}

// Create starts a new idle session.
func (m *Manager) Create(opts CreateOptions) (*Session, error) {
	h, err := m.registry.Get(opts.Agent)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown agent %q", ErrInvalid, opts.Agent)
	}
	if _, err := h.Binary(); err != nil {
		return nil, fmt.Errorf("%w: agent %q is not installed on this server", ErrInvalid, opts.Agent)
	}
	pm, err := harness.ParsePermissionMode(opts.PermissionMode)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if pm == harness.PermissionBypass && !m.cfg.AllowBypass {
		return nil, fmt.Errorf("%w: permission_mode \"bypass\" is disabled on this server", ErrInvalid)
	}
	if err := ValidateModel(opts.Model); err != nil {
		return nil, err
	}
	mcp, err := harness.ValidateMCPServers(opts.MCPServers, m.cfg.AllowMCPStdio)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	env, err := harness.ValidateEnv(opts.Env)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	wd := m.cfg.WorkDir
	id := opts.ID
	if id == "" {
		id = newUUID()
	} else if !validID(id) {
		return nil, fmt.Errorf("%w: id must be 1-128 characters of letters, digits, '.', '_' or '-' and start with a letter or digit", ErrInvalid)
	}

	now := time.Now().UTC()
	s := &Session{
		id: id, h: h, workDir: wd, model: opts.Model,
		permissionMode: pm, mcpServers: mcp, env: env, status: StatusIdle,
		createdAt: now, updatedAt: now, maxEv: m.cfg.EventBuffer, subs: map[chan StreamEvent]struct{}{},
		log: m.log,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[s.id]; ok {
		return nil, ErrExists
	}
	if m.store != nil {
		if err := m.persistNew(s); err != nil {
			return nil, err
		}
	}
	m.sessions[s.id] = s
	m.log.Info("session created", "session", s.id, "agent", h.Name(), "workdir", wd)
	return s, nil
}

// ValidateModel checks the optional model ID passed as a CLI argument.
// Reject values that could be confused with flags or contain control characters.
func ValidateModel(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > 128 {
		return fmt.Errorf("%w: model too long", ErrInvalid)
	}
	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("%w: model must not start with '-'", ErrInvalid)
	}
	for _, r := range v {
		ok := r == '-' || r == '_' || r == '.' || r == ':' || r == '/' || r == '@' || r == '[' || r == ']' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return fmt.Errorf("%w: model contains invalid characters", ErrInvalid)
		}
	}
	return nil
}

// Get returns a session by id.
func (m *Manager) Get(id string) (*Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	return s, nil
}

// List returns snapshots of all sessions, newest first.
func (m *Manager) List() []Info {
	m.mu.RLock()
	out := make([]Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s.Info())
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Delete cancels any in-flight input and removes the session.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	m.closeSession(s)
	if s.store != nil {
		s.mu.Lock()
		if s.evFile != nil {
			s.evFile.Close()
			s.evFile = nil
		}
		s.mu.Unlock()
		if err := s.store.remove(id); err != nil {
			m.log.Warn("could not remove session files", "session", id, "err", err)
		}
	}
	m.log.Info("session deleted", "session", id)
	return nil
}

func (m *Manager) closeSession(s *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == StatusClosed {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	m.stopProc(s.takeProcLocked())
	s.setStatusLocked(StatusClosed)
	for c := range s.subs {
		close(c)
	}
	s.subs = map[chan StreamEvent]struct{}{}
}

// MaxInputBytes bounds input size.
const MaxInputBytes = 1 << 20

// ValidateInput checks an input before it is sent to a harness.
func ValidateInput(input string) error {
	if strings.TrimSpace(input) == "" {
		return fmt.Errorf("%w: input is required", ErrInvalid)
	}
	if len(input) > MaxInputBytes {
		return fmt.Errorf("%w: input too large", ErrInvalid)
	}
	if strings.ContainsRune(input, 0) {
		return fmt.Errorf("%w: input contains NUL byte", ErrInvalid)
	}
	return nil
}

// Input sends an input to session id, creating the session from cfg first
// if it does not exist yet. An empty id always creates a new session with a
// generated UUID. For an existing session, any cfg fields that are set must
// match the session's configuration, except Agent (a different agent takes
// over the session with this input, with cfg.Model or its default model, and
// receives the conversation so far from the session's events) and
// PermissionMode (a different allowed mode restarts the idle agent process so
// the next turn resumes the native conversation with the new mode).
func (m *Manager) Input(id string, cfg CreateOptions, input string) (*Pending, error) {
	if err := ValidateInput(input); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		if id != "" {
			if s, err := m.Get(id); err == nil {
				sw, pm, err := m.checkConfig(s, cfg)
				if err != nil {
					return nil, err
				}
				return m.send(id, input, sw, pm)
			}
		}
		if cfg.Agent == "" {
			return nil, fmt.Errorf("%w: agent is required for the first input of a session", ErrInvalid)
		}
		cfg.ID = id
		s, err := m.Create(cfg)
		if errors.Is(err, ErrExists) {
			continue // created concurrently by another request; send to it instead
		}
		if err != nil {
			return nil, err
		}
		return m.Send(s.ID(), input)
	}
	return nil, ErrBusy
}

// checkConfig verifies that the configuration fields set in cfg agree with
// an existing session, so clients may repeat them on every input. When cfg
// names another agent or permission mode, it returns the change to apply once
// the session is verified idle.
func (m *Manager) checkConfig(s *Session, cfg CreateOptions) (*agentSwitch, harness.PermissionMode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mismatch := func(field string) error {
		return fmt.Errorf("%w: session %q already exists with a different %s", ErrConflict, s.id, field)
	}
	var sw *agentSwitch
	if cfg.Agent != "" && cfg.Agent != s.h.Name() {
		h, err := m.registry.Get(cfg.Agent)
		if err != nil {
			return nil, "", fmt.Errorf("%w: unknown agent %q", ErrInvalid, cfg.Agent)
		}
		if _, err := h.Binary(); err != nil {
			return nil, "", fmt.Errorf("%w: agent %q is not installed on this server", ErrInvalid, cfg.Agent)
		}
		if err := ValidateModel(cfg.Model); err != nil {
			return nil, "", err
		}
		// Model names belong to an agent, so the new agent uses the model
		// sent with the switch, or its default.
		sw = &agentSwitch{h: h, model: cfg.Model}
	} else if cfg.Model != "" && cfg.Model != s.model {
		return nil, "", mismatch("model")
	}
	var nextPM harness.PermissionMode
	if cfg.PermissionMode != "" {
		pm, err := harness.ParsePermissionMode(cfg.PermissionMode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if pm == harness.PermissionBypass && !m.cfg.AllowBypass {
			return nil, "", fmt.Errorf("%w: permission_mode %q is disabled on this server", ErrInvalid, harness.PermissionBypass)
		}
		if pm != s.permissionMode {
			nextPM = pm
		}
	}
	if cfg.MCPServers != nil {
		mcp, err := harness.ValidateMCPServers(cfg.MCPServers, m.cfg.AllowMCPStdio)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if !reflect.DeepEqual(mcp, s.mcpServers) {
			return nil, "", mismatch("mcp_servers")
		}
	}
	if cfg.Env != nil {
		env, err := harness.ValidateEnv(cfg.Env)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if !reflect.DeepEqual(env, s.env) {
			return nil, "", mismatch("env")
		}
	}
	return sw, nextPM, nil
}

// Send hands an input to the session's harness and returns immediately. Use
// Pending.Done to wait for the harness to finish.
func (m *Manager) Send(id, input string) (*Pending, error) {
	return m.send(id, input, nil, "")
}

// SendWithOptions validates cfg against an existing session (applying any
// agent or permission mode change once idle) and hands input to its harness.
// Unlike Input, it returns ErrNotFound if session id does not exist.
func (m *Manager) SendWithOptions(id string, cfg CreateOptions, input string) (*Pending, error) {
	if err := ValidateInput(input); err != nil {
		return nil, err
	}
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	sw, pm, err := m.checkConfig(s, cfg)
	if err != nil {
		return nil, err
	}
	return m.send(id, input, sw, pm)
}

// Compact asks the session's agent to compact its conversation and returns
// immediately. The session is running until the agent is done, as it is for
// an input. Use Pending.Done to wait for it.
func (m *Manager) Compact(id string) (*Pending, error) {
	return m.start(id, "", nil, "", true)
}

// send is Send that first applies any agent or permission mode change.
func (m *Manager) send(id, input string, sw *agentSwitch, nextPM harness.PermissionMode) (*Pending, error) {
	if err := ValidateInput(input); err != nil {
		return nil, err
	}
	return m.start(id, input, sw, nextPM, false)
}

// start runs an input, or a compaction of the agent's conversation, in the
// background.
func (m *Manager) start(id, input string, sw *agentSwitch, nextPM harness.PermissionMode, compact bool) (*Pending, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	switch s.status {
	case StatusClosed:
		s.mu.Unlock()
		return nil, ErrClosed
	case StatusRunning:
		waiting := len(s.permissions) > 0
		s.mu.Unlock()
		if sw != nil && waiting {
			return nil, fmt.Errorf("%w: cannot switch agents while a permission request is waiting", ErrBusy)
		}
		return nil, ErrBusy
	}
	if sw != nil && sw.h.Name() != s.h.Name() {
		// The old agent's conversation cannot move: stop its process, forget
		// its conversation and hand the new agent uniharness's record of it.
		m.log.Info("session switched agent", "session", s.id, "from", s.h.Name(), "to", sw.h.Name())
		m.stopProc(s.takeProcLocked())
		s.h, s.model, s.nativeID, s.handoff = sw.h, sw.model, "", true
	}
	if nextPM != "" && nextPM != s.permissionMode {
		// Permission flags are fixed at CLI launch: stop the live process so
		// the next turn restarts it with the updated mode and resumes nativeID.
		m.log.Info("session changed permission mode", "session", s.id, "from", s.permissionMode, "to", nextPM)
		m.stopProc(s.takeProcLocked())
		s.permissionMode = nextPM
	}
	if compact && (s.nativeID == "" || s.handoff) {
		// The agent has no conversation yet: no input has reached it.
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: the session's agent has no conversation to compact", ErrInvalid)
	}
	prompt := input
	if s.handoff {
		prompt = handoffPrompt(s.events, input)
	}
	ctx, cancel := context.WithTimeout(m.baseCtx, m.cfg.RunTimeout)
	res := &Result{SessionID: s.id, Status: ResultRunning, Input: input, StartedAt: time.Now().UTC()}
	p := &Pending{s: s, res: res, done: make(chan struct{}), compact: compact}
	req := harness.Request{
		Prompt: prompt, WorkDir: s.workDir, Model: s.model, PermissionMode: s.permissionMode,
		NativeSessionID: s.nativeID, MCPServers: s.mcpServers, Env: s.env,
	}
	if s.permissionMode == harness.PermissionAsk {
		req.Approve = s.approve
	}
	if !compact {
		s.last = res
	}
	s.cancel = cancel
	s.status = StatusRunning
	s.saveLocked()
	p.firstSeq = s.publishRunningLocked(input, compact)
	s.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		m.run(ctx, p, req)
	}()
	return p, nil
}

func (m *Manager) run(ctx context.Context, p *Pending, req harness.Request) {
	s := p.s
	sawText := false
	emit := func(ev harness.Event) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch ev.Type {
		case harness.EventSession:
			// Native session ids are an internal detail used for resuming.
			if ev.NativeID != "" && ev.NativeID != s.nativeID {
				// The agent has a conversation of its own now, which
				// includes the hand-off transcript if there was one.
				s.nativeID, s.handoff = ev.NativeID, false
				s.saveLocked()
			}
			return
		case harness.EventResult, harness.EventUsage:
			// Final answer and token usage are reported on the terminal result
			// instead of separate log events so sequence numbers match AgentService.
			return
		case harness.EventToolUse, harness.EventToolDone:
			if ev.CallID != "" {
				// Scope by the run's first seq (monotonically restored from
				// events.jsonl) so call_id stays unique within the session even
				// when a restarted harness reuses counter-based IDs.
				ev.CallID = fmt.Sprintf("%d:%s", p.firstSeq, ev.CallID)
			}
		case harness.EventText:
			if ev.Text != "" {
				sawText = true
			}
		}
		s.publishLocked(ev)
	}
	var out harness.Result
	var err error
	if live, ok := s.h.(harness.Live); ok {
		out, err = m.runLive(ctx, s, live, req, emit, p.compact)
	} else if p.compact {
		out, err = s.h.Compact(ctx, req, emit)
	} else {
		out, err = s.h.Run(ctx, req, emit)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(p.done)
	if out.NativeSessionID != "" {
		s.nativeID, s.handoff = out.NativeSessionID, false
	}
	res := p.res
	now := time.Now().UTC()
	res.FinishedAt = &now
	res.Usage = out.Usage
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		res.Status, res.Error = ResultCanceled, "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.Status, res.Error = ResultFailed, "timed out"
	case err != nil:
		res.Status, res.Error = ResultFailed, err.Error()
		m.log.Warn("agent failed", "session", s.id, "err", err)
	case out.IsError:
		res.Status, res.Error, res.Output = ResultFailed, "agent reported an error", out.Text
	default:
		res.Status, res.Output = ResultCompleted, out.Text
		s.handoff = false
		if !p.compact && !sawText && res.Output != "" {
			s.publishLocked(harness.Event{Type: harness.EventText, Text: res.Output})
		}
	}
	if s.status != StatusClosed {
		s.status = StatusIdle
		s.publishStatusLocked(string(StatusIdle), res.Error, p.compact, harness.Event{Type: EventStatus, Usage: res.Usage})
	}
	s.cancel = nil
	s.saveLocked()
}

// runLive sends an input (or a compaction) to the session's agent process, starting one
// (which resumes the conversation) if the session has none or it exited.
func (m *Manager) runLive(ctx context.Context, s *Session, live harness.Live, req harness.Request, emit func(harness.Event), compact bool) (harness.Result, error) {
	if err := ctx.Err(); err != nil {
		return harness.Result{}, err
	}
	s.mu.Lock()
	proc := s.proc
	if proc != nil && exited(proc) {
		proc, s.proc = nil, nil
	}
	s.mu.Unlock()
	if proc == nil {
		var err error
		if proc, err = live.Start(req); err != nil {
			return harness.Result{}, err
		}
		s.mu.Lock()
		if s.status == StatusClosed { // closed while starting
			s.mu.Unlock()
			m.stopProc(proc)
			return harness.Result{}, context.Canceled
		}
		s.proc = proc
		s.mu.Unlock()
	}
	send := proc.Send
	if compact {
		send = proc.Compact
	}
	out, err := send(ctx, req, emit)
	s.mu.Lock()
	if s.proc == proc {
		if exited(proc) {
			s.proc = nil // canceled, crashed or unusable: the next input starts a new one
		} else {
			s.procUsed = time.Now()
		}
	}
	s.mu.Unlock()
	return out, err
}

func exited(p harness.Process) bool {
	select {
	case <-p.Exited():
		return true
	default:
		return false
	}
}

// takeProcLocked detaches the session's agent process. s.mu must be held.
func (s *Session) takeProcLocked() harness.Process {
	p := s.proc
	s.proc = nil
	return p
}

// stopProc stops an agent process in the background. Shutdown waits for it.
func (m *Manager) stopProc(p harness.Process) {
	if p == nil {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		p.Close()
	}()
}

// Cancel interrupts the input the session is currently processing.
func (m *Manager) Cancel(id string) error {
	s, err := m.Get(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status != StatusRunning || s.cancel == nil {
		return ErrNotRunning
	}
	s.cancel()
	return nil
}

func (m *Manager) janitor() {
	defer m.wg.Done()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-m.baseCtx.Done():
			return
		case <-tick.C:
			m.reapIdle(time.Now())
		}
	}
}

// reapIdle stops the agent processes of sessions that have been idle for
// longer than AgentIdleTimeout. The sessions themselves stay.
func (m *Manager) reapIdle(now time.Time) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.sessions {
		s.mu.Lock()
		if s.status == StatusIdle && s.proc != nil && now.Sub(s.procUsed) > m.cfg.AgentIdleTimeout {
			m.stopProc(s.takeProcLocked())
		}
		s.mu.Unlock()
	}
}

// validID reports whether a client-chosen session id is acceptable. Ids
// appear in URL paths and logs, so only a conservative character set is
// allowed.
func validID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i, r := range id {
		alnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !alnum {
			return false
		}
		if !alnum && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// PermissionInfo describes a permission request waiting for an answer.
type PermissionInfo struct {
	RequestID string          `json:"id"`
	Tool      string          `json:"tool"`
	Title     string          `json:"title,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

type pendingPermission struct {
	info     PermissionInfo
	decision chan harness.PermissionDecision // buffered, size 1
}

// approve is the harness.Request.Approve callback for permission_mode "ask".
// It publishes a permission_request event and waits for Manager.Respond, or
// denies when the input ends (cancel, timeout, session closed).
func (s *Session) approve(ctx context.Context, req harness.PermissionRequest) harness.PermissionDecision {
	pp := &pendingPermission{
		info: PermissionInfo{RequestID: newUUID(), Tool: req.Tool, Title: req.Title, Input: req.Input,
			CreatedAt: time.Now().UTC()},
		decision: make(chan harness.PermissionDecision, 1),
	}
	id := pp.info.RequestID
	s.mu.Lock()
	if s.permissions == nil {
		s.permissions = map[string]*pendingPermission{}
	}
	s.permissions[id] = pp
	s.publishPermissionLocked(EventPermissionRequest, id, "pending", req.Title, req.Tool, req.Input)
	s.mu.Unlock()

	select {
	case d := <-pp.decision:
		return d
	case <-ctx.Done():
		s.mu.Lock()
		if _, ok := s.permissions[id]; ok {
			delete(s.permissions, id)
			s.publishPermissionLocked(EventPermissionResponse, id, "denied", "no answer before the input ended", req.Tool, nil)
		}
		s.mu.Unlock()
		return harness.PermissionDecision{Message: "No answer from the uniharness client."}
	}
}

// Respond answers a pending permission request of session id.
func (m *Manager) Respond(id, requestID string, allow bool, message string) error {
	s, err := m.Get(id)
	if err != nil {
		return err
	}
	if len(message) > 4096 {
		return fmt.Errorf("%w: message too long", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pp, ok := s.permissions[requestID]
	if !ok {
		return ErrNoPermission
	}
	delete(s.permissions, requestID)
	status := "denied"
	if allow {
		status = "allowed"
	}
	s.publishPermissionLocked(EventPermissionResponse, requestID, status, message, pp.info.Tool, nil)
	pp.decision <- harness.PermissionDecision{Allow: allow, Message: message}
	return nil
}

// ---- persistence ------------------------------------------------------------

// snapshotLocked returns the on-disk form of the session. s.mu must be held.
func (s *Session) snapshotLocked() persisted {
	return persisted{
		ID: s.id, Agent: s.h.Name(), WorkDir: s.workDir, Model: s.model, PermissionMode: s.permissionMode,
		MCPServers: s.mcpServers, Env: s.env, NativeID: s.nativeID, Handoff: s.handoff,
		Running: s.status == StatusRunning, CreatedAt: s.createdAt, UpdatedAt: s.updatedAt,
	}
}

// saveLocked writes session.json. s.mu must be held. Closed sessions are
// not written: their files are being removed.
func (s *Session) saveLocked() {
	if s.store == nil || s.status == StatusClosed {
		return
	}
	if err := s.store.save(s.snapshotLocked()); err != nil {
		s.log.Warn("could not persist session", "session", s.id, "err", err)
	}
}

// persistNew writes a new session to the store and opens its event log.
func (m *Manager) persistNew(s *Session) error {
	if err := m.store.save(s.snapshotLocked()); err != nil {
		return fmt.Errorf("persisting session: %w", err)
	}
	f, err := m.store.openEvents(s.id)
	if err != nil {
		_ = m.store.remove(s.id)
		return fmt.Errorf("persisting session: %w", err)
	}
	s.store, s.evFile = m.store, f
	return nil
}

// restore loads persisted sessions. Sessions that no longer validate (agent
// missing, created with another workdir, settings now disallowed) are skipped
// and left on disk.
func (m *Manager) restore() {
	skip := func(id string, err error) {
		m.log.Warn("skipping persisted session", "session", id, "err", err)
	}
	for _, l := range m.store.loadAll(m.cfg.EventBuffer, skip) {
		if l.Agent == "antigravity" {
			// The agent id was renamed; sessions saved with the old id keep working.
			l.Agent = "agy"
		}
		h, err := m.registry.Get(l.Agent)
		if err != nil {
			skip(l.ID, fmt.Errorf("unknown agent %q", l.Agent))
			continue
		}
		wd := m.cfg.WorkDir
		if real, err := filepath.EvalSymlinks(l.WorkDir); err != nil || real != wd {
			skip(l.ID, fmt.Errorf("created with workdir %q, not the server's %q", l.WorkDir, wd))
			continue
		}
		if l.PermissionMode == "plan" {
			// "plan" was removed; sessions saved with it now ask.
			l.PermissionMode = harness.PermissionAsk
		}
		pm, err := harness.ParsePermissionMode(string(l.PermissionMode))
		if err != nil || (pm == harness.PermissionBypass && !m.cfg.AllowBypass) {
			skip(l.ID, fmt.Errorf("permission_mode %q is not allowed", l.PermissionMode))
			continue
		}
		mcp, err := harness.ValidateMCPServers(l.MCPServers, m.cfg.AllowMCPStdio)
		if err != nil {
			skip(l.ID, err)
			continue
		}
		env, err := harness.ValidateEnv(l.Env)
		if err != nil {
			skip(l.ID, err)
			continue
		}
		s := &Session{
			id: l.ID, h: h, workDir: wd, model: l.Model, permissionMode: pm, mcpServers: mcp, env: env,
			nativeID: l.NativeID, handoff: l.Handoff, status: StatusIdle, createdAt: l.CreatedAt, updatedAt: l.UpdatedAt,
			events: l.events, nextSeq: l.seq, maxEv: m.cfg.EventBuffer,
			subs: map[chan StreamEvent]struct{}{}, log: m.log, store: m.store,
		}
		f, err := m.store.openEvents(l.ID)
		if err != nil {
			skip(l.ID, err)
			continue
		}
		s.evFile = f
		s.mu.Lock()
		// A run that was active when uniharness stopped cannot be resumed.
		if l.Running {
			s.publishStatusLocked(string(StatusIdle), "uniharness restarted", false, harness.Event{Type: EventStatus})
			s.saveLocked()
		}
		s.mu.Unlock()
		m.sessions[s.id] = s
	}
	if n := len(m.sessions); n > 0 {
		m.log.Info("restored sessions", "count", n, "dir", m.store.dir)
	}
}
