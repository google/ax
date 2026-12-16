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

package main

import (
	"context"
	"crypto/tls"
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
)

func runUniharness(args []string) error {
	fs := flag.NewFlagSet("uniharness", flag.ExitOnError)
	var (
		addr             = fs.String("addr", "127.0.0.1:7777", "listen address; the API has no authentication, so keep it on loopback")
		agentName        = fs.String("agent", "agy", "default agent for Interactions API requests: agy, claude or codex")
		allowBypass      = fs.Bool("allow-bypass", false, "run agents in bypass permission mode (tools execute without approval; intended for isolated sandboxes)")
		agentIdleTimeout = fs.Duration("agent-idle-timeout", 10*time.Minute, "stop a session's agent process after it has been idle this long (it restarts on the next input)")
		runTimeout       = fs.Duration("run-timeout", 30*time.Minute, "maximum time an agent may spend on one interaction")
		configDir        = fs.String("config-dir", "", `directory where uniharness keeps its files, such as sessions and interactions (default "~/.uniharness"; "none" keeps everything in memory)`)
		tlsCert          = fs.String("tls-cert", "", "TLS certificate file")
		tlsKey           = fs.String("tls-key", "", "TLS key file")
		workDir          = fs.String("workdir", "", "directory the agent works in (default: current directory)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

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
	var sessionsDir, interactionsDir string // empty keeps state in memory
	if *configDir != "none" {
		sessionsDir = filepath.Join(*configDir, "sessions")
		interactionsDir = filepath.Join(*configDir, "interactions")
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

	pm := harness.PermissionAcceptEdits
	if *allowBypass {
		pm = harness.PermissionBypass
	}
	api, err := server.New(mgr, server.Config{
		Agent:           agent.Name(),
		PermissionMode:  pm,
		InteractionsDir: interactionsDir,
		Logger:          log,
	})
	if err != nil {
		return err
	}

	if host, _, err := net.SplitHostPort(*addr); err == nil && !isLoopback(host) {
		// TODO(security): consider refusing to start instead of warning.
		log.Warn("listening on a non-loopback address: the API has no authentication, so anyone who can reach it can run agents on this machine", "addr", *addr)
	}

	useTLS := *tlsCert != "" || *tlsKey != ""
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("uniharness listening", "addr", *addr, "agent", agent.Name(), "permission_mode", pm, "tls", useTLS, "workdir", mgr.WorkDir(), "version", server.Version)

	return serveHTTP(ctx, *addr, api.Handler(), *tlsCert, *tlsKey, mgr, log)
}

func serveHTTP(ctx context.Context, addr string, handler http.Handler, tlsCert, tlsKey string, mgr *session.Manager, log *slog.Logger) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	hs := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	useTLS := tlsCert != "" || tlsKey != ""
	if useTLS {
		hs.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		hs.Protocols = new(http.Protocols)
		hs.Protocols.SetHTTP1(true)
		hs.Protocols.SetUnencryptedHTTP2(true)
	}

	errc := make(chan error, 1)
	go func() {
		if useTLS {
			errc <- hs.ServeTLS(lis, tlsCert, tlsKey)
		} else {
			errc <- hs.Serve(lis)
		}
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Info("shutting down")
		mgr.Shutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			_ = hs.Close()
		}
		return nil
	}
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
