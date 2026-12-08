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
	"log/slog"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *Server) GetGateway(ctx context.Context, req *v1alpha1.GetGatewayRequest) (*v1alpha1.Gateway, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	atespace := atespaceOrDefault(req.Atespace)
	gw, err := s.store.GetGateway(ctx, atespace, req.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "gateway %q not found in atespace %q", req.Name, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting gateway: %v", err)
	}
	return gw, nil
}

func (s *Server) ListGateways(ctx context.Context, req *v1alpha1.ListGatewaysRequest) (*v1alpha1.ListGatewaysResponse, error) {
	if errs := apivalidation.ValidateListGatewaysRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	atespace := req.GetAtespace()
	offset, size, err := pageStart(atespace, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	gateways, err := s.store.ListGateways(ctx, atespace)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "listing gateways: %v", err)
	}
	// The store returns every gateway; the page starts at offset.
	gateways, next := pageOf(gateways[min(offset, int64(len(gateways))):], atespace, offset, size)
	return &v1alpha1.ListGatewaysResponse{Gateways: gateways, NextPageToken: next}, nil
}

func (s *Server) CreateGateway(ctx context.Context, req *v1alpha1.CreateGatewayRequest) (*v1alpha1.Gateway, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "gateway required")
	}
	// Validate the request, including the object within it.
	if errs := apivalidation.ValidateCreateGatewayRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	return s.saveGateway(ctx, req.Gateway, true)
}

func (s *Server) UpdateGateway(ctx context.Context, req *v1alpha1.UpdateGatewayRequest) (*v1alpha1.Gateway, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "gateway required")
	}
	// Validate the request, including the object within it.
	if errs := apivalidation.ValidateUpdateGatewayRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}
	return s.saveGateway(ctx, req.Gateway, false)
}

// saveGateway saves gw. The gateway must be new when create is set, and must
// exist otherwise.
func (s *Server) saveGateway(ctx context.Context, gw *v1alpha1.Gateway, create bool) (*v1alpha1.Gateway, error) {
	atespace := atespaceOrDefault(gw.Metadata.Atespace)
	gwName := gw.Metadata.Name

	// Acquire exclusive lock for this gateway
	unlock, err := s.locker.Lock(ctx, "gateway", atespace, gwName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking gateway %s/%s: %v", atespace, gwName, err)
	}
	defer unlock()

	existing, err := s.store.GetGateway(ctx, atespace, gwName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.Internal, "getting gateway: %v", err)
	}
	exists := err == nil
	if create && exists {
		return nil, status.Errorf(codes.AlreadyExists, "gateway %q already exists in atespace %q", gwName, atespace)
	}
	if !create && !exists {
		return nil, status.Errorf(codes.NotFound, "gateway %q not found in atespace %q", gwName, atespace)
	}
	gw.Metadata = defaultMetadata(gw.Metadata, existing.GetMetadata())

	if !create {
		if err := s.fanOutGatewayEgress(ctx, atespace, gwName, gw); err != nil {
			return nil, err
		}
	}

	if err := s.store.SaveGateway(ctx, gw); err != nil {
		return nil, status.Errorf(codes.Internal, "saving gateway: %v", err)
	}
	return gw, nil
}

// fanOutGatewayEgress propagates updated Gateway egress rules live to every
// bound task's Substrate actor via UpdateActorEgressPolicy. Actors removed
// outside AX are skipped with a warning so orphaned records do not block
// policy updates or revocations for live tasks.
func (s *Server) fanOutGatewayEgress(ctx context.Context, atespace, gwName string, gw *v1alpha1.Gateway) error {
	taskNames, err := s.listTaskNamesByGateway(ctx, atespace, gwName)
	if err != nil {
		return err
	}
	rules := gw.GetSpec().GetEgress()
	for _, taskName := range taskNames {
		if err := s.substrate.UpdateActorEgressPolicy(ctx, atespace, taskName, rules); err != nil {
			switch status.Code(err) {
			case codes.NotFound, codes.FailedPrecondition:
				slog.Warn("skipping gateway egress update for task with missing actor",
					"atespace", atespace, "gateway", gwName, "task", taskName, "error", err)
				continue
			case codes.InvalidArgument:
				return status.Errorf(codes.InvalidArgument, "updating egress policy for task %q: %v", taskName, err)
			default:
				return substrateError(err, "updating egress policy for task "+taskName)
			}
		}
	}
	return nil
}

func (s *Server) DeleteGateway(ctx context.Context, req *v1alpha1.DeleteGatewayRequest) (*emptypb.Empty, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	atespace := atespaceOrDefault(req.Atespace)
	gwName := req.Name

	// Acquire exclusive lock for this gateway
	unlock, err := s.locker.Lock(ctx, "gateway", atespace, gwName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking gateway %s/%s: %v", atespace, gwName, err)
	}
	defer unlock()

	if _, err := s.store.GetGateway(ctx, atespace, gwName); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "gateway %q not found in atespace %q", gwName, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting gateway: %v", err)
	}
	task, err := s.findTaskByGateway(ctx, atespace, gwName)
	if err != nil {
		return nil, err
	}
	if task != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "gateway %q in atespace %q is still bound by task %q", gwName, atespace, task)
	}
	if err := s.store.DeleteGateway(ctx, atespace, gwName); err != nil {
		return nil, status.Errorf(codes.Internal, "deleting gateway: %v", err)
	}
	return &emptypb.Empty{}, nil
}
