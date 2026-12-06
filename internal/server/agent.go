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
	"context"
	"errors"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *Server) GetAgent(ctx context.Context, req *v1alpha1.GetAgentRequest) (*v1alpha1.Agent, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	atespace := atespaceOrDefault(req.Atespace)
	agent, err := s.store.GetAgent(ctx, atespace, req.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "agent %q not found in atespace %q", req.Name, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting agent: %v", err)
	}
	return agent, nil
}

func (s *Server) ListAgents(ctx context.Context, req *v1alpha1.ListAgentsRequest) (*v1alpha1.ListAgentsResponse, error) {
	atespace := req.GetAtespace()
	offset, size, err := pageStart(atespace, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	agents, err := s.store.ListAgents(ctx, atespace)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "listing agents: %v", err)
	}
	// The store returns every agent; the page starts at offset.
	agents, next := pageOf(agents[min(offset, int64(len(agents))):], atespace, offset, size)
	return &v1alpha1.ListAgentsResponse{Agents: agents, NextPageToken: next}, nil
}

func (s *Server) CreateAgent(ctx context.Context, req *v1alpha1.CreateAgentRequest) (*v1alpha1.Agent, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "agent required")
	}
	// Validate the request, including the object within it.
	if errs := apivalidation.ValidateCreateAgentRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	return s.saveAgent(ctx, req.Agent, true)
}

func (s *Server) UpdateAgent(ctx context.Context, req *v1alpha1.UpdateAgentRequest) (*v1alpha1.Agent, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "agent required")
	}
	// Validate the request, including the object within it.
	if errs := apivalidation.ValidateUpdateAgentRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	return s.saveAgent(ctx, req.Agent, false)
}

// saveAgent saves agent. The agent must be new when create is set, and must
// exist otherwise.
func (s *Server) saveAgent(ctx context.Context, agent *v1alpha1.Agent, create bool) (*v1alpha1.Agent, error) {
	atespace := atespaceOrDefault(agent.Metadata.Atespace)
	agentName := agent.Metadata.Name

	// Acquire exclusive lock for this agent
	unlock, err := s.locker.Lock(ctx, "agent", atespace, agentName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking agent %s/%s: %v", atespace, agentName, err)
	}
	defer unlock()

	existing, err := s.store.GetAgent(ctx, atespace, agentName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.Internal, "getting agent: %v", err)
	}
	exists := err == nil
	if create && exists {
		return nil, status.Errorf(codes.AlreadyExists, "agent %q already exists in atespace %q", agentName, atespace)
	}
	if !create && !exists {
		return nil, status.Errorf(codes.NotFound, "agent %q not found in atespace %q", agentName, atespace)
	}
	agent.Metadata = defaultMetadata(agent.Metadata, existing.GetMetadata())
	if agent.Spec.Protocol == "" {
		agent.Spec.Protocol = v1alpha1.DefaultAgentProtocol
	}

	if err := s.store.SaveAgent(ctx, agent); err != nil {
		return nil, status.Errorf(codes.Internal, "saving agent: %v", err)
	}
	return agent, nil
}

func (s *Server) DeleteAgent(ctx context.Context, req *v1alpha1.DeleteAgentRequest) (*emptypb.Empty, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	atespace := atespaceOrDefault(req.Atespace)
	agentName := req.Name

	// Acquire exclusive lock for this agent
	unlock, err := s.locker.Lock(ctx, "agent", atespace, agentName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking agent %s/%s: %v", atespace, agentName, err)
	}
	defer unlock()

	if _, err := s.store.GetAgent(ctx, atespace, agentName); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "agent %q not found in atespace %q", agentName, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting agent: %v", err)
	}
	if s.onDeleteAgent != nil {
		if err := s.onDeleteAgent(ctx, atespace, agentName); err != nil {
			return nil, status.Errorf(codes.Internal, "cleaning up agent %s/%s sessions: %v", atespace, agentName, err)
		}
	}
	if err := s.store.DeleteAgent(ctx, atespace, agentName); err != nil {
		return nil, status.Errorf(codes.Internal, "deleting agent: %v", err)
	}
	return &emptypb.Empty{}, nil
}
