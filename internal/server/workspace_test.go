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

package server_test

import (
	"testing"

	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/internal/substrate/substratetest"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newWorkspaceTestServer(t *testing.T) *server.Server {
	t.Helper()
	sub := substratetest.NewServer(t)
	return server.NewServer(memory.NewStore(), newTestTaskManager(sub))
}

func TestCreateWorkspace_Immutability(t *testing.T) {
	srv := newWorkspaceTestServer(t)
	ctx := t.Context()

	wsSpec := &v1alpha1.WorkspaceSpec{
		Setup: &v1alpha1.WorkspaceSetup{
			Commands: []string{"echo setup"},
		},
	}
	created, err := srv.CreateWorkspace(ctx, &v1alpha1.CreateWorkspaceRequest{
		Workspace: &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "imm-ws"},
			Spec:     wsSpec,
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace() failed: %v", err)
	}

	again, err := srv.CreateWorkspace(ctx, &v1alpha1.CreateWorkspaceRequest{
		Workspace: &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "imm-ws"},
			Spec:     wsSpec,
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace(idempotent) failed: %v", err)
	}
	if !again.GetMetadata().GetCreateTime().AsTime().Equal(created.GetMetadata().GetCreateTime().AsTime()) {
		t.Errorf("CreateTime = %v, want %v", again.GetMetadata().GetCreateTime(), created.GetMetadata().GetCreateTime())
	}

	_, err = srv.CreateWorkspace(ctx, &v1alpha1.CreateWorkspaceRequest{
		Workspace: &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "imm-ws"},
			Spec: &v1alpha1.WorkspaceSpec{
				Setup: &v1alpha1.WorkspaceSetup{Commands: []string{"echo mutated"}},
			},
		},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CreateWorkspace(mutated) = %v, want FailedPrecondition", err)
	}
}
