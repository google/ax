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
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestServer_UpdateGateway_FansOutToBoundTasks(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))

	gwReq := func(hostnames ...string) *v1alpha1.Gateway {
		var rules []*ateapipb.EgressRule
		if len(hostnames) > 0 {
			rules = append(rules, &ateapipb.EgressRule{
				Https: &ateapipb.HttpsRule{Hostnames: hostnames},
			})
		}
		return &v1alpha1.Gateway{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "default", Name: "gw"},
			Spec:     &v1alpha1.GatewaySpec{Egress: rules},
		}
	}

	if _, err := srv.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{Gateway: gwReq("a.example.com")}); err != nil {
		t.Fatalf("CreateGateway: %v", err)
	}
	for _, name := range []string{"t1", "t2"} {
		if _, err := srv.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{
			Metadata: &v1alpha1.ObjectMeta{Name: name},
			Spec: &v1alpha1.TaskSpec{
				Profile: &v1alpha1.Profile{Image: "alpine"},
				Gateway: &v1alpha1.GatewayRef{Name: "gw"},
			},
		}}); err != nil {
			t.Fatalf("CreateTask(%s): %v", name, err)
		}
	}
	if _, err := srv.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: "t-unbound"},
		Spec:     &v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{Image: "alpine"}},
	}}); err != nil {
		t.Fatalf("CreateTask(t-unbound): %v", err)
	}

	// 1. Live update propagates to both bound tasks' Substrate actors.
	if _, err := srv.UpdateGateway(ctx, &v1alpha1.UpdateGatewayRequest{Gateway: gwReq("b.example.com")}); err != nil {
		t.Fatalf("UpdateGateway(b.example.com): %v", err)
	}
	for _, name := range []string{"t1", "t2"} {
		pol, ok := sub.EgressPolicy("default", name)
		if !ok {
			t.Fatalf("missing egress policy for %s", name)
		}
		if got := pol.GetRules()[0].GetHttps().GetHostnames()[0]; got != "b.example.com" {
			t.Errorf("%s rule hostname = %q, want b.example.com", name, got)
		}
		if got := pol.GetMetadata().GetVersion(); got != 2 {
			t.Errorf("%s policy version = %d, want 2", name, got)
		}
	}
	if _, ok := sub.EgressPolicy("default", "t-unbound"); ok {
		t.Error("unbound task unexpectedly received an egress policy")
	}

	// 2. Emergency revocation (empty egress list) propagates live.
	if _, err := srv.UpdateGateway(ctx, &v1alpha1.UpdateGatewayRequest{Gateway: gwReq()}); err != nil {
		t.Fatalf("UpdateGateway(empty): %v", err)
	}
	for _, name := range []string{"t1", "t2"} {
		pol, ok := sub.EgressPolicy("default", name)
		if !ok || len(pol.GetRules()) != 0 {
			t.Errorf("%s rules after revocation = %v (ok=%v), want empty", name, pol.GetRules(), ok)
		}
	}

	// 3. An actor deleted outside AX does not block updates for remaining live tasks.
	if err := sub.Client().DeleteActor(ctx, "default", "t2"); err != nil {
		t.Fatalf("DeleteActor(t2): %v", err)
	}
	if _, err := srv.UpdateGateway(ctx, &v1alpha1.UpdateGatewayRequest{Gateway: gwReq("c.example.com")}); err != nil {
		t.Fatalf("UpdateGateway with orphaned actor: %v", err)
	}
	if pol, _ := sub.EgressPolicy("default", "t1"); pol.GetRules()[0].GetHttps().GetHostnames()[0] != "c.example.com" {
		t.Errorf("t1 rule after update = %v, want c.example.com", pol.GetRules())
	}

	// 4. Substrate InvalidArgument rejects the update without overwriting stored Gateway.
	sub.SetErrors(substratetest.Errors{UpdateEgressPolicy: status.Error(codes.InvalidArgument, "rejected rule")})
	if _, err := srv.UpdateGateway(ctx, &v1alpha1.UpdateGatewayRequest{Gateway: gwReq("bad.example.com")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateGateway with rejected rule = %v, want InvalidArgument", err)
	}
	stored, err := srv.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Name: "gw"})
	if err != nil {
		t.Fatalf("GetGateway: %v", err)
	}
	if got := stored.GetSpec().GetEgress()[0].GetHttps().GetHostnames()[0]; got != "c.example.com" {
		t.Errorf("stored gateway after rejected update = %q, want c.example.com", got)
	}
}
