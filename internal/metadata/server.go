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

package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/agent-substrate/env/guest"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Server is the cloud-style metadata server running inside the task actor container.
// It runs two listeners. The probe listener on all interfaces serves /healthz and
// /readyz, the push endpoints when ServerOptions.OnSetup or OnTask is set, and
// the guest gRPC services when debug is enabled, all multiplexed on one port.
// The metadata listener serves the /metadata endpoints on loopback only, so they
// are reachable from inside the container and nowhere else.
type Server struct {
	server         *http.Server
	metadataServer *http.Server
	probeAddr      string // bound address of the probe listener, set by Start
	metadataAddr   string // bound address of the metadata listener, set by Start
	grpcServer     *grpc.Server
	grpcCleanup    func()
	guestCfg       guest.Config
	mu             sync.RWMutex
	task           *v1alpha1.Task
	workspace      *v1alpha1.Workspace
	goalText       string
	workspaceReady bool
	onSetup        func(*v1alpha1.Workspace) error
	onTask         func(*v1alpha1.Task, *v1alpha1.Workspace) error
	setupJob       *pushJob
	taskJob        *pushJob
	stopped        bool
	pushWG         sync.WaitGroup
}

// pushJob tracks an in-flight or completed push so concurrent or reconnected
// requests for the same object wait on the same in-progress work, and later
// retries get the cached outcome.
type pushJob struct {
	meta *v1alpha1.ObjectMeta
	done chan struct{}
	err  error
}

func (j *pushJob) isDone() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// ServerOptions configures optional settings for the metadata and guest server.
type ServerOptions struct {
	WorkspacePath string
	LogDir        string
	// MetadataPort is the loopback port for the /metadata endpoints. Zero picks
	// a free port; read the result from MetadataURL after Start.
	MetadataPort int
	// OnSetup serves POST /runner/v1alpha1/setup when non-nil. The push blocks
	// until OnSetup returns and replies 200 on nil error or 500 with the error.
	OnSetup func(*v1alpha1.Workspace) error
	// OnTask serves POST /runner/v1alpha1/task when non-nil. The push blocks
	// until OnTask returns and replies 200 on nil error or 500 with the error.
	OnTask func(*v1alpha1.Task, *v1alpha1.Workspace) error
	// AgentServiceAddr is the loopback address of the in-sandbox AgentService
	// gRPC server (such as uniharness) to proxy /ax.v1alpha1.AgentService/
	// requests to. Defaults to $AX_AGENT_ADDR or DefaultAgentServiceAddr.
	AgentServiceAddr string
}

// DefaultAgentServiceAddr is the default loopback address where an in-sandbox
// AgentService process (uniharness) listens.
const DefaultAgentServiceAddr = "127.0.0.1:7777"

// NewServer creates a new metadata and guest server serving the task and its
// bound workspace, which may be nil. port is the probe and guest port; the
// metadata endpoints use ServerOptions.MetadataPort on loopback. A zero port
// picks a free one.
func NewServer(port int, task *v1alpha1.Task, ws *v1alpha1.Workspace, opts ...ServerOptions) *Server {
	var opt ServerOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	guestCfg := guest.DefaultConfig()
	if opt.WorkspacePath != "" {
		guestCfg.Workspace = opt.WorkspacePath
	}
	if opt.LogDir != "" {
		guestCfg.LogDir = opt.LogDir
	}

	s := &Server{
		guestCfg:  guestCfg,
		task:      task,
		workspace: ws,
		goalText:  task.GetSpec().GetGoal().GetText(),
		onSetup:   opt.OnSetup,
		onTask:    opt.OnTask,
	}

	// Guest services expose process execution and file access inside the container,
	// so they are only served when the task opts in via spec.remoteAccess.enabled.
	if task.GetSpec().GetRemoteAccess().GetEnabled() {
		s.ensureGuestServerLocked()
	} else {
		slog.Info("guest services disabled; set spec.remoteAccess.enabled: true on the Task to enable ax ssh")
	}

	// Probe endpoints, reachable from outside the container.
	probeMux := http.NewServeMux()
	probeMux.HandleFunc("/healthz", s.handleHealthz)
	probeMux.HandleFunc("/readyz", s.handleReadyz)
	if opt.OnSetup != nil {
		probeMux.HandleFunc("POST "+v1alpha1.RunnerSetupPath, s.handleSetupPush)
	}
	if opt.OnTask != nil {
		probeMux.HandleFunc("POST "+v1alpha1.RunnerTaskPath, s.handleTaskPush)
	}

	agentAddr := opt.AgentServiceAddr
	if agentAddr == "" {
		agentAddr = os.Getenv("AX_AGENT_ADDR")
	}
	if agentAddr == "" {
		agentAddr = DefaultAgentServiceAddr
	}
	h2cProtocols := new(http.Protocols)
	h2cProtocols.SetUnencryptedHTTP2(true)
	agentProxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: agentAddr})
			pr.Out.Host = pr.In.Host
		},
		Transport: &http.Transport{
			Protocols: h2cProtocols,
		},
		FlushInterval: -1,
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isGRPC := r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
		if isGRPC && strings.HasPrefix(r.URL.Path, "/ax.v1alpha1.AgentService/") {
			agentProxy.ServeHTTP(w, r)
			return
		}
		s.mu.RLock()
		grpcSrv := s.grpcServer
		s.mu.RUnlock()
		if grpcSrv != nil && isGRPC {
			grpcSrv.ServeHTTP(w, r)
			return
		}
		probeMux.ServeHTTP(w, r)
	})

	s.server = &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: handler,
	}
	s.server.Protocols = new(http.Protocols)
	s.server.Protocols.SetHTTP1(true)
	s.server.Protocols.SetUnencryptedHTTP2(true)

	// Metadata endpoints, for the task command only:
	// /metadata/v1alpha1/ax/task        the Task
	// /metadata/v1alpha1/ax/workspace   the bound Workspace, as YAML
	// /metadata/v1alpha1/ax/goal        the natural-language goal text
	metadataMux := http.NewServeMux()
	metadataMux.HandleFunc("/metadata/v1alpha1/ax/task", s.handleTask)
	metadataMux.HandleFunc("/metadata/v1alpha1/ax/workspace", s.handleWorkspace)
	metadataMux.HandleFunc("/metadata/v1alpha1/ax/goal", s.handleGoal)

	s.metadataServer = &http.Server{
		Addr:    net.JoinHostPort("127.0.0.1", fmt.Sprint(opt.MetadataPort)),
		Handler: metadataMux,
	}

	return s
}

// MetadataURL is the base URL of the metadata endpoints, as handed to the task
// command in AX_METADATA_URL. It is empty until Start succeeds.
func (s *Server) MetadataURL() string {
	if s.metadataAddr == "" {
		return ""
	}
	return "http://" + s.metadataAddr
}

// Start begins serving the probe, guest, and metadata endpoints in background goroutines.
func (s *Server) Start() error {
	lis, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return fmt.Errorf("probe and guest server listening on %s: %w", s.server.Addr, err)
	}
	metadataLis, err := net.Listen("tcp", s.metadataServer.Addr)
	if err != nil {
		_ = lis.Close()
		return fmt.Errorf("metadata server listening on %s: %w", s.metadataServer.Addr, err)
	}

	s.probeAddr = lis.Addr().String()
	s.metadataAddr = metadataLis.Addr().String()
	slog.Info("probe and guest server started", "addr", s.probeAddr)
	slog.Info("metadata server started", "addr", s.metadataAddr)

	go func() {
		if err := s.server.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("probe and guest server error", "error", err)
		}
	}()
	go func() {
		if err := s.metadataServer.Serve(metadataLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("metadata server error", "error", err)
		}
	}()

	return nil
}

// Stop gracefully stops the probe, guest, and metadata servers and waits for
// any in-flight push callbacks to finish (bounded by ctx).
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	cleanup := s.grpcCleanup
	s.grpcCleanup = nil
	s.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	// Shut both servers down concurrently so one draining its connections does
	// not hold the other open or use up ctx's deadline.
	var wg sync.WaitGroup
	var probeErr, metadataErr error
	wg.Go(func() { probeErr = s.server.Shutdown(ctx) })
	wg.Go(func() { metadataErr = s.metadataServer.Shutdown(ctx) })
	wg.Wait()

	// Wait for any detached push goroutines (e.g. whose HTTP caller dropped
	// before Stop) so callers can safely tear down resources afterwards.
	pushDone := make(chan struct{})
	go func() {
		s.pushWG.Wait()
		close(pushDone)
	}()
	select {
	case <-pushDone:
	case <-ctx.Done():
	}
	return errors.Join(probeErr, metadataErr)
}

// UpdateState allows dynamic updates to the current Task and Workspace.
func (s *Server) UpdateState(task *v1alpha1.Task, ws *v1alpha1.Workspace) {
	s.UpdateAssignment(task, ws, task.GetSpec().GetGoal().GetText())
}

// UpdateAssignment updates the served Task, Workspace, and goal text together
// when the runner starts a pushed task.
func (s *Server) UpdateAssignment(task *v1alpha1.Task, ws *v1alpha1.Workspace, goalText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.task = task
	s.workspace = ws
	s.goalText = goalText
	if p := task.GetSpec().GetWorkspace().GetPath(); p != "" && s.grpcServer == nil {
		s.guestCfg.Workspace = p
	}
	if task.GetSpec().GetRemoteAccess().GetEnabled() {
		s.ensureGuestServerLocked()
	}
}

func (s *Server) ensureGuestServerLocked() {
	if s.grpcServer != nil {
		return
	}
	grpcServer, grpcCleanup, err := guest.NewServer(s.guestCfg)
	if err != nil {
		slog.Error("failed to initialize guest gRPC server", "error", err)
		return
	}
	s.grpcServer = grpcServer
	s.grpcCleanup = grpcCleanup
	slog.Info("guest services enabled (spec.remoteAccess.enabled is true)")
}

// SetWorkspaceReady updates whether the maiden run workspace setup has completed.
func (s *Server) SetWorkspaceReady(ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaceReady = ready
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	ready := s.workspaceReady
	s.mu.RUnlock()

	if !ready {
		http.Error(w, "workspace initializing", http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// handleSetupPush accepts a Workspace to set up and blocks until setup finishes.
// It replies 200 on success, 500 with the reason on failure, 400 on bad YAML,
// and 409 when the runner holds other work.
func (s *Server) handleSetupPush(w http.ResponseWriter, r *http.Request) {
	var ws v1alpha1.Workspace
	if _, err := decodePush(r, &ws); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.runOrAttachPush(w, r, ws.GetMetadata(), func() (*pushJob, string) {
		if s.taskJob != nil {
			return nil, "runner is running a task"
		}
		if s.setupJob != nil && !sameObject(s.setupJob.meta, ws.GetMetadata()) {
			return nil, "runner is setting up another workspace"
		}
		return s.setupJob, ""
	}, func(job *pushJob) {
		s.setupJob = job
	}, func() error {
		return s.onSetup(&ws)
	})
}

// handleTaskPush accepts a Task, optionally followed by its bound Workspace,
// and blocks until workspace setup finishes and the task command has started.
// It replies 200 on success, 500 with the reason on failure, 400 on bad YAML,
// and 409 when the runner holds another task.
func (s *Server) handleTaskPush(w http.ResponseWriter, r *http.Request) {
	var task v1alpha1.Task
	var ws v1alpha1.Workspace
	n, err := decodePush(r, &task, &ws)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var boundWS *v1alpha1.Workspace
	if n > 1 {
		boundWS = &ws
	}
	s.runOrAttachPush(w, r, task.GetMetadata(), func() (*pushJob, string) {
		if s.setupJob != nil && !s.setupJob.isDone() {
			return nil, "runner is setting up a workspace"
		}
		if s.taskJob != nil && !sameObject(s.taskJob.meta, task.GetMetadata()) {
			return nil, "runner is running another task"
		}
		return s.taskJob, ""
	}, func(job *pushJob) {
		s.taskJob = job
	}, func() error {
		return s.onTask(&task, boundWS)
	})
}

// runOrAttachPush starts, re-attaches to, or rejects a push under s.mu, then
// waits for the job to finish or the caller's HTTP connection to drop.
func (s *Server) runOrAttachPush(
	w http.ResponseWriter,
	r *http.Request,
	meta *v1alpha1.ObjectMeta,
	lookup func() (existing *pushJob, conflict string),
	store func(*pushJob),
	run func() error,
) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
		return
	}
	job, conflict := lookup()
	if conflict != "" {
		s.mu.Unlock()
		http.Error(w, conflict, http.StatusConflict)
		return
	}
	if job != nil {
		if job.isDone() {
			err := job.err
			s.mu.Unlock()
			writePushResult(w, err)
			return
		}
		s.mu.Unlock()
	} else {
		job = &pushJob{
			meta: meta,
			done: make(chan struct{}),
		}
		store(job)
		s.pushWG.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.pushWG.Done()
			job.err = run()
			close(job.done)
		}()
	}

	select {
	case <-job.done:
		writePushResult(w, job.err)
	case <-r.Context().Done():
		// Caller disconnected or timed out; leave the job running so a
		// subsequent push for the same object can reconnect to it.
	}
}

func writePushResult(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// maxPushBytes caps the size of a push body.
const maxPushBytes = 4 << 20

// decodePush reads and decodes the YAML documents of a push body into objs in
// order and returns how many it decoded. The first is required; later ones are
// optional. Reading the body to EOF before decoding ensures Go's HTTP/1.1
// server starts background disconnect detection so r.Context() cancels promptly
// if the caller drops while waiting. Unknown fields are ignored, so an older
// runner accepts what a newer ax-server sends.
func decodePush(r *http.Request, objs ...proto.Message) (int, error) {
	// Drain r.Body to io.EOF rather than streaming straight into yaml.NewDecoder:
	// Go's HTTP/1.1 server only starts its background disconnect-detection read
	// once the request body reaches EOF, and yaml.NewDecoder can stop before EOF.
	// Without this, r.Context().Done() would not fire when a waiting caller drops.
	data, err := io.ReadAll(io.LimitReader(r.Body, maxPushBytes+1))
	if err != nil {
		return 0, fmt.Errorf("reading push: %w", err)
	}
	if len(data) > maxPushBytes {
		return 0, fmt.Errorf("push body exceeds %d bytes", maxPushBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for i, obj := range objs {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) && i > 0 {
				return i, nil
			}
			return i, fmt.Errorf("decoding push: %w", err)
		}
		if err := v1alpha1.UnmarshalYAMLLenient(&doc, obj); err != nil {
			return i, fmt.Errorf("decoding push: %w", err)
		}
	}
	return len(objs), nil
}

// sameObject reports whether a and b identify the same object.
func sameObject(a, b *v1alpha1.ObjectMeta) bool {
	return a.GetAtespace() == b.GetAtespace() && a.GetName() == b.GetName() && a.GetUid() == b.GetUid()
}

func (s *Server) handleTask(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	task := s.task
	s.mu.RUnlock()

	if task == nil {
		http.Error(w, "task metadata not available", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	if err := yaml.NewEncoder(w).Encode(task); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleWorkspace serves the bound workspace as YAML, or 404 when the task
// binds none.
func (s *Server) handleWorkspace(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	ws := s.workspace
	s.mu.RUnlock()

	if ws == nil {
		http.Error(w, "workspace metadata not available", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	if err := yaml.NewEncoder(w).Encode(ws); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleGoal serves the task's natural-language goal text as plain text, or
// 404 when no goal is set.
func (s *Server) handleGoal(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	goal := s.goalText
	s.mu.RUnlock()

	if goal == "" {
		http.Error(w, "goal metadata not available", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(goal))
}
