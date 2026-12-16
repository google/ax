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

// Package defaultagent serves the HTTP/REST + SSE Interactions API
// (/v1beta/interactions) by running uniharness in a per-conversation AX Task
// (session-<uuid>). Only foreground interactions (background=false) are
// supported; each turn runs within the caller's request and suspends the Task
// before returning.
package defaultagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/interactions"
	"github.com/google/ax/internal/lock"
	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/uniharness/session"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

const (
	// uniharnessBinary is the ax-server binary path inside Dockerfile.uniharness.
	uniharnessBinary = "/usr/local/bin/ax-server"
	// sessionTaskPrefix prefixes every per-conversation Task name.
	sessionTaskPrefix = "session-"
	// defaultAgentName is the harness used when CreateRequest.Agent is empty.
	defaultAgentName = "agy"
	// defaultStartupTimeout bounds how long Create waits for uniharness inside
	// a newly resumed Task to begin accepting HTTP requests.
	defaultStartupTimeout = 15 * time.Second
	// defaultLockTimeout bounds how long Create/Delete wait for a busy
	// conversation's lock before returning 409 Conflict.
	defaultLockTimeout = 2 * time.Second
	// recoverLockTimeout bounds how long Recover waits on a conversation lock
	// before assuming another replica is actively running a turn on it.
	recoverLockTimeout = 200 * time.Millisecond
	// cleanupTimeout bounds best-effort Task suspend/delete and store writes
	// after a turn completes or the client disconnects.
	cleanupTimeout = 30 * time.Second
	// lockKind namespaces distributed locks for interaction conversations.
	lockKind = "InteractionSession"
	// probeUUID is a canonical UUID used for idempotent readiness probes on a
	// fresh sandbox (uniharness replies 404 application/json once listening).
	probeUUID = "00000000-0000-0000-0000-000000000000"
	// maxErrorBodyBytes caps error responses read from the sandbox.
	maxErrorBodyBytes = 64 << 10
)

type agentProfile struct {
	name        string
	envVar      string
	gatewayName string
	hostname    string
	header      string
	prefix      string
	secretName  string
	secretKey   string
}

var supportedAgents = map[string]agentProfile{
	"agy": {
		name:        "agy",
		envVar:      "GEMINI_API_KEY",
		gatewayName: "uniharness-gemini",
		hostname:    "generativelanguage.googleapis.com",
		header:      "x-goog-api-key",
		secretName:  model.DefaultSecretName,
		secretKey:   model.DefaultSecretKey,
	},
	"claude": {
		name:        "claude",
		envVar:      "ANTHROPIC_API_KEY",
		gatewayName: "uniharness-anthropic",
		hostname:    "api.anthropic.com",
		header:      "x-api-key",
		secretName:  "anthropic-api-secret",
		secretKey:   "ANTHROPIC_API_KEY",
	},
	"codex": {
		name:        "codex",
		envVar:      "OPENAI_API_KEY",
		gatewayName: "uniharness-openai",
		hostname:    "api.openai.com",
		header:      "Authorization",
		prefix:      "Bearer ",
		secretName:  "openai-api-secret",
		secretKey:   "OPENAI_API_KEY",
	},
}

// TaskLifecycle is the subset of ax-server's Task and Gateway RPCs that
// UniharnessServer uses to manage per-conversation Tasks.
type TaskLifecycle interface {
	GetTask(ctx context.Context, req *v1alpha1.GetTaskRequest) (*v1alpha1.Task, error)
	CreateTask(ctx context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error)
	ResumeTask(ctx context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error)
	SuspendTask(ctx context.Context, req *v1alpha1.SuspendTaskRequest) (*v1alpha1.Task, error)
	DeleteTask(ctx context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error)
	GetGateway(ctx context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error)
	CreateGateway(ctx context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error)
}

// UniharnessOptions configures a UniharnessServer.
type UniharnessOptions struct {
	// Locker serializes turns and deletions for a conversation across
	// ax-server replicas.
	Locker lock.Locker
	// Image is the digest-pinned container image containing uniharness
	// (Dockerfile.uniharness).
	Image string
	// RouterURL is the atenet-router base URL (for example
	// https://atenet-router.ate-system.svc.cluster.local:443).
	RouterURL string
	// RouterTLS is the TLS configuration used when RouterURL is https://.
	RouterTLS *tls.Config
	// HTTPClient overrides the client used to reach Task actors through
	// RouterURL (used in unit tests).
	HTTPClient *http.Client
	// StartupTimeout bounds how long Create waits for uniharness inside a
	// resumed Task to begin serving HTTP requests.
	StartupTimeout time.Duration
	// LockTimeout bounds how long Create/Delete wait for a busy conversation
	// lock before returning 409 Conflict.
	LockTimeout time.Duration
}

// UniharnessServer serves the Interactions API by running uniharness in a
// per-conversation AX Task (session-<uuid>).
//
// TODO(security): Like the AX gRPC API, these endpoints currently rely on
// cluster-level network isolation and port-forward access rather than
// per-request authentication, authorization, or rate limiting.
type UniharnessServer struct {
	store          store.Store
	locker         lock.Locker
	tasks          TaskLifecycle
	image          string
	routerURL      string
	httpClient     *http.Client
	startupTimeout time.Duration
	lockTimeout    time.Duration
}

// SessionTaskName returns the Task name for sessionID. Because sessionID is a
// canonical UUID, the result is always a valid 44-character RFC 1123 label.
func SessionTaskName(sessionID string) string {
	return sessionTaskPrefix + strings.ToLower(sessionID)
}

// NewUniharnessServer constructs a UniharnessServer backed by s and tasks.
func NewUniharnessServer(s store.Store, tasks TaskLifecycle, opts UniharnessOptions) *UniharnessServer {
	if opts.Locker == nil {
		opts.Locker = lock.NewMemoryLocker()
	}
	client := opts.HTTPClient
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if opts.RouterTLS != nil {
			cfg := opts.RouterTLS.Clone()
			if cfg.MinVersion < tls.VersionTLS12 {
				cfg.MinVersion = tls.VersionTLS12
			}
			tr.TLSClientConfig = cfg
		} else {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		// No fixed client Timeout: foreground turns are bounded by the caller's
		// request context and atenet-router's route timeout.
		client = &http.Client{Transport: tr}
	}
	startupTimeout := opts.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultStartupTimeout
	}
	lockTimeout := opts.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = defaultLockTimeout
	}
	return &UniharnessServer{
		store:          s,
		locker:         opts.Locker,
		tasks:          tasks,
		image:          opts.Image,
		routerURL:      strings.TrimRight(opts.RouterURL, "/"),
		httpClient:     client,
		startupTimeout: startupTimeout,
		lockTimeout:    lockTimeout,
	}
}

// Register mounts the Interactions API routes on mux.
func (s *UniharnessServer) Register(mux *http.ServeMux) {
	mux.Handle("POST "+interactions.BasePath, s.wrap(s.handleCreate))
	mux.Handle("GET "+interactions.BasePath+"/{id}", s.wrap(s.handleGet))
	mux.Handle("DELETE "+interactions.BasePath+"/{id}", s.wrap(s.handleDelete))
	mux.Handle("POST "+interactions.BasePath+"/{id}/cancel", s.wrap(s.handleCancel))
}

// Handler returns a standalone HTTP handler serving the Interactions API routes.
func (s *UniharnessServer) Handler() http.Handler {
	mux := http.NewServeMux()
	s.Register(mux)
	return mux
}

// Recover scans existing conversation Tasks after an ax-server restart. For any
// unlocked conversation with stored interactions, it marks a stranded
// in_progress head interaction as failed and suspends a Task left running.
func (s *UniharnessServer) Recover(ctx context.Context) error {
	tasks, err := s.store.ListTasks(ctx, "*", 0, 0)
	if err != nil {
		return fmt.Errorf("listing tasks for interaction recovery: %w", err)
	}
	for _, t := range tasks {
		name := t.GetMetadata().GetName()
		if !strings.HasPrefix(name, sessionTaskPrefix) {
			continue
		}
		sessionID := strings.TrimPrefix(name, sessionTaskPrefix)
		if !interactions.IsCanonicalUUID(sessionID) {
			continue
		}
		atespace := cmp.Or(t.GetMetadata().GetAtespace(), v1alpha1.DefaultAtespace)
		if err := s.recoverSession(ctx, atespace, sessionID); err != nil {
			slog.Warn("recovering interaction session", "session", sessionID, "error", err)
		}
	}
	return ctx.Err()
}

func (s *UniharnessServer) recoverSession(ctx context.Context, atespace, sessionID string) error {
	lockCtx, cancel := context.WithTimeout(ctx, recoverLockTimeout)
	unlock, err := s.locker.Lock(lockCtx, lockKind, atespace, sessionID)
	cancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			// Another replica is actively running or deleting this session.
			return nil
		}
		return err
	}
	defer unlock()

	count, err := s.store.CountInteractionsBySession(ctx, atespace, sessionID)
	if err != nil || count == 0 {
		return err
	}
	if head, err := s.store.GetSessionHeadInteraction(ctx, atespace, sessionID); err == nil {
		var ix interactions.Interaction
		if err := json.Unmarshal(head.Data, &ix); err == nil && ix.Status == interactions.StatusInProgress {
			ix.Status = interactions.StatusFailed
			ix.Errors = append(ix.Errors, interactions.Error{
				Code:    "interrupted",
				Message: "interaction interrupted by server restart",
			})
			ix.Updated = interactions.FormatTime(time.Now())
			if data, err := json.Marshal(&ix); err == nil {
				if err := s.store.UpdateInteraction(ctx, atespace, head.ID, data); err != nil {
					return err
				}
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	task, err := s.tasks.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: atespace, Name: SessionTaskName(sessionID)})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil
		}
		return err
	}
	if task.GetStatus().GetState() == v1alpha1.TaskState_TASK_STATE_RUNNING {
		s.suspendTask(atespace, sessionID)
	}
	return nil
}

func (s *UniharnessServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	if s.image == "" {
		interactions.WriteError(w, http.StatusBadRequest, "failed_precondition", "uniharness image is not configured")
		return
	}
	if s.routerURL == "" {
		interactions.WriteError(w, http.StatusBadRequest, "failed_precondition", "router URL is not configured")
		return
	}
	req, err := interactions.ReadCreateRequest(r)
	if err != nil {
		interactions.WriteHTTPError(w, err)
		return
	}
	if err := req.ValidateUnsupported(); err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	ctx := r.Context()
	if err := validateAgentConfig(ctx, req.AgentConfig); err != nil {
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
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
	atespace := v1alpha1.DefaultAtespace

	var (
		sessionID    string
		agentName    string
		effectiveCfg *interactions.AgentConfig
		isNew        bool
		probeID      string
		unlockFn     func()
	)
	var unlockOnce sync.Once
	releaseLock := func() {
		unlockOnce.Do(func() {
			if unlockFn != nil {
				unlockFn()
			}
		})
	}
	defer releaseLock()

	if req.PreviousInteractionID == "" {
		agentName = cmp.Or(req.Agent, defaultAgentName)
		profile, ok := supportedAgents[agentName]
		if !ok {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("agent: unsupported agent %q (want agy, claude, or codex)", agentName))
			return
		}
		if req.AgentConfig != nil && req.AgentConfig.Type == interactions.AgentConfigAntigravity && agentName != "agy" {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", `agent_config.type "antigravity" requires agent "agy"`)
			return
		}
		sessionID = uuid.NewString()
		isNew = true
		probeID = probeUUID
		effectiveCfg = req.AgentConfig.Clone()

		unlockFn, err = s.locker.Lock(ctx, lockKind, atespace, sessionID)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("acquiring interaction session lock", "session", sessionID, "error", err)
				interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
			}
			return
		}
		if err := s.createSessionTask(ctx, atespace, sessionID, profile, effectiveCfg); err != nil {
			writeGRPCError(w, err, "creating interaction task")
			return
		}
	} else {
		if !shouldStore {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", "store=false cannot be used with previous_interaction_id")
			return
		}
		if !interactions.IsCanonicalUUID(req.PreviousInteractionID) {
			interactions.WriteError(w, http.StatusNotFound, "not_found", "previous interaction not found")
			return
		}
		prevRec, _, ok := s.loadContinuable(ctx, w, atespace, req.PreviousInteractionID)
		if !ok {
			return
		}
		unlockFn, ok = s.tryLock(ctx, w, atespace, prevRec.SessionID)
		if !ok {
			return
		}
		// Re-check under the lock in case another turn or delete raced us.
		var prevIx *interactions.Interaction
		prevRec, prevIx, ok = s.loadContinuable(ctx, w, atespace, req.PreviousInteractionID)
		if !ok {
			return
		}
		agentName = cmp.Or(req.Agent, prevIx.Agent)
		if agentName != prevIx.Agent {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", "agent cannot change within a conversation")
			return
		}
		if err := checkFollowUpConfig(agentName, req.AgentConfig, prevIx.AgentConfig); err != nil {
			interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
		sessionID = prevRec.SessionID
		probeID = prevRec.ID
		effectiveCfg = prevIx.AgentConfig.Clone()
	}

	taskName := SessionTaskName(sessionID)
	abortTask := func() {
		if isNew {
			s.deleteTask(atespace, sessionID)
		} else {
			s.suspendTask(atespace, sessionID)
		}
	}

	if _, err := s.tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: taskName}); err != nil {
		if isNew {
			s.deleteTask(atespace, sessionID)
		}
		writeGRPCError(w, err, "resuming interaction task")
		return
	}
	if err := s.waitReady(ctx, atespace, taskName, probeID, !isNew); err != nil {
		abortTask()
		if ctx.Err() != nil {
			return
		}
		var he *interactions.HTTPError
		if errors.As(err, &he) {
			interactions.WriteError(w, he.Status, he.Code, he.Message)
			return
		}
		slog.Warn("waiting for uniharness readiness", "session", sessionID, "error", err)
		interactions.WriteError(w, http.StatusServiceUnavailable, "unavailable", "agent sandbox did not become ready")
		return
	}

	streamTrue := true
	upstreamReq := interactions.CreateRequest{
		Agent:                 agentName,
		Input:                 req.Input,
		PreviousInteractionID: req.PreviousInteractionID,
		Store:                 &shouldStore,
		Stream:                &streamTrue,
	}
	if effectiveCfg != nil && effectiveCfg.Model != "" {
		upstreamReq.AgentConfig = &interactions.AgentConfig{
			Type:  interactions.AgentConfigDynamic,
			Model: effectiveCfg.Model,
		}
	}
	body, err := json.Marshal(&upstreamReq)
	if err != nil {
		abortTask()
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}

	resp, err := s.doActorRequest(ctx, atespace, taskName, http.MethodPost, interactions.BasePath, body, "text/event-stream")
	if err != nil {
		abortTask()
		if ctx.Err() != nil {
			return
		}
		slog.Warn("dispatching interaction to sandbox", "session", sessionID, "error", err)
		interactions.WriteError(w, http.StatusBadGateway, "unavailable", "failed to reach agent sandbox")
		return
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()
		abortTask()
		s.writeUpstreamError(w, resp.StatusCode, raw)
		return
	}

	s.relayInteraction(ctx, w, resp.Body, relayParams{
		atespace:     atespace,
		sessionID:    sessionID,
		taskName:     taskName,
		agentName:    agentName,
		effectiveCfg: effectiveCfg,
		prevID:       req.PreviousInteractionID,
		input:        bytes.Clone(req.Input),
		isNew:        isNew,
		shouldStore:  shouldStore,
		shouldStream: shouldStream,
		releaseLock:  releaseLock,
	})
}

type relayParams struct {
	atespace     string
	sessionID    string
	taskName     string
	agentName    string
	effectiveCfg *interactions.AgentConfig
	prevID       string
	input        json.RawMessage
	isNew        bool
	shouldStore  bool
	shouldStream bool
	releaseLock  func()
}

func (s *UniharnessServer) relayInteraction(ctx context.Context, w http.ResponseWriter, body io.ReadCloser, p relayParams) {
	defer func() { _ = body.Close() }()

	sr := interactions.NewSSEReader(body)
	var (
		ix               *interactions.Interaction
		sse              *interactions.SSEWriter
		exposed          bool
		acc              interactions.StepAccumulator
		streamErrs       []interactions.Error
		completed        *interactions.SSEInteraction
		completedEventID string
		lastEventSeq     int
		streamErr        error
	)
	trackEventID := func(id string) {
		if n, err := strconv.Atoi(id); err == nil && n > lastEventSeq {
			lastEventSeq = n
		}
	}
	nextEventID := func() string {
		lastEventSeq++
		return strconv.Itoa(lastEventSeq)
	}

	for {
		ev, keepalive, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			streamErr = err
			break
		}
		if keepalive {
			if sse != nil {
				_ = sse.Keepalive()
			}
			continue
		}
		trackEventID(ev.EventID)

		switch ev.EventType {
		case interactions.EventInteractionCreated:
			// Treat sandbox output as untrusted: require a canonical UUID and
			// keep control-plane metadata from the validated client request.
			if ix != nil || ev.Interaction == nil || !interactions.IsCanonicalUUID(ev.Interaction.ID) {
				streamErr = errors.New("invalid interaction.created event from sandbox")
				goto doneReading
			}
			now := interactions.FormatTime(time.Now())
			ix = &interactions.Interaction{
				ID:                    ev.Interaction.ID,
				Agent:                 p.agentName,
				AgentConfig:           p.effectiveCfg,
				PreviousInteractionID: p.prevID,
				Status:                interactions.StatusInProgress,
				Input:                 p.input,
				Created:               cmp.Or(ev.Interaction.Created, now),
				Updated:               cmp.Or(ev.Interaction.Updated, now),
			}
			if p.shouldStore {
				data, err := json.Marshal(ix)
				if err != nil {
					streamErr = err
					ix = nil
					goto doneReading
				}
				rec := &store.InteractionRecord{
					Atespace:              p.atespace,
					ID:                    ix.ID,
					SessionID:             p.sessionID,
					PreviousInteractionID: p.prevID,
					Data:                  data,
				}
				if err := s.store.CreateInteraction(ctx, rec); err != nil {
					slog.Error("storing new interaction", "session", p.sessionID, "interaction", ix.ID, "error", err)
					ix = nil
					if p.isNew {
						s.deleteTask(p.atespace, p.sessionID)
					} else {
						s.suspendTask(p.atespace, p.sessionID)
					}
					p.releaseLock()
					if errors.Is(err, store.ErrConflict) {
						interactions.WriteError(w, http.StatusConflict, "conflict", "interaction conflict")
					} else {
						interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
					}
					return
				}
			}
			if p.shouldStream {
				sse = interactions.NewSSEWriter(w)
				if err := sse.Event(interactions.SSEEvent{
					EventType:   interactions.EventInteractionCreated,
					EventID:     ev.EventID,
					Interaction: ix.ToSSE(),
				}); err == nil {
					exposed = true
				}
			}

		case interactions.EventStepStart, interactions.EventStepDelta, interactions.EventStepStop:
			if ix == nil || ev.Index == nil {
				continue
			}
			acc.Apply(ev)
			if sse != nil {
				_ = sse.Event(ev)
			}

		case interactions.EventError:
			if ev.Error == nil {
				continue
			}
			streamErrs = append(streamErrs, *ev.Error)
			if sse != nil {
				_ = sse.Event(ev)
			}

		case interactions.EventInteractionCompleted:
			if ix == nil || ev.Interaction == nil || ev.Interaction.ID != ix.ID || !ev.Interaction.Status.IsTerminal() {
				streamErr = errors.New("invalid interaction.completed event from sandbox")
				goto doneReading
			}
			completed = ev.Interaction
			completedEventID = ev.EventID
		}
	}
doneReading:
	_ = body.Close()

	// Normal completion (including harness-reported failed or cancelled).
	if completed != nil {
		ix.Status = completed.Status
		ix.Steps = completed.Steps
		ix.Usage = completed.Usage
		ix.Errors = streamErrs
		ix.Updated = cmp.Or(completed.Updated, interactions.FormatTime(time.Now()))

		var saveErr error
		if !p.shouldStore {
			s.deleteTask(p.atespace, p.sessionID)
		} else {
			s.suspendTask(p.atespace, p.sessionID)
			saveErr = s.saveInteraction(ctx, p.atespace, ix)
		}
		p.releaseLock()
		if ctx.Err() != nil {
			return
		}
		if saveErr != nil {
			slog.Error("persisting completed interaction", "interaction", ix.ID, "error", saveErr)
			if sse != nil {
				_ = sse.Event(interactions.SSEEvent{
					EventType: interactions.EventError,
					EventID:   nextEventID(),
					Error:     &interactions.Error{Code: "internal", Message: "failed to persist interaction"},
				})
				_ = sse.Done()
			} else {
				interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
			}
			return
		}
		if sse != nil {
			_ = sse.Event(interactions.SSEEvent{
				EventType:   interactions.EventInteractionCompleted,
				EventID:     completedEventID,
				Interaction: ix.ToSSE(),
			})
			_ = sse.Done()
			return
		}
		interactions.WriteJSON(w, http.StatusOK, ix.WithoutInput())
		return
	}

	// Client disconnected or cancelled before completion.
	if ctx.Err() != nil {
		if ix != nil {
			cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_ = s.cancelRemote(cancelCtx, p.atespace, p.taskName, ix.ID)
			cancel()
		}
		switch {
		case !p.shouldStore || ix == nil:
			if p.isNew {
				s.deleteTask(p.atespace, p.sessionID)
			} else {
				s.suspendTask(p.atespace, p.sessionID)
			}
		case !exposed:
			// Unary caller never received ix.ID; remove the unreachable row so
			// it cannot keep the backing Task alive forever.
			delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			_ = s.store.DeleteInteraction(delCtx, p.atespace, ix.ID)
			cancel()
			if p.isNew {
				s.deleteTask(p.atespace, p.sessionID)
			} else {
				s.suspendTask(p.atespace, p.sessionID)
			}
		default:
			ix.Status = interactions.StatusCancelled
			ix.Steps = acc.Steps()
			ix.Errors = streamErrs
			ix.Updated = interactions.FormatTime(time.Now())
			s.suspendTask(p.atespace, p.sessionID)
			if err := s.saveInteraction(ctx, p.atespace, ix); err != nil {
				slog.Error("persisting cancelled interaction", "interaction", ix.ID, "error", err)
			}
		}
		p.releaseLock()
		return
	}

	// Upstream stream ended unexpectedly while the client is still connected.
	reason, needSuspend := s.interruptionReason(ctx, p.atespace, p.taskName)
	if streamErr != nil {
		slog.Warn("uniharness interaction stream interrupted", "session", p.sessionID, "reason", reason, "error", streamErr)
	}
	if ix == nil {
		if p.isNew {
			s.deleteTask(p.atespace, p.sessionID)
		} else if needSuspend {
			s.suspendTask(p.atespace, p.sessionID)
		}
		p.releaseLock()
		interactions.WriteError(w, http.StatusBadGateway, "unavailable", reason)
		return
	}

	ixErr := interactions.Error{Code: "interrupted", Message: reason}
	ix.Status = interactions.StatusFailed
	ix.Steps = acc.Steps()
	ix.Errors = append(streamErrs, ixErr)
	ix.Updated = interactions.FormatTime(time.Now())
	if !p.shouldStore {
		s.deleteTask(p.atespace, p.sessionID)
	} else {
		if needSuspend {
			s.suspendTask(p.atespace, p.sessionID)
		}
		if err := s.saveInteraction(ctx, p.atespace, ix); err != nil {
			slog.Error("persisting interrupted interaction", "interaction", ix.ID, "error", err)
		}
	}
	p.releaseLock()
	if sse != nil {
		_ = sse.Event(interactions.SSEEvent{
			EventType: interactions.EventError,
			EventID:   nextEventID(),
			Error:     &ixErr,
		})
		_ = sse.Event(interactions.SSEEvent{
			EventType:   interactions.EventInteractionCompleted,
			EventID:     nextEventID(),
			Interaction: ix.ToSSE(),
		})
		_ = sse.Done()
		return
	}
	interactions.WriteJSON(w, http.StatusOK, ix.WithoutInput())
}

func (s *UniharnessServer) handleGet(w http.ResponseWriter, r *http.Request) {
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
	_, ix, ok := s.loadInteraction(r.Context(), w, v1alpha1.DefaultAtespace, id, "interaction not found")
	if !ok {
		return
	}
	if !includeInput {
		ix.Input = nil
	}
	interactions.WriteJSON(w, http.StatusOK, ix)
}

func (s *UniharnessServer) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !interactions.IsCanonicalUUID(id) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	ctx := r.Context()
	atespace := v1alpha1.DefaultAtespace
	rec, ix, ok := s.loadInteraction(ctx, w, atespace, id, "interaction not found")
	if !ok {
		return
	}
	if ix.Status != interactions.StatusInProgress {
		interactions.WriteError(w, http.StatusConflict, "conflict", "interaction is not in progress")
		return
	}
	resp, err := s.doActorRequest(ctx, atespace, SessionTaskName(rec.SessionID), http.MethodPost, interactions.BasePath+"/"+url.PathEscape(id)+"/cancel", nil, "application/json")
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.Warn("cancelling interaction in sandbox", "interaction", id, "error", err)
		interactions.WriteError(w, http.StatusBadGateway, "unavailable", "failed to reach agent sandbox")
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, interactions.MaxSSEEventBytes))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.writeUpstreamError(w, resp.StatusCode, raw)
		return
	}
	var remote interactions.Interaction
	if err := json.Unmarshal(raw, &remote); err == nil && remote.Status.IsTerminal() {
		ix.Status = remote.Status
		ix.Steps = remote.Steps
		ix.Usage = remote.Usage
		ix.Errors = remote.Errors
		ix.Updated = cmp.Or(remote.Updated, interactions.FormatTime(time.Now()))
	} else {
		ix.Status = interactions.StatusCancelled
		ix.Updated = interactions.FormatTime(time.Now())
	}
	interactions.WriteJSON(w, http.StatusOK, ix.WithoutInput())
}

func (s *UniharnessServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !interactions.IsCanonicalUUID(id) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
		return
	}
	ctx := r.Context()
	atespace := v1alpha1.DefaultAtespace
	rec, ix, ok := s.loadInteraction(ctx, w, atespace, id, "interaction not found")
	if !ok {
		return
	}
	if ix.Status == interactions.StatusInProgress {
		interactions.WriteError(w, http.StatusConflict, "conflict", "cannot delete an in-progress interaction; cancel it first")
		return
	}

	unlock, ok := s.tryLock(ctx, w, atespace, rec.SessionID)
	if !ok {
		return
	}
	defer unlock()

	rec, ix, ok = s.loadInteraction(ctx, w, atespace, id, "interaction not found")
	if !ok {
		return
	}
	if ix.Status == interactions.StatusInProgress {
		interactions.WriteError(w, http.StatusConflict, "conflict", "cannot delete an in-progress interaction; cancel it first")
		return
	}

	count, err := s.store.CountInteractionsBySession(ctx, atespace, rec.SessionID)
	if err != nil {
		slog.Error("counting session interactions", "session", rec.SessionID, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	// Delete the backing Task before removing its last interaction row so a
	// transient DeleteTask failure leaves the row in place for retry.
	if count == 1 {
		taskName := SessionTaskName(rec.SessionID)
		if _, err := s.tasks.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: taskName}); err != nil && status.Code(err) != codes.NotFound {
			writeGRPCError(w, err, "deleting interaction task")
			return
		}
	}
	if err := s.store.DeleteInteraction(ctx, atespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			interactions.WriteError(w, http.StatusNotFound, "not_found", "interaction not found")
			return
		}
		slog.Error("deleting interaction", "interaction", id, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	interactions.WriteJSON(w, http.StatusOK, struct{}{})
}

func (s *UniharnessServer) loadInteraction(ctx context.Context, w http.ResponseWriter, atespace, id, notFoundMsg string) (*store.InteractionRecord, *interactions.Interaction, bool) {
	rec, err := s.store.GetInteraction(ctx, atespace, id)
	if errors.Is(err, store.ErrNotFound) {
		interactions.WriteError(w, http.StatusNotFound, "not_found", notFoundMsg)
		return nil, nil, false
	}
	if err != nil {
		slog.Error("getting interaction", "interaction", id, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return nil, nil, false
	}
	var ix interactions.Interaction
	if err := json.Unmarshal(rec.Data, &ix); err != nil {
		slog.Error("decoding stored interaction", "interaction", id, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return nil, nil, false
	}
	return rec, &ix, true
}

func (s *UniharnessServer) loadContinuable(ctx context.Context, w http.ResponseWriter, atespace, id string) (*store.InteractionRecord, *interactions.Interaction, bool) {
	rec, ix, ok := s.loadInteraction(ctx, w, atespace, id, "previous interaction not found")
	if !ok {
		return nil, nil, false
	}
	if ix.Status == interactions.StatusInProgress {
		interactions.WriteError(w, http.StatusConflict, "conflict", "previous interaction is still in progress")
		return nil, nil, false
	}
	if !rec.Head {
		interactions.WriteError(w, http.StatusConflict, "conflict", "previous interaction is not the latest in its conversation; branching is not supported")
		return nil, nil, false
	}
	return rec, ix, true
}

func (s *UniharnessServer) tryLock(ctx context.Context, w http.ResponseWriter, atespace, sessionID string) (func(), bool) {
	lockCtx, cancel := context.WithTimeout(ctx, s.lockTimeout)
	unlock, err := s.locker.Lock(lockCtx, lockKind, atespace, sessionID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		if errors.Is(err, context.DeadlineExceeded) {
			interactions.WriteError(w, http.StatusConflict, "conflict", "conversation is busy with another interaction")
			return nil, false
		}
		slog.Error("acquiring interaction session lock", "session", sessionID, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return nil, false
	}
	return unlock, true
}

func (s *UniharnessServer) saveInteraction(ctx context.Context, atespace string, ix *interactions.Interaction) error {
	data, err := json.Marshal(ix)
	if err != nil {
		return err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return s.store.UpdateInteraction(saveCtx, atespace, ix.ID, data)
}

func (s *UniharnessServer) createSessionTask(ctx context.Context, atespace, sessionID string, profile agentProfile, cfg *interactions.AgentConfig) error {
	var gwRef *v1alpha1.GatewayRef
	if cfg != nil && cfg.Gateway != nil {
		gwRef = &v1alpha1.GatewayRef{Name: cfg.Gateway.Name}
	} else {
		if err := s.ensureDefaultGateway(ctx, atespace, profile); err != nil {
			return err
		}
		gwRef = &v1alpha1.GatewayRef{Name: profile.gatewayName}
	}
	var res *interactions.Resources
	if cfg != nil {
		res = cfg.Resources
	}
	cmd := []string{
		uniharnessBinary,
		"uniharness",
		"-addr", metadata.DefaultAgentAddr,
		"-agent", profile.name,
		"-allow-bypass",
		"-config-dir", "/workspace/.uniharness",
		"-workdir", "/workspace",
	}
	task := &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     SessionTaskName(sessionID),
			Atespace: atespace,
		},
		Spec: &v1alpha1.TaskSpec{
			Profile:  &v1alpha1.Profile{Image: s.image, Resources: effectiveResources(res)},
			Commands: cmd,
			Gateway:  gwRef,
			Env: []*v1alpha1.EnvVar{
				// The egress Gateway replaces the API key header with the real
				// Secret outside the sandbox; the placeholder enables API-key
				// auth in the harness without exposing credentials inside the
				// sandbox.
				{Name: profile.envVar, Value: "placeholder"},
			},
			SessionId: sessionID,
		},
	}
	_, err := s.tasks.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: task})
	return err
}

func (s *UniharnessServer) ensureDefaultGateway(ctx context.Context, atespace string, profile agentProfile) error {
	_, err := s.tasks.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: profile.gatewayName})
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.NotFound {
		return err
	}
	gw := &v1alpha1.Gateway{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindGateway,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     profile.gatewayName,
			Atespace: atespace,
		},
		Spec: &v1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{profile.hostname},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{
								{
									Header:        profile.header,
									Prefix:        profile.prefix,
									CredentialUri: fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", atespace, profile.secretName, profile.secretKey),
								},
							},
						},
					},
				},
			},
		},
	}
	if _, err := s.tasks.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{Gateway: gw}); err != nil && status.Code(err) != codes.AlreadyExists {
		return err
	}
	return nil
}

func (s *UniharnessServer) waitReady(ctx context.Context, atespace, taskName, probeID string, isFollowUp bool) error {
	probeCtx, cancel := context.WithTimeout(ctx, s.startupTimeout)
	defer cancel()
	path := interactions.BasePath + "/" + url.PathEscape(probeID)
	for {
		resp, err := s.doActorRequest(probeCtx, atespace, taskName, http.MethodGet, path, nil, "application/json")
		if err == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, interactions.MaxSSEEventBytes))
			_ = resp.Body.Close()
			isJSON := isJSONContentType(resp.Header.Get("Content-Type"))
			switch {
			case resp.StatusCode == http.StatusOK && isJSON:
				if !isFollowUp {
					return nil
				}
				var remote interactions.Interaction
				if err := json.Unmarshal(raw, &remote); err != nil {
					return fmt.Errorf("decoding sandbox interaction: %w", err)
				}
				if remote.Status != interactions.StatusInProgress {
					return nil
				}
				// A memory snapshot can restore a previously interrupted turn.
				// Cancel it before sending the next interaction.
				_ = s.cancelRemote(probeCtx, atespace, taskName, probeID)
			case resp.StatusCode == http.StatusNotFound && isJSON:
				if !isFollowUp {
					return nil
				}
				return &interactions.HTTPError{
					Status:  http.StatusConflict,
					Code:    "failed_precondition",
					Message: "previous interaction is no longer present in the sandbox",
				}
			case resp.StatusCode == http.StatusBadGateway,
				resp.StatusCode == http.StatusServiceUnavailable,
				resp.StatusCode == http.StatusGatewayTimeout,
				resp.StatusCode == http.StatusNotFound && !isJSON:
				// Sandbox process or router route is still starting.
			default:
				return fmt.Errorf("unexpected readiness status %d", resp.StatusCode)
			}
		}
		select {
		case <-probeCtx.Done():
			return probeCtx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *UniharnessServer) cancelRemote(ctx context.Context, atespace, taskName, id string) error {
	path := interactions.BasePath + "/" + url.PathEscape(id) + "/cancel"
	resp, err := s.doActorRequest(ctx, atespace, taskName, http.MethodPost, path, nil, "application/json")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		return nil
	}
	return fmt.Errorf("cancel returned HTTP %d", resp.StatusCode)
}

func (s *UniharnessServer) doActorRequest(ctx context.Context, atespace, taskName, method, path string, body []byte, accept string) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.routerURL+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("ate-target-actor", atespace+"/"+taskName)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return s.httpClient.Do(req)
}

func (s *UniharnessServer) interruptionReason(ctx context.Context, atespace, taskName string) (reason string, needSuspend bool) {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	task, err := s.tasks.GetTask(checkCtx, &v1alpha1.GetTaskRequest{Atespace: atespace, Name: taskName})
	if status.Code(err) == codes.NotFound {
		return "interaction task was deleted", false
	}
	if err != nil {
		return "harness stream interrupted", true
	}
	for _, c := range task.GetStatus().GetConditions() {
		if c.GetType() == v1alpha1.ConditionReady && c.GetReason() == v1alpha1.ReasonActorNotFound {
			return "interaction task actor was removed", false
		}
	}
	switch st := task.GetStatus().GetState(); st {
	case v1alpha1.TaskState_TASK_STATE_RUNNING, v1alpha1.TaskState_TASK_STATE_RESUMING, v1alpha1.TaskState_TASK_STATE_UNSPECIFIED:
		return "harness stream interrupted", true
	default:
		return fmt.Sprintf("interaction task stopped: %s", st), false
	}
}

func (s *UniharnessServer) suspendTask(atespace, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if _, err := s.tasks.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{
		Atespace: atespace,
		Name:     SessionTaskName(sessionID),
	}); err != nil && status.Code(err) != codes.NotFound {
		slog.Warn("suspending idle interaction task", "atespace", atespace, "session", sessionID, "error", err)
	}
}

func (s *UniharnessServer) deleteTask(atespace, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if _, err := s.tasks.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     SessionTaskName(sessionID),
	}); err != nil && status.Code(err) != codes.NotFound {
		slog.Warn("deleting interaction task", "atespace", atespace, "session", sessionID, "error", err)
	}
}

func (s *UniharnessServer) writeUpstreamError(w http.ResponseWriter, code int, raw []byte) {
	if code >= 400 && code < 500 {
		var er interactions.ErrorResponse
		if json.Unmarshal(raw, &er) == nil && er.Error.Message != "" {
			interactions.WriteError(w, code, cmp.Or(er.Error.Code, "invalid_argument"), er.Error.Message)
			return
		}
	}
	slog.Warn("unexpected error from agent sandbox", "status", code)
	interactions.WriteError(w, http.StatusBadGateway, "unavailable", "agent sandbox returned an error")
}

func (s *UniharnessServer) wrap(fn http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if v := recover(); v != nil {
				slog.Error("panic in interactions handler", "method", r.Method, "path", r.URL.Path, "panic", v)
				if !rw.wrote {
					interactions.WriteError(rw, http.StatusInternalServerError, "internal", "internal server error")
				}
			}
			// Never log request bodies: they contain user prompts.
			slog.Info("interactions", "method", r.Method, "path", r.URL.Path, "status", rw.status, "dur", time.Since(start).Round(time.Millisecond))
		}()
		fn(rw, r)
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

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func validateAgentConfig(ctx context.Context, cfg *interactions.AgentConfig) error {
	if cfg == nil {
		return nil
	}
	if err := session.ValidateModel(cfg.Model); err != nil {
		return err
	}
	op := operation.Operation{Type: operation.Create}
	var errs field.ErrorList
	if cfg.Gateway != nil {
		gw := &v1alpha1.GatewayRef{Name: cfg.Gateway.Name}
		errs = append(errs, apivalidation.Validate_GatewayRef(ctx, op, field.NewPath("agent_config", "gateway"), gw, nil)...)
	}
	if cfg.Resources != nil {
		res := toProtoResources(cfg.Resources)
		errs = append(errs, apivalidation.Validate_ResourcesSpec(ctx, op, field.NewPath("agent_config", "resources"), res, nil)...)
	}
	if len(errs) > 0 {
		return errs.ToAggregate()
	}
	return nil
}

func checkFollowUpConfig(agentName string, next, prev *interactions.AgentConfig) error {
	if next == nil {
		return nil
	}
	if next.Type == interactions.AgentConfigAntigravity && agentName != "agy" {
		return errors.New(`agent_config.type "antigravity" requires agent "agy"`)
	}
	var (
		prevModel string
		prevGW    string
		prevRes   *interactions.Resources
	)
	if prev != nil {
		prevModel = prev.Model
		if prev.Gateway != nil {
			prevGW = prev.Gateway.Name
		}
		prevRes = prev.Resources
	}
	if next.Model != "" && next.Model != prevModel {
		return errors.New("agent_config.model cannot change within a conversation")
	}
	if next.Gateway != nil && next.Gateway.Name != prevGW {
		return errors.New("agent_config.gateway cannot change within a conversation")
	}
	if next.Resources != nil {
		want := effectiveResources(prevRes).GetLimits()
		got := effectiveResources(next.Resources).GetLimits()
		if got.GetCpu() != want.GetCpu() || got.GetMemory() != want.GetMemory() {
			return errors.New("agent_config.resources cannot change within a conversation")
		}
	}
	return nil
}

func toProtoResources(r *interactions.Resources) *v1alpha1.ResourcesSpec {
	if r == nil {
		return nil
	}
	out := &v1alpha1.ResourcesSpec{}
	if r.Limits != nil {
		out.Limits = &v1alpha1.ResourceList{
			Cpu:    r.Limits.CPU,
			Memory: r.Limits.Memory,
		}
	}
	return out
}

func effectiveResources(r *interactions.Resources) *v1alpha1.ResourcesSpec {
	var cpu, mem string
	if r != nil && r.Limits != nil {
		cpu = r.Limits.CPU
		mem = r.Limits.Memory
	}
	return &v1alpha1.ResourcesSpec{
		Limits: &v1alpha1.ResourceList{
			Cpu:    cmp.Or(cpu, "2"),
			Memory: cmp.Or(mem, "4Gi"),
		},
	}
}

func isJSONContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && mt == "application/json"
}

func writeGRPCError(w http.ResponseWriter, err error, op string) {
	st, ok := status.FromError(err)
	if !ok {
		slog.Error(op, "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	switch st.Code() {
	case codes.InvalidArgument:
		interactions.WriteError(w, http.StatusBadRequest, "invalid_argument", st.Message())
	case codes.FailedPrecondition:
		interactions.WriteError(w, http.StatusBadRequest, "failed_precondition", st.Message())
	case codes.NotFound:
		interactions.WriteError(w, http.StatusNotFound, "not_found", st.Message())
	case codes.AlreadyExists, codes.Aborted:
		interactions.WriteError(w, http.StatusConflict, "conflict", st.Message())
	case codes.Unavailable:
		interactions.WriteError(w, http.StatusServiceUnavailable, "unavailable", st.Message())
	case codes.DeadlineExceeded:
		interactions.WriteError(w, http.StatusGatewayTimeout, "deadline_exceeded", st.Message())
	default:
		slog.Error(op, "code", st.Code().String(), "error", err)
		interactions.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
	}
}
