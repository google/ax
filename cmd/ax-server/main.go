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
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/defaultagent"
	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/store/postgres"
	"github.com/google/ax/internal/substrate"
	"github.com/google/ax/internal/telemetry"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc"
)

func main() {
	var (
		listenAddr           string
		metricsAddr          string
		storeURL             string
		substrateEndpoint    string
		substrateAuthority   string
		substrateTokenFile   string
		substrateCAFile      string
		substrateInsecureTLS bool
		substratePlaintext   bool
		routerURL            string
		runnerVolumeImage    string
		uniharnessImage      string
		uniharnessAgent      string
		uniharnessGateway    string
		sessionIdleTimeout   time.Duration
	)

	flag.StringVar(&listenAddr, "addr", ":8080", "HTTP listen address")
	flag.StringVar(&metricsAddr, "metrics-addr", ":9090", "Listen address for Prometheus /metrics; empty disables it")
	flag.StringVar(&storeURL, "store", "postgres://ax@localhost:5432/ax?sslmode=disable", "PostgreSQL connection URL (env: AX_STORE). libpq variables such as PGPASSWORD fill in what it leaves out")
	flag.StringVar(&substrateEndpoint, "substrate-endpoint", "api.ate-system.svc.cluster.local:443", "Agent Substrate Control API endpoint")
	flag.StringVar(&substrateAuthority, "substrate-authority", "api.ate-system.svc", "Authority / TLS ServerName for Substrate endpoint")
	flag.StringVar(&substrateTokenFile, "substrate-token-file", "", "Path to bearer token file for Substrate auth")
	flag.StringVar(&substrateCAFile, "substrate-ca-file", "", "Path to CA PEM file for Substrate TLS")
	flag.BoolVar(&substrateInsecureTLS, "substrate-insecure-tls", false, "Skip Substrate TLS verification")
	flag.BoolVar(&substratePlaintext, "substrate-plaintext", false, "Use insecure plaintext gRPC connection to Substrate")
	flag.StringVar(&routerURL, "router-url", "https://atenet-router.ate-system.svc.cluster.local:443", "Agent Substrate router (atenet-router) base URL, no trailing slash")
	flag.StringVar(&runnerVolumeImage, "runner-volume-image", "", "Digest-pinned runner volume image (Dockerfile.runner-volume) to mount read-only into task containers and run the runner from (env: AX_RUNNER_VOLUME_IMAGE)")
	flag.StringVar(&uniharnessImage, "uniharness-image", "", "Digest-pinned uniharness image (Dockerfile.uniharness) to run AgentService sessions in Tasks (env: AX_UNIHARNESS_IMAGE)")
	flag.StringVar(&uniharnessAgent, "uniharness-agent", "", "Default CLI agent uniharness runs in session Tasks (agy, claude, or codex; env: AX_UNIHARNESS_AGENT)")
	flag.StringVar(&uniharnessGateway, "uniharness-gateway", "", "Optional Gateway name bound to uniharness session Tasks (env: AX_UNIHARNESS_GATEWAY)")
	flag.DurationVar(&sessionIdleTimeout, "session-idle-timeout", time.Minute, "Idle duration before an AgentService session Task is suspended")
	flag.Parse()

	if envAddr := os.Getenv("ADDR"); envAddr != "" {
		listenAddr = envAddr
	}
	// TODO: Reject or warn on passwords embedded in the store URL. They end up
	// in process args and pod specs; credentials should come from PGPASSWORD,
	// a password file, or a Secret instead.
	if envStore := os.Getenv("AX_STORE"); envStore != "" {
		storeURL = envStore
	}
	if envImage := os.Getenv("AX_RUNNER_VOLUME_IMAGE"); envImage != "" {
		runnerVolumeImage = envImage
	}
	if envImage := os.Getenv("AX_UNIHARNESS_IMAGE"); envImage != "" {
		uniharnessImage = envImage
	}
	if envAgent := os.Getenv("AX_UNIHARNESS_AGENT"); envAgent != "" {
		uniharnessAgent = envAgent
	}
	if envGw := os.Getenv("AX_UNIHARNESS_GATEWAY"); envGw != "" {
		uniharnessGateway = envGw
	}

	logger := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	slog.SetDefault(logger)

	if err := validateRunnerVolumeImage(runnerVolumeImage); err != nil {
		slog.Error("invalid runner volume image", "error", err)
		os.Exit(1)
	}
	if uniharnessImage != "" {
		if err := validateRunnerVolumeImage(uniharnessImage); err != nil {
			slog.Error("invalid uniharness image", "error", err)
			os.Exit(1)
		}
	}
	if err := validateRouterURL(routerURL); err != nil {
		slog.Error("invalid router URL", "error", err)
		os.Exit(1)
	}

	tel, err := telemetry.Init(context.Background(), "ax-server")
	if err != nil {
		slog.Error("initializing telemetry", "error", err)
		os.Exit(1)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			slog.Warn("flushing telemetry", "error", err)
		}
	}()

	slog.Info("starting ax-server",
		"listenAddr", listenAddr,
		"metricsAddr", metricsAddr,
		"store", describeStore(storeURL),
		"substrateEndpoint", substrateEndpoint,
		"runnerVolumeImage", runnerVolumeImage,
	)

	openCtx, openCancel := context.WithTimeout(context.Background(), time.Minute)
	backend, err := postgres.Open(openCtx, storeURL, postgres.Options{})
	openCancel()
	if err != nil {
		slog.Error("opening store", "store", describeStore(storeURL), "error", err)
		os.Exit(1)
	}
	defer backend.Close()

	subClient, err := substrate.NewClientWithOptions(substrate.ClientOptions{
		Target:      substrateEndpoint,
		Authority:   substrateAuthority,
		TokenFile:   substrateTokenFile,
		CAFile:      substrateCAFile,
		InsecureTLS: substrateInsecureTLS,
		Plaintext:   substratePlaintext,
	}, grpc.WithStatsHandler(telemetry.ClientStatsHandler()))
	if err != nil {
		slog.Error("initializing substrate client", "error", err)
		os.Exit(1)
	}
	defer subClient.Close()

	manager := controller.NewTaskManager(subClient)
	manager.RunnerVolumeImage = runnerVolumeImage
	manager.RouterURL = routerURL
	manager.GatewayStore = backend
	workspaces := controller.NewWorkspaceManager(subClient, controller.WorkspaceManagerOptions{
		Locker:      backend,
		Store:       backend,
		SetupRunner: controller.NewHTTPSetupRunner(routerURL),
		RunnerImage: runnerVolumeImage,
	})
	manager.WorkspaceManager = workspaces
	srv := server.NewServer(backend, manager, server.Options{
		Locker:           backend,
		WorkspaceManager: workspaces,
	})
	if uniharnessImage != "" {
		agents := defaultagent.NewUniharnessServer(backend, srv, defaultagent.UniharnessOptions{
			Image:              uniharnessImage,
			Agent:              uniharnessAgent,
			Gateway:            uniharnessGateway,
			RouterURL:          routerURL,
			RouterTLS:          controller.RouterTLSConfig(),
			IdleSuspendTimeout: sessionIdleTimeout,
		})
		defer agents.Close()
		v1alpha1.RegisterAgentServiceServer(srv.GRPCServer(), agents)
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), time.Minute)
		if err := agents.Recover(recoverCtx); err != nil {
			slog.Warn("recovering uniharness sessions", "error", err)
		}
		recoverCancel()
	} else {
		agents, err := defaultagent.NewServer(backend)
		if err != nil {
			slog.Error("initializing default agent", "error", err)
			os.Exit(1)
		}
		v1alpha1.RegisterAgentServiceServer(srv.GRPCServer(), agents)
	}

	httpServer := &http.Server{
		Addr:    listenAddr,
		Handler: srv.Handler(),
	}
	httpServer.Protocols = new(http.Protocols)
	httpServer.Protocols.SetHTTP1(true)
	httpServer.Protocols.SetUnencryptedHTTP2(true)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go func() {
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("HTTP server failed", "error", err)
			os.Exit(1)
		}
	}()

	// Metrics get their own listener so the probe and API port stays as it is.
	var metricsServer *http.Server
	if metricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", tel.MetricsHandler())
		metricsServer = &http.Server{Addr: metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("metrics server failed", "error", err)
				os.Exit(1)
			}
		}()
	}

	<-ctx.Done()
	slog.Info("shutting down ax-server")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)
	if metricsServer != nil {
		_ = metricsServer.Shutdown(shutdownCtx)
	}
}

// validateRunnerVolumeImage checks that the runner volume image is pinned by
// digest, which Substrate requires of image volumes, so it cannot be empty.
// Failing at startup beats failing every task's template creation later.
func validateRunnerVolumeImage(image string) error {
	if _, err := name.NewDigest(image); err != nil {
		return fmt.Errorf("%q must be pinned by digest (name@sha256:...): %w", image, err)
	}
	return nil
}

// validateRouterURL checks that the router URL is an http:// or https:// URL,
// so it cannot be empty. ax-server reaches every actor through the router, so
// a URL that cannot work is rejected at startup.
func validateRouterURL(routerURL string) error {
	if !strings.HasPrefix(routerURL, "http://") && !strings.HasPrefix(routerURL, "https://") {
		return fmt.Errorf("%q must be an http:// or https:// URL", routerURL)
	}
	return nil
}

// describeStore summarizes a store connection string for logs. It parses the
// string the way the store does, so URLs, query parameters and keyword/value
// DSNs are all handled, and reports only the user, host, port and database.
// Passwords and other connection parameters are never included.
func describeStore(connString string) string {
	cfg, err := pgconn.ParseConfig(connString)
	if err != nil {
		return "<unparseable>"
	}
	return fmt.Sprintf("%s@%s/%s", cfg.User, net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))), cfg.Database)
}
