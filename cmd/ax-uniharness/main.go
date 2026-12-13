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

// Command ax-uniharness runs the uniharness server: an ax.v1alpha1.AgentService
// gRPC API in front of a coding agent CLI (Antigravity, Claude Code or Codex).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/server"
	"github.com/google/ax/internal/uniharness/session"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "uniharness:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr             = flag.String("addr", "127.0.0.1:7777", "listen address; the API has no authentication, so keep it on loopback")
		agentName        = flag.String("agent", "agy", "default agent for gRPC AgentService sessions: agy, claude or codex")
		allowBypass      = flag.Bool("allow-bypass", false, `allow sessions with PERMISSION_MODE_BYPASS (agent runs tools without approval)`)
		agentIdleTimeout = flag.Duration("agent-idle-timeout", 10*time.Minute, "stop a session's agent process after it has been idle this long (it restarts on the next input)")
		runTimeout       = flag.Duration("run-timeout", 30*time.Minute, "maximum time an agent may spend on one run (input or compaction)")
		configDir        = flag.String("config-dir", "", `directory where uniharness keeps its files, such as sessions (default "~/.uniharness"; "none" keeps everything in memory)`)
		tlsCert          = flag.String("tls-cert", "", "TLS certificate file")
		tlsKey           = flag.String("tls-key", "", "TLS key file")
		workDir          = flag.String("workdir", "", "directory the agent works in (default: current directory)")
		disallowUI       = flag.Bool("disallow-ui", false, "do not serve the web UI under /ui/")
	)
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	allAgents := []harness.Harness{
		&harness.Antigravity{},
		&harness.Claude{},
		&harness.Codex{},
	}
	agent, err := selectAgent(*agentName, allAgents...)
	if err != nil {
		return err
	}
	reg := harness.NewRegistry(allAgents...)
	for _, h := range reg.List() {
		if bin, err := h.Binary(); err == nil {
			log.Info("agent available", "agent", h.Name(), "binary", bin)
		} else {
			log.Warn("agent not installed", "agent", h.Name())
		}
	}

	if *configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("finding the config directory: %w (set -config-dir)", err)
		}
		*configDir = filepath.Join(home, ".uniharness")
	}
	sessionsDir := "" // in memory
	if *configDir != "none" {
		sessionsDir = filepath.Join(*configDir, "sessions")
	}

	mgr, err := session.NewManager(session.Config{
		WorkDir:          *workDir,
		AllowBypass:      *allowBypass,
		AgentIdleTimeout: *agentIdleTimeout,
		RunTimeout:       *runTimeout,
		SessionsDir:      sessionsDir,
		Logger:           log,
	}, reg)
	if err != nil {
		return err
	}
	defer mgr.Shutdown()

	useTLS := *tlsCert != "" || *tlsKey != ""
	var grpcOpts []grpc.ServerOption
	if *disallowUI && useTLS {
		creds, err := credentials.NewServerTLSFromFile(*tlsCert, *tlsKey)
		if err != nil {
			return err
		}
		grpcOpts = append(grpcOpts, grpc.Creds(creds))
	}

	api, err := server.New(mgr, server.Config{
		Agent:      agent.Name(),
		DisallowUI: *disallowUI,
		Logger:     log,
	}, grpcOpts...)
	if err != nil {
		return err
	}

	if host, _, err := net.SplitHostPort(*addr); err == nil && !isLoopback(host) {
		// TODO(security): consider refusing to start instead of warning.
		log.Warn("listening on a non-loopback address: the API has no authentication, so anyone who can reach it can run agents on this machine", "addr", *addr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("uniharness listening", "addr", *addr, "agent", agent.Name(), "tls", useTLS, "workdir", mgr.WorkDir(), "version", server.Version)

	if *disallowUI {
		return serveGRPC(ctx, *addr, api.GRPCServer(), mgr, log)
	}
	log.Info("web UI", "url", uiURL(*addr, useTLS))
	return serveMuxed(ctx, *addr, *tlsCert, *tlsKey, api, mgr, log)
}

func serveGRPC(ctx context.Context, addr string, gs *grpc.Server, mgr *session.Manager, log *slog.Logger) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		errc <- gs.Serve(lis)
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		log.Info("shutting down")
		mgr.Shutdown()
		done := make(chan struct{})
		go func() {
			defer close(done)
			gs.GracefulStop()
		}()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			gs.Stop()
		}
		return nil
	}
}

func serveMuxed(ctx context.Context, addr, tlsCert, tlsKey string, handler http.Handler, mgr *session.Manager, log *slog.Logger) error {
	useTLS := tlsCert != "" || tlsKey != ""
	protos := new(http.Protocols)
	protos.SetHTTP1(true)
	if useTLS {
		protos.SetHTTP2(true)
	} else {
		protos.SetUnencryptedHTTP2(true)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         protos,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// ReadTimeout and WriteTimeout stay unset for long-lived gRPC and SSE streams.
		MaxHeaderBytes: 64 << 10,
	}
	errc := make(chan error, 1)
	go func() {
		if useTLS {
			errc <- srv.ListenAndServeTLS(tlsCert, tlsKey)
		} else {
			errc <- srv.ListenAndServe()
		}
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		mgr.Shutdown()
		shCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shCtx); err != nil {
			_ = srv.Close()
		}
	}
	return nil
}

// selectAgent picks the harness named by -agent.
func selectAgent(name string, all ...harness.Harness) (harness.Harness, error) {
	var names []string
	for _, h := range all {
		if h.Name() == name {
			return h, nil
		}
		names = append(names, h.Name())
	}
	return nil, fmt.Errorf("-agent: unknown agent %q (want one of %s)", name, strings.Join(names, ", "))
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// uiURL returns the address of the web UI for a listen address. A missing or
// unspecified host (":7777", "0.0.0.0:7777") is shown as 127.0.0.1.
func uiURL(addr string, useTLS bool) string {
	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr + "/ui"
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + "/ui"
}
