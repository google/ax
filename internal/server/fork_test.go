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
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/internal/substrate/substratetest"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const forkTestImage = "us-docker.pkg.dev/proj/img@sha256:1234567890abcdef"

func setupForkSource(t *testing.T, ctx context.Context, srv *server.Server, name string) *v1alpha1.Task {
	t.Helper()
	if _, err := srv.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{
		Gateway: &v1alpha1.Gateway{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindGateway,
			Metadata:   &v1alpha1.ObjectMeta{Name: "gw-src"},
			Spec: &v1alpha1.GatewaySpec{
				Egress: []*ateapipb.EgressRule{{
					Https: &ateapipb.HttpsRule{Hostnames: []string{"example.com"}},
				}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateGateway(gw-src): %v", err)
	}
	if _, err := srv.CreateWorkspace(ctx, &v1alpha1.CreateWorkspaceRequest{
		Workspace: &v1alpha1.Workspace{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindWorkspace,
			Metadata:   &v1alpha1.ObjectMeta{Name: "ws-src"},
			Spec:       &v1alpha1.WorkspaceSpec{Profile: &v1alpha1.Profile{Image: forkTestImage}},
		},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	cfg, err := structpb.NewStruct(map[string]any{"secretKey": "src-only"})
	if err != nil {
		t.Fatal(err)
	}
	src, err := srv.CreateTask(ctx, &v1alpha1.CreateTaskRequest{
		Task: &v1alpha1.Task{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindTask,
			Metadata:   &v1alpha1.ObjectMeta{Name: name},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-src", Path: "/app"},
				Gateway:   &v1alpha1.GatewayRef{Name: "gw-src"},
				Env:       []*v1alpha1.EnvVar{{Name: "SRC_ENV", Value: "1"}},
				Config:    cfg,
				Goal:      &v1alpha1.Goal{Text: "original goal"},
				Debug:     true,
				SessionId: "sess-src",
				Commands:  []string{"echo", "hi"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateTask(%s): %v", name, err)
	}
	return src
}

func runAndSuspend(t *testing.T, ctx context.Context, srv *server.Server, name string) {
	t.Helper()
	if _, err := srv.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Name: name}); err != nil {
		t.Fatalf("ResumeTask(%s): %v", name, err)
	}
	if _, err := srv.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{Name: name}); err != nil {
		t.Fatalf("SuspendTask(%s): %v", name, err)
	}
}

func TestForkTask_LifecycleAndIsolation(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	src := setupForkSource(t, ctx, srv, "src")

	// Never-run task has no snapshot yet -> FailedPrecondition.
	_, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"go", "test"}},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("fork never-run task: got %v, want FailedPrecondition", err)
	}

	// Running task -> FailedPrecondition.
	if _, err := srv.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Name: "src"}); err != nil {
		t.Fatalf("ResumeTask: %v", err)
	}
	_, err = srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"go", "test"}},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("fork running task: got %v, want FailedPrecondition", err)
	}

	// Suspend once -> generation 1 snapshot.
	if _, err := srv.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{Name: "src"}); err != nil {
		t.Fatalf("SuspendTask: %v", err)
	}

	f1, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"go", "test"}},
	})
	if err != nil {
		t.Fatalf("ForkTask(f1): %v", err)
	}

	wantTag := controller.ForkTagName(src.GetMetadata().GetUid(), 1)
	if !strings.HasPrefix(wantTag, "ax-fsnap-") || !strings.HasSuffix(wantTag, "-g1") {
		t.Fatalf("unexpected ForkTagName: %q", wantTag)
	}
	if f1.GetStatus().GetState() != v1alpha1.TaskState_TASK_STATE_SUSPENDED {
		t.Errorf("state = %v, want SUSPENDED", f1.GetStatus().GetState())
	}
	if f1.GetStatus().GetSourceTaskUid() != src.GetMetadata().GetUid() {
		t.Errorf("source_task_uid = %q, want %q", f1.GetStatus().GetSourceTaskUid(), src.GetMetadata().GetUid())
	}
	if f1.GetStatus().GetAteTemplate().GetName() != src.GetStatus().GetAteTemplate().GetName() {
		t.Errorf("ate_template = %q, want %q", f1.GetStatus().GetAteTemplate().GetName(), src.GetStatus().GetAteTemplate().GetName())
	}
	if f1.GetSpec().GetProfile().GetImage() != forkTestImage {
		t.Errorf("profile.image = %q, want %q", f1.GetSpec().GetProfile().GetImage(), forkTestImage)
	}
	if f1.GetSpec().WorkspacePath() != "/app" {
		t.Errorf("workspace path = %q, want /app", f1.GetSpec().WorkspacePath())
	}
	if f1.GetSpec().GetWorkspace().GetName() != "ws-src" {
		t.Errorf("workspace name = %q, want inherited ws-src", f1.GetSpec().GetWorkspace().GetName())
	}
	if f1.GetSpec().GetGoal().GetText() != "original goal" {
		t.Errorf("goal = %q, want inherited original goal", f1.GetSpec().GetGoal().GetText())
	}
	// Inherited by default when not overridden: gateway, env, config, debug, session_id.
	if f1.GetSpec().GetGateway().GetName() != "gw-src" {
		t.Errorf("gateway = %q, want inherited gw-src", f1.GetSpec().GetGateway().GetName())
	}
	if _, ok := sub.EgressPolicy("default", "f1"); !ok {
		t.Errorf("expected inherited egress policy on forked actor")
	}
	if env := f1.GetSpec().GetEnv(); len(env) != 1 || env[0].GetName() != "SRC_ENV" || env[0].GetValue() != "1" {
		t.Errorf("env = %v, want inherited SRC_ENV=1", env)
	}
	if got := f1.GetSpec().GetConfig().AsMap()["secretKey"]; got != "src-only" {
		t.Errorf("config.secretKey = %v, want inherited src-only", got)
	}
	if !f1.GetSpec().GetDebug() {
		t.Errorf("debug = false, want inherited true")
	}
	if f1.GetSpec().GetSessionId() != "sess-src" {
		t.Errorf("session_id = %q, want inherited sess-src", f1.GetSpec().GetSessionId())
	}
	if actor, ok := sub.Actor("default", "f1"); !ok || actor.GetSourceTag().GetName() != wantTag {
		t.Errorf("actor source tag = %v (ok=%v), want %q", actor.GetSourceTag(), ok, wantTag)
	}

	// Explicit overrides replace inherited config; unset commands are inherited.
	overrideCfg, err := structpb.NewStruct(map[string]any{"mode": "override"})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f2",
		Overrides: &v1alpha1.ForkOverrides{
			Config: overrideCfg,
		},
	})
	if err != nil {
		t.Fatalf("ForkTask(f2): %v", err)
	}
	if cmds := f2.GetSpec().GetCommands(); len(cmds) != 2 || cmds[0] != "echo" || cmds[1] != "hi" {
		t.Errorf("f2 commands = %v, want inherited [echo hi]", cmds)
	}
	if got := f2.GetSpec().GetConfig().AsMap(); len(got) != 1 || got["mode"] != "override" {
		t.Errorf("f2 config = %v, want {mode: override}", got)
	}

	// NoGateway clears the inherited gateway and Debug=false overrides inherited debug=true.
	f3, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f3",
		Overrides: &v1alpha1.ForkOverrides{
			Commands:  []string{"go", "test"},
			NoGateway: true,
			Debug:     proto.Bool(false),
		},
	})
	if err != nil {
		t.Fatalf("ForkTask(f3): %v", err)
	}
	if f3.GetSpec().GetGateway() != nil {
		t.Errorf("f3 gateway = %v, want nil with NoGateway=true", f3.GetSpec().GetGateway())
	}
	if _, ok := sub.EgressPolicy("default", "f3"); ok {
		t.Errorf("f3 should have no egress policy when NoGateway=true")
	}
	if f3.GetSpec().GetDebug() {
		t.Errorf("f3 debug = true, want false when overridden")
	}
}

func TestForkTask_NilOverrides(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	src := setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	forked, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f-nil-overrides",
	})
	if err != nil {
		t.Fatalf("ForkTask(nil overrides): %v", err)
	}
	if forked.GetStatus().GetSourceTaskUid() != src.GetMetadata().GetUid() {
		t.Errorf("source_task_uid = %q, want %q", forked.GetStatus().GetSourceTaskUid(), src.GetMetadata().GetUid())
	}
	if cmds := forked.GetSpec().GetCommands(); len(cmds) != 2 || cmds[0] != "echo" || cmds[1] != "hi" {
		t.Errorf("commands = %v, want inherited [echo hi]", cmds)
	}
	if forked.GetSpec().GetGateway().GetName() != "gw-src" {
		t.Errorf("gateway = %q, want inherited gw-src", forked.GetSpec().GetGateway().GetName())
	}
	if got := forked.GetSpec().GetConfig().AsMap()["secretKey"]; got != "src-only" {
		t.Errorf("config.secretKey = %v, want inherited src-only", got)
	}
	if !forked.GetSpec().GetDebug() {
		t.Errorf("debug = false, want inherited true")
	}
}

func TestForkTask_TagSharingAndRefCountedGC(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask(f1): %v", err)
	}
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f2",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask(f2): %v", err)
	}
	a1, ok := sub.Actor("default", "f1")
	if !ok {
		t.Fatalf("expected actor f1")
	}
	a2, ok := sub.Actor("default", "f2")
	if !ok {
		t.Fatalf("expected actor f2")
	}
	tag := a1.GetSourceTag().GetName()
	if a2.GetSourceTag().GetName() != tag {
		t.Fatalf("f2 tag = %q, want shared %q", a2.GetSourceTag().GetName(), tag)
	}
	if sub.CreateTagCalls() != 1 {
		t.Fatalf("CreateTagCalls = %d, want 1", sub.CreateTagCalls())
	}

	// Deleting f1 keeps the tag alive because f2 still references it.
	if _, err := srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Name: "f1"}); err != nil {
		t.Fatalf("DeleteTask(f1): %v", err)
	}
	if _, ok := sub.Tag("default", tag); !ok {
		t.Fatalf("tag %q deleted while f2 still references it", tag)
	}

	// New generation after resume+suspend produces a distinct tag.
	runAndSuspend(t, ctx, srv, "src")
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f3",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask(f3): %v", err)
	}
	a3, ok := sub.Actor("default", "f3")
	if !ok {
		t.Fatalf("expected actor f3")
	}
	tag2 := a3.GetSourceTag().GetName()
	if tag2 == tag {
		t.Fatalf("f3 reused old generation tag %q", tag)
	}

	// Deleting f2 deletes the gen-1 tag (ref-count hits 0), leaving gen-2 tag intact.
	if _, err := srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Name: "f2"}); err != nil {
		t.Fatalf("DeleteTask(f2): %v", err)
	}
	if _, ok := sub.Tag("default", tag); ok {
		t.Fatalf("tag %q not deleted after last reference was removed", tag)
	}
	if _, ok := sub.Tag("default", tag2); !ok {
		t.Fatalf("gen-2 tag deleted unexpectedly")
	}
}

func TestForkTask_StrandedPendingTagReplaced(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	src := setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	tagName := controller.ForkTagName(src.GetMetadata().GetUid(), 1)
	sub.SetTag(&ateapipb.Tag{
		Metadata: &ateapipb.ResourceMetadata{Atespace: "default", Name: tagName},
		Status: &ateapipb.TagStatus{
			Snapshot: &ateapipb.Snapshot{
				DurableSnapshot: &ateapipb.SnapshotStorage{
					State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING,
				},
			},
		},
	})

	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask: %v", err)
	}
	if sub.DeleteTagCalls() != 1 || sub.CreateTagCalls() != 1 {
		t.Fatalf("DeleteTagCalls=%d CreateTagCalls=%d, want 1 and 1", sub.DeleteTagCalls(), sub.CreateTagCalls())
	}
	tag, ok := sub.Tag("default", tagName)
	if !ok || tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() != ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		t.Fatalf("expected completed tag %q, got %v (ok=%v)", tagName, tag, ok)
	}
}

func TestForkTask_DeletingCompletedTagReplaced(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	src := setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	tagName := controller.ForkTagName(src.GetMetadata().GetUid(), 1)
	sub.SetTag(&ateapipb.Tag{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "default",
			Name:       tagName,
			DeleteTime: timestamppb.Now(),
		},
		Status: &ateapipb.TagStatus{
			Snapshot: &ateapipb.Snapshot{
				DurableSnapshot: &ateapipb.SnapshotStorage{
					State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
				},
			},
		},
	})

	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask: %v", err)
	}
	if sub.DeleteTagCalls() != 1 || sub.CreateTagCalls() != 1 {
		t.Fatalf("DeleteTagCalls=%d CreateTagCalls=%d, want 1 and 1", sub.DeleteTagCalls(), sub.CreateTagCalls())
	}
	tag, ok := sub.Tag("default", tagName)
	if !ok || tag.GetMetadata().GetDeleteTime() != nil || tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() != ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		t.Fatalf("expected fresh completed tag %q without delete_time, got %v (ok=%v)", tagName, tag, ok)
	}
}

func TestForkTask_IndependentOfSourceDeletionAndBlocksWorkspaceDeletion(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask: %v", err)
	}

	if _, err := srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Name: "src"}); err != nil {
		t.Fatalf("DeleteTask(src): %v", err)
	}
	if _, err := srv.DeleteWorkspace(ctx, &v1alpha1.DeleteWorkspaceRequest{Name: "ws-src"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DeleteWorkspace(ws-src) while fork binds it: got %v, want FailedPrecondition", err)
	}
	if _, err := srv.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Name: "f1"}); err != nil {
		t.Fatalf("ResumeTask(f1) after source deletion: %v", err)
	}
	if _, err := srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Name: "f1"}); err != nil {
		t.Fatalf("DeleteTask(f1): %v", err)
	}
	if _, err := srv.DeleteWorkspace(ctx, &v1alpha1.DeleteWorkspaceRequest{Name: "ws-src"}); err != nil {
		t.Fatalf("DeleteWorkspace(ws-src) after deleting fork: %v", err)
	}
}

func TestForkTask_GatewayBindingBlocksDeleteGateway(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	if _, err := srv.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{
		Gateway: &v1alpha1.Gateway{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindGateway,
			Metadata:   &v1alpha1.ObjectMeta{Name: "gw-fork"},
			Spec: &v1alpha1.GatewaySpec{
				Egress: []*ateapipb.EgressRule{{
					Https: &ateapipb.HttpsRule{Hostnames: []string{"api.example.com"}},
				}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateGateway(gw-fork): %v", err)
	}

	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides: &v1alpha1.ForkOverrides{
			Commands: []string{"true"},
			Gateway:  &v1alpha1.GatewayRef{Name: "gw-fork"},
		},
	}); err != nil {
		t.Fatalf("ForkTask: %v", err)
	}
	if _, ok := sub.EgressPolicy("default", "f1"); !ok {
		t.Fatalf("expected egress policy on f1")
	}
	if _, err := srv.DeleteGateway(ctx, &v1alpha1.DeleteGatewayRequest{Name: "gw-fork"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DeleteGateway(gw-fork) while bound: got %v, want FailedPrecondition", err)
	}
	if _, err := srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Name: "f1"}); err != nil {
		t.Fatalf("DeleteTask(f1): %v", err)
	}
	if _, err := srv.DeleteGateway(ctx, &v1alpha1.DeleteGatewayRequest{Name: "gw-fork"}); err != nil {
		t.Fatalf("DeleteGateway(gw-fork) after deleting fork: %v", err)
	}
}

func TestForkTask_RollbackAndErrors(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	src := setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")
	tagName := controller.ForkTagName(src.GetMetadata().GetUid(), 1)

	// Missing source -> NotFound.
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "missing",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing source: got %v, want NotFound", err)
	}

	// Missing gateway -> FailedPrecondition.
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides: &v1alpha1.ForkOverrides{
			Commands: []string{"true"},
			Gateway:  &v1alpha1.GatewayRef{Name: "missing-gw"},
		},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing gateway: got %v, want FailedPrecondition", err)
	}

	// Memory-fidelity snapshot -> FailedPrecondition.
	actor, ok := sub.Actor("default", "src")
	if !ok {
		t.Fatalf("expected source actor")
	}
	actor.Status.Snapshots[0].Fidelity = ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	sub.SetActor(actor)
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f-mem",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("memory snapshot fork: got %v, want FailedPrecondition", err)
	}
	actor.Status.Snapshots[0].Fidelity = ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	sub.SetActor(actor)

	// CreateActor failure with no other forks -> rolls back tag.
	sub.SetErrors(substratetest.Errors{CreateActor: status.Error(codes.Internal, "boom")})
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err == nil {
		t.Fatalf("expected error on CreateActor failure")
	}
	if _, ok := sub.Tag("default", tagName); ok {
		t.Fatalf("tag %q leaked after failed fork create", tagName)
	}
	sub.SetErrors(substratetest.Errors{})

	// Create f1, then fail f2 -> tag stays because f1 references it.
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err != nil {
		t.Fatalf("ForkTask(f1): %v", err)
	}
	// Duplicate name -> AlreadyExists.
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f1",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate name: got %v, want AlreadyExists", err)
	}

	sub.SetErrors(substratetest.Errors{CreateActor: status.Error(codes.Internal, "boom")})
	if _, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
		SourceTask: "src",
		Name:       "f2",
		Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
	}); err == nil {
		t.Fatalf("expected error on f2 CreateActor failure")
	}
	if _, ok := sub.Tag("default", tagName); !ok {
		t.Fatalf("tag %q deleted despite sibling f1", tagName)
	}
}

func TestForkTask_ConcurrentForksShareTag(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewStore()
	sub := substratetest.NewServer(t)
	srv := server.NewServer(mem, newTestTaskManager(sub))
	setupForkSource(t, ctx, srv, "src")
	runAndSuspend(t, ctx, srv, "src")

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := srv.ForkTask(ctx, &v1alpha1.ForkTaskRequest{
				SourceTask: "src",
				Name:       fmt.Sprintf("f-%d", i),
				Overrides:  &v1alpha1.ForkOverrides{Commands: []string{"true"}},
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent fork failed: %v", err)
	}
	if sub.CreateTagCalls() != 1 {
		t.Fatalf("CreateTagCalls = %d, want 1", sub.CreateTagCalls())
	}
}
