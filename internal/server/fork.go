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
	"slices"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ForkTask creates a new suspended Task from a pinned snapshot of a SUSPENDED
// source task. Multiple forks of the same snapshot generation share one
// Substrate Tag, ref-counted on DeleteTask. The fork inherits the source's
// snapshot, Profile/ActorTemplate, workspace, gateway, env, config, debug,
// session_id, and Goal unless overridden by ForkOverrides.
func (s *Server) ForkTask(ctx context.Context, req *v1alpha1.ForkTaskRequest) (*v1alpha1.Task, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	if errs := apivalidation.ValidateForkTaskRequest(ctx, req); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}

	atespace := atespaceOrDefault(req.GetAtespace())
	sourceName := req.GetSourceTask()
	targetName := req.GetName()
	overrides := req.GetOverrides()

	// Acquire shared lock on sourceName (blocks ResumeTask/DeleteTask while
	// allowing concurrent forks) and exclusive lock on targetName in
	// lexicographical order to prevent AB-BA deadlocks across concurrent forks.
	unlockTasks, err := s.lockForkTasks(ctx, atespace, sourceName, targetName)
	if err != nil {
		return nil, err
	}
	defer unlockTasks()

	if _, err := s.getStoredTask(ctx, atespace, targetName); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "task %s/%s already exists", atespace, targetName)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.Internal, "checking target task: %v", err)
	}

	source, err := s.getStoredTask(ctx, atespace, sourceName)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "source task %q not found in atespace %q", sourceName, atespace)
		}
		return nil, status.Errorf(codes.Internal, "getting source task: %v", err)
	}

	// Resolve effective Gateway: none when no_gateway is true, overrides.gateway
	// if set, otherwise inherited from the source task.
	var gwName string
	if !overrides.GetNoGateway() {
		gwName = overrides.GetGateway().GetName()
		if gwName == "" {
			gwName = source.GetSpec().GetGateway().GetName()
		}
	}
	var gateway *v1alpha1.Gateway
	if gwName != "" {
		gateway, err = s.store.GetGateway(ctx, atespace, gwName)
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.FailedPrecondition, "gateway %q not found in atespace %q", gwName, atespace)
		}
		if err != nil {
			return nil, status.Errorf(codes.Internal, "getting gateway %q: %v", gwName, err)
		}
	}

	actor, err := s.substrate.GetActor(ctx, atespace, sourceName)
	if status.Code(err) == codes.NotFound {
		return nil, status.Errorf(codes.FailedPrecondition, "source task %q has no actor on Substrate", sourceName)
	}
	if err != nil {
		return nil, substrateError(err, "reading source task actor")
	}
	if actor.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		return nil, status.Errorf(codes.FailedPrecondition, "source task %q must be SUSPENDED to fork (current state: %s)", sourceName, actor.GetStatus().GetState().String())
	}

	snap := latestSnapshot(actor.GetStatus())
	if snap == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "source task %q has no snapshot yet; run and suspend it first", sourceName)
	}
	if snap.GetFidelity() == ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY {
		return nil, status.Errorf(codes.FailedPrecondition, "source task %q uses memory snapshot fidelity; only rootfs and volume snapshots can be forked", sourceName)
	}
	gen := snap.GetGeneration()

	tplRef := resolveSourceTemplate(actor, source, atespace)
	if tplRef.GetName() == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "source task %q has no actor template", sourceName)
	}

	// Resolve and persist the effective Profile so deleting the source task's
	// Workspace later never breaks the forked task.
	ws, err := s.fetchWorkspace(ctx, atespace, source)
	if err != nil {
		return nil, err
	}
	effectiveProfile := controller.EffectiveProfile(ws.GetSpec().GetProfile(), source.GetSpec().GetProfile())
	if !apivalidation.ProfileNamesImage(effectiveProfile) {
		effectiveProfile = &v1alpha1.Profile{
			AteTemplate: proto.Clone(tplRef).(*v1alpha1.ObjectRef),
		}
	}

	tagName := controller.ForkTagName(source.GetMetadata().GetUid(), gen)
	child := buildForkedTask(atespace, targetName, source, effectiveProfile, tplRef, overrides)
	if errs := apivalidation.ValidateTaskYAMLSize(nil, child); len(errs) > 0 {
		return nil, status.Error(codes.InvalidArgument, errs.ToAggregate().Error())
	}

	// Serialize tag creation/reuse, actor creation from tag, and DB persistence
	// against concurrent forks and DeleteTask tag GC.
	unlockTag, err := s.locker.Lock(ctx, "fork-tag", atespace, tagName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking fork tag %s/%s: %v", atespace, tagName, err)
	}
	defer unlockTag()

	if err := s.taskManager.EnsureForkTag(ctx, atespace, sourceName, tagName); err != nil {
		s.cleanupForkTagIfUnusedLocked(ctx, atespace, tagName)
		if status.Code(err) == codes.FailedPrecondition {
			return nil, status.Errorf(codes.FailedPrecondition, "source task %q has no snapshot to fork: %v", sourceName, err)
		}
		return nil, substrateError(err, "creating fork snapshot tag")
	}

	if err := s.taskManager.CreateFromTag(ctx, child, tplRef.GetAtespace(), tplRef.GetName(), tagName, gateway); err != nil {
		slog.Error("provisioning forked task on substrate failed", "atespace", atespace, "task", targetName, "source", sourceName, "tag", tagName, "error", err)
		s.deleteFailedCreate(ctx, child)
		s.cleanupForkTagIfUnusedLocked(ctx, atespace, tagName)
		return nil, substrateError(err, "provisioning forked task on substrate")
	}

	now := timestamppb.Now()
	child.Metadata.CreateTime = now
	child.Metadata.Uid = uuid.NewString()
	child.Metadata.UpdateTime = now
	if child.Spec.SessionId == "" {
		child.Spec.SessionId = child.Metadata.Uid
	}

	if err := s.saveNewTaskWithSourceTag(ctx, child, ws, gateway, tagName); err != nil {
		s.deleteFailedCreate(ctx, child)
		s.cleanupForkTagIfUnusedLocked(ctx, atespace, tagName)
		return nil, err
	}

	s.applyActor(ctx, child)
	return child, nil
}

// lockForkTasks acquires RLock on sourceName and Lock on targetName in
// lexicographical order. Callers must ensure sourceName != targetName.
func (s *Server) lockForkTasks(ctx context.Context, atespace, sourceName, targetName string) (func(), error) {
	if sourceName < targetName {
		unlockSource, err := s.locker.RLock(ctx, "task", atespace, sourceName)
		if err != nil {
			return nil, status.Errorf(codes.Aborted, "locking source task %s/%s: %v", atespace, sourceName, err)
		}
		unlockTarget, err := s.locker.Lock(ctx, "task", atespace, targetName)
		if err != nil {
			unlockSource()
			return nil, status.Errorf(codes.Aborted, "locking target task %s/%s: %v", atespace, targetName, err)
		}
		return func() {
			unlockTarget()
			unlockSource()
		}, nil
	}
	unlockTarget, err := s.locker.Lock(ctx, "task", atespace, targetName)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "locking target task %s/%s: %v", atespace, targetName, err)
	}
	unlockSource, err := s.locker.RLock(ctx, "task", atespace, sourceName)
	if err != nil {
		unlockTarget()
		return nil, status.Errorf(codes.Aborted, "locking source task %s/%s: %v", atespace, sourceName, err)
	}
	return func() {
		unlockSource()
		unlockTarget()
	}, nil
}

func resolveSourceTemplate(actor *ateapipb.Actor, source *v1alpha1.Task, defaultAtespace string) *v1alpha1.ObjectRef {
	if ref := actor.GetActorTemplate(); ref.GetName() != "" {
		return &v1alpha1.ObjectRef{
			Atespace: atespaceOrDefault(ref.GetAtespace()),
			Name:     ref.GetName(),
		}
	}
	if ref := source.GetStatus().GetAteTemplate(); ref.GetName() != "" {
		ns := ref.GetAtespace()
		if ns == "" {
			ns = defaultAtespace
		}
		return &v1alpha1.ObjectRef{Atespace: ns, Name: ref.GetName()}
	}
	return nil
}

func buildForkedTask(atespace, targetName string, source *v1alpha1.Task, profile *v1alpha1.Profile, tplRef *v1alpha1.ObjectRef, overrides *v1alpha1.ForkOverrides) *v1alpha1.Task {
	commands := slices.Clone(overrides.GetCommands())
	if len(commands) == 0 {
		commands = slices.Clone(source.GetSpec().GetCommands())
	}
	debug := source.GetSpec().GetDebug()
	if overrides != nil && overrides.Debug != nil {
		debug = overrides.GetDebug()
	}
	spec := &v1alpha1.TaskSpec{
		Profile:   proto.Clone(profile).(*v1alpha1.Profile),
		Commands:  commands,
		Debug:     debug,
		SessionId: source.GetSpec().GetSessionId(),
	}
	for _, e := range source.GetSpec().GetEnv() {
		spec.Env = append(spec.Env, proto.Clone(e).(*v1alpha1.EnvVar))
	}
	if ws := source.GetSpec().GetWorkspace(); ws != nil {
		spec.Workspace = proto.Clone(ws).(*v1alpha1.WorkspaceRef)
	}
	if g := source.GetSpec().GetGoal(); g != nil {
		spec.Goal = proto.Clone(g).(*v1alpha1.Goal)
	}
	if !overrides.GetNoGateway() {
		if gw := overrides.GetGateway(); gw.GetName() != "" {
			spec.Gateway = proto.Clone(gw).(*v1alpha1.GatewayRef)
		} else if gw := source.GetSpec().GetGateway(); gw.GetName() != "" {
			spec.Gateway = proto.Clone(gw).(*v1alpha1.GatewayRef)
		}
	}
	if cfg := overrides.GetConfig(); cfg != nil {
		spec.Config = proto.Clone(cfg).(*structpb.Struct)
	} else if cfg := source.GetSpec().GetConfig(); cfg != nil {
		spec.Config = proto.Clone(cfg).(*structpb.Struct)
	}

	st := &v1alpha1.TaskStatus{
		AteTemplate:   proto.Clone(tplRef).(*v1alpha1.ObjectRef),
		SourceTaskUid: source.GetMetadata().GetUid(),
	}
	if len(spec.Commands) > 0 {
		st.ResolvedArgv = slices.Clone(spec.Commands)
	}

	return &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Atespace: atespace,
			Name:     targetName,
		},
		Spec:   spec,
		Status: st,
	}
}

func latestSnapshot(st *ateapipb.ActorStatus) *ateapipb.Snapshot {
	var latest *ateapipb.Snapshot
	for _, snap := range st.GetSnapshots() {
		if g := snap.GetGeneration(); g > 0 && (latest == nil || g > latest.GetGeneration()) {
			latest = snap
		}
	}
	return latest
}

// cleanupForkTagIfUnusedLocked deletes tagName on Substrate when no stored task
// in atespace references it. Callers must hold the exclusive "fork-tag" lock
// for tagName. The request's context may already be done, so cleanup uses a
// bounded detached context.
func (s *Server) cleanupForkTagIfUnusedLocked(ctx context.Context, atespace, tagName string) {
	if tagName == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	remaining, err := s.findTaskBySourceTag(cleanupCtx, atespace, tagName)
	if err != nil {
		slog.Warn("could not check remaining references to fork tag", "atespace", atespace, "tag", tagName, "error", err)
		return
	}
	if remaining != "" {
		return
	}
	if err := s.taskManager.DeleteForkTag(cleanupCtx, atespace, tagName); err != nil {
		slog.Warn("could not delete unused fork tag", "atespace", atespace, "tag", tagName, "error", err)
	}
}
