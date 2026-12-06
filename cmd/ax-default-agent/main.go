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

// Command ax-default-agent runs AX's built-in default agent inside a Task
// sandbox, serving AgentService over gRPC (h2c) on loopback so ax-runner can
// proxy requests from atenet-router to it.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/ax/internal/defaultagent"
	"github.com/google/ax/internal/metadata"
	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
)

type staticResolver struct {
	agent *defaultagent.Agent
}

func (r staticResolver) ResolveAgent(context.Context, string, string) (*defaultagent.Agent, error) {
	return r.agent, nil
}

func main() {
	var addr string
	flag.StringVar(&addr, "addr", "", "listen address (default: $AX_AGENT_ADDR or "+metadata.DefaultAgentServiceAddr+")")
	flag.Parse()

	addr = cmp.Or(addr, os.Getenv("AX_AGENT_ADDR"), metadata.DefaultAgentServiceAddr)
	modelName := cmp.Or(os.Getenv("AX_MODEL"), model.DefaultModel)
	// When an egress Gateway replaces x-goog-api-key, Substrate only replaces a
	// header that is already present on the request, so fall back to a
	// placeholder when GEMINI_API_KEY is unset.
	apiKey := cmp.Or(os.Getenv("GEMINI_API_KEY"), "ax-gateway-injected")
	systemInstruction := os.Getenv("AX_SYSTEM_INSTRUCTION")

	var genConfig map[string]any
	if raw := os.Getenv("AX_GENERATION_CONFIG"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &genConfig); err != nil {
			slog.Error("invalid AX_GENERATION_CONFIG JSON", "error", err)
			os.Exit(1)
		}
	}

	resolver := staticResolver{
		agent: &defaultagent.Agent{
			Model:             modelName,
			APIKey:            apiKey,
			SystemInstruction: systemInstruction,
			GenerationConfig:  genConfig,
		},
	}

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("listening", "addr", addr, "error", err)
		os.Exit(1)
	}

	grpcServer := grpc.NewServer()
	agentSrv := defaultagent.NewServer(resolver, memory.NewStore())
	v1alpha1.RegisterAgentServiceServer(grpcServer, agentSrv)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		slog.Info("shutting down ax-default-agent")
		grpcServer.GracefulStop()
	}()

	slog.Info("ax-default-agent listening", "addr", lis.Addr().String(), "model", modelName)
	if err := grpcServer.Serve(lis); err != nil {
		slog.Error("serving gRPC", "error", err)
		os.Exit(1)
	}
}
