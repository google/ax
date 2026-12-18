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

package memory_test

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/internal/store/storetest"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

func TestListPagination(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()
	for _, name := range []string{"c", "a", "b"} {
		if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "ws-" + name, Atespace: "default"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveTask(ctx, &v1alpha1.Task{
			Metadata: &v1alpha1.ObjectMeta{Name: "task-" + name, Atespace: "default"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	wsNames := func(items []*v1alpha1.Workspace) []string {
		var out []string
		for _, ws := range items {
			out = append(out, ws.GetMetadata().GetName())
		}
		return out
	}
	taskNames := func(items []*v1alpha1.Task) []string {
		var out []string
		for _, task := range items {
			out = append(out, task.GetMetadata().GetName())
		}
		return out
	}

	page, err := s.ListWorkspaces(ctx, "default", 1, 1)
	if err != nil || !slices.Equal(wsNames(page), []string{"ws-b"}) {
		t.Fatalf("ListWorkspaces(limit=1, offset=1) = %v, %v; want [ws-b]", wsNames(page), err)
	}

	// Negative offset clamps to 0 and limit <= 0 applies default page limit.
	allWS, err := s.ListWorkspaces(ctx, "default", 0, -5)
	if err != nil || !slices.Equal(wsNames(allWS), []string{"ws-a", "ws-b", "ws-c"}) {
		t.Fatalf("ListWorkspaces(limit=0, offset=-5) = %v, %v; want [ws-a ws-b ws-c]", wsNames(allWS), err)
	}
	allTasks, err := s.ListTasks(ctx, "default", 0, -1)
	if err != nil || !slices.Equal(taskNames(allTasks), []string{"task-a", "task-b", "task-c"}) {
		t.Fatalf("ListTasks(limit=0, offset=-1) = %v, %v; want [task-a task-b task-c]", taskNames(allTasks), err)
	}

	empty, err := s.ListWorkspaces(ctx, "default", 10, 99)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListWorkspaces(offset=99) = %v, %v; want empty", wsNames(empty), err)
	}

	// Large limit + positive offset must not overflow int64 and panic.
	maxWS, err := s.ListWorkspaces(ctx, "default", math.MaxInt64, 1)
	if err != nil || !slices.Equal(wsNames(maxWS), []string{"ws-b", "ws-c"}) {
		t.Fatalf("ListWorkspaces(limit=MaxInt64, offset=1) = %v, %v; want [ws-b ws-c]", wsNames(maxWS), err)
	}
	maxTasks, err := s.ListTasks(ctx, "default", math.MaxInt64, 1)
	if err != nil || !slices.Equal(taskNames(maxTasks), []string{"task-b", "task-c"}) {
		t.Fatalf("ListTasks(limit=MaxInt64, offset=1) = %v, %v; want [task-b task-c]", taskNames(maxTasks), err)
	}
}

func TestUpdateWorkspaceStatus(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()

	if err := s.UpdateWorkspaceStatus(ctx, "default", "missing", &v1alpha1.WorkspaceStatus{Phase: v1alpha1.WorkspacePhaseReady}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateWorkspaceStatus(missing) = %v, want ErrNotFound", err)
	}

	if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{
		Metadata: &v1alpha1.ObjectMeta{Name: "ws-1", Atespace: "default"},
	}); err != nil {
		t.Fatal(err)
	}

	st := &v1alpha1.WorkspaceStatus{
		Phase:          v1alpha1.WorkspacePhaseFailed,
		LastSetupError: "clone failed",
	}
	if err := s.UpdateWorkspaceStatus(ctx, "default", "ws-1", st); err != nil {
		t.Fatalf("UpdateWorkspaceStatus: %v", err)
	}
	// Mutating caller's status after update must not mutate stored workspace.
	st.Phase = v1alpha1.WorkspacePhaseReady

	got, err := s.GetWorkspace(ctx, "default", "ws-1")
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if got.GetStatus().GetPhase() != v1alpha1.WorkspacePhaseFailed || got.GetStatus().GetLastSetupError() != "clone failed" {
		t.Fatalf("stored workspace status = %+v, want Failed / clone failed", got.GetStatus())
	}
}

func TestDeleteModel(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()

	if err := s.SaveModel(ctx, &v1alpha1.Model{Metadata: &v1alpha1.ObjectMeta{Name: "m", Atespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModel(ctx, "default", "m"); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	if err := s.DeleteModel(ctx, "default", "m"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeleteModel(missing) = %v, want ErrNotFound", err)
	}
}

func TestSaveAndUpdateTask(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()

	if err := s.UpdateTaskStatus(ctx, "default", "missing", &v1alpha1.TaskStatus{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateTaskStatus(missing) = %v, want ErrNotFound", err)
	}

	// SaveTask preserves TASK_STATE_UNSPECIFIED.
	if err := s.SaveTask(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: "t1", Atespace: "default"},
	}); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	got, err := s.GetTask(ctx, "default", "t1")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.GetStatus().GetState() != v1alpha1.TaskState_TASK_STATE_UNSPECIFIED {
		t.Fatalf("stored state = %v, want UNSPECIFIED", got.GetStatus().GetState())
	}

	st := &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_SUSPENDED}
	if err := s.UpdateTaskStatus(ctx, "default", "t1", st); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}
	// Mutating caller's status after update must not mutate stored task.
	st.State = v1alpha1.TaskState_TASK_STATE_RUNNING

	got, err = s.GetTask(ctx, "default", "t1")
	if err != nil {
		t.Fatalf("GetTask after update: %v", err)
	}
	if got.GetStatus().GetState() != v1alpha1.TaskState_TASK_STATE_SUSPENDED {
		t.Fatalf("stored state after update = %v, want SUSPENDED", got.GetStatus().GetState())
	}
}

func TestSessions(t *testing.T) {
	storetest.TestSessions(t, memory.NewStore())
}

func TestListTaskNamesByWorkspaceAndGateway(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()

	tasks := []*v1alpha1.Task{
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t-b"},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-1"},
				Gateway:   &v1alpha1.GatewayRef{Name: "gw-1"},
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t-a"},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-1"},
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns2", Name: "t-other"},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-1"},
				Gateway:   &v1alpha1.GatewayRef{Name: "gw-1"},
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t-unbound"},
			Spec:     &v1alpha1.TaskSpec{},
		},
	}
	for _, task := range tasks {
		if err := s.SaveTask(ctx, task); err != nil {
			t.Fatalf("SaveTask(%s): %v", task.Metadata.Name, err)
		}
	}

	// All matching tasks in ns1, no limit.
	got, err := s.ListTaskNamesByWorkspace(ctx, "ns1", "ws-1", 0)
	if err != nil || !slices.Equal(got, []string{"t-a", "t-b"}) {
		t.Fatalf("ListTaskNamesByWorkspace(ns1, ws-1, 0) = %v, %v; want [t-a t-b]", got, err)
	}

	// limit=1 caps results.
	got, err = s.ListTaskNamesByWorkspace(ctx, "ns1", "ws-1", 1)
	if err != nil || !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("ListTaskNamesByWorkspace(ns1, ws-1, 1) = %v, %v; want [t-a]", got, err)
	}

	// Gateway index isolates by atespace.
	got, err = s.ListTaskNamesByGateway(ctx, "ns1", "gw-1", 0)
	if err != nil || !slices.Equal(got, []string{"t-b"}) {
		t.Fatalf("ListTaskNamesByGateway(ns1, gw-1, 0) = %v, %v; want [t-b]", got, err)
	}

	// Empty target returns no results.
	got, err = s.ListTaskNamesByWorkspace(ctx, "ns1", "", 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("ListTaskNamesByWorkspace(empty) = %v, %v; want empty", got, err)
	}

	// Re-saving a task updates the index.
	if err := s.SaveTask(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t-a"},
		Spec:     &v1alpha1.TaskSpec{Workspace: &v1alpha1.WorkspaceRef{Name: "ws-2"}},
	}); err != nil {
		t.Fatalf("SaveTask(rebind): %v", err)
	}
	got, err = s.ListTaskNamesByWorkspace(ctx, "ns1", "ws-1", 0)
	if err != nil || !slices.Equal(got, []string{"t-b"}) {
		t.Fatalf("after rebind, ws-1 = %v, %v; want [t-b]", got, err)
	}
	got, err = s.ListTaskNamesByWorkspace(ctx, "ns1", "ws-2", 0)
	if err != nil || !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("after rebind, ws-2 = %v, %v; want [t-a]", got, err)
	}

	// Deleting a task removes it from both indexes.
	if err := s.DeleteTask(ctx, "ns1", "t-b"); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	got, err = s.ListTaskNamesByWorkspace(ctx, "ns1", "ws-1", 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("after delete, ws-1 = %v, %v; want empty", got, err)
	}
	got, err = s.ListTaskNamesByGateway(ctx, "ns1", "gw-1", 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("after delete, gw-1 = %v, %v; want empty", got, err)
	}
}

func TestListTaskNamesBySourceTag(t *testing.T) {
	ctx := t.Context()
	s := memory.NewStore()

	if err := s.SaveTaskWithSourceTag(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "f-a"},
	}, "tag-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTaskWithSourceTag(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "f-b"},
	}, "tag-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTaskWithSourceTag(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns2", Name: "f-c"},
	}, "tag-1"); err != nil {
		t.Fatal(err)
	}

	tag, err := s.GetTaskSourceTag(ctx, "ns1", "f-a")
	if err != nil || tag != "tag-1" {
		t.Fatalf("GetTaskSourceTag(f-a) = %q, %v; want tag-1", tag, err)
	}
	// Plain SaveTask (e.g. setting delete_time) preserves existing source_tag.
	if err := s.SaveTask(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "f-a"},
	}); err != nil {
		t.Fatal(err)
	}
	tag, err = s.GetTaskSourceTag(ctx, "ns1", "f-a")
	if err != nil || tag != "tag-1" {
		t.Fatalf("after SaveTask, GetTaskSourceTag(f-a) = %q, %v; want tag-1", tag, err)
	}

	got, err := s.ListTaskNamesBySourceTag(ctx, "ns1", "tag-1", 0)
	if err != nil || !slices.Equal(got, []string{"f-a", "f-b"}) {
		t.Fatalf("ListTaskNamesBySourceTag(0) = %v, %v; want [f-a f-b]", got, err)
	}
	got, err = s.ListTaskNamesBySourceTag(ctx, "ns1", "tag-1", 1)
	if err != nil || !slices.Equal(got, []string{"f-a"}) {
		t.Fatalf("ListTaskNamesBySourceTag(1) = %v, %v; want [f-a]", got, err)
	}
	if err := s.SaveTaskWithSourceTag(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "f-a"},
	}, "tag-2"); err != nil {
		t.Fatal(err)
	}
	got, err = s.ListTaskNamesBySourceTag(ctx, "ns1", "tag-1", 0)
	if err != nil || !slices.Equal(got, []string{"f-b"}) {
		t.Fatalf("after re-tag, tag-1 = %v, %v; want [f-b]", got, err)
	}
	if err := s.DeleteTask(ctx, "ns1", "f-b"); err != nil {
		t.Fatal(err)
	}
	got, err = s.ListTaskNamesBySourceTag(ctx, "ns1", "tag-1", 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("after DeleteTask, tag-1 = %v, %v; want empty", got, err)
	}
}
