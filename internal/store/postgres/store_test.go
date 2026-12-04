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

package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/jackc/pgx/v5"
)

// testURL returns the database URL from $AX_TEST_POSTGRES_URL, skipping the
// test when it is unset. Tests drop and recreate all AX tables in it.
func testURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("AX_TEST_POSTGRES_URL")
	if u == "" {
		t.Skip("AX_TEST_POSTGRES_URL not set; skipping Postgres tests")
	}
	return u
}

// openTest opens a Store on an empty schema.
func openTest(t *testing.T, opts Options) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, testURL(t), opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `TRUNCATE tasks, workspaces, gateways, models, locks`); err != nil {
		t.Fatalf("truncating tables: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestCreateSchemaConcurrent(t *testing.T) {
	s := openTest(t, Options{})
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `DROP TABLE tasks, workspaces, gateways, models, locks`); err != nil {
		t.Fatal(err)
	}
	// Simulate several replicas starting at once.
	errs := make(chan error, 4)
	for range 4 {
		go func() { errs <- createSchema(ctx, s.pool) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatalf("createSchema: %v", err)
		}
	}
	if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: "after-create"}}); err != nil {
		t.Fatalf("SaveTask after createSchema: %v", err)
	}
}

func TestDeleteModel(t *testing.T) {
	s := openTest(t, Options{})
	ctx := context.Background()
	if err := s.SaveModel(ctx, &v1alpha1.Model{Metadata: &v1alpha1.ObjectMeta{Name: "m"}}); err != nil {
		t.Fatalf("SaveModel: %v", err)
	}
	if err := s.DeleteModel(ctx, "default", "m"); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	if err := s.DeleteModel(ctx, "default", "m"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeleteModel(missing) = %v, want ErrNotFound", err)
	}
}

// TestListNewestFirst checks that lists are ordered by most recent save, as
// they were with Redis: re-saving a workspace, gateway, or model moves it to
// the front. Tasks are immutable, so re-saving one (to set or clear
// delete_time) keeps its position, as does a status update.
func TestListNewestFirst(t *testing.T) {
	s := openTest(t, Options{})
	ctx := context.Background()
	save := func(atespace, name string) {
		t.Helper()
		task := &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Atespace: atespace, Name: name}}
		if err := s.SaveTask(ctx, task); err != nil {
			t.Fatalf("SaveTask: %v", err)
		}
	}
	save("a", "a1")
	save("a", "a2")
	save("a", "a3")
	save("b", "b1")
	save("a", "a1")
	if err := s.UpdateTaskStatus(ctx, "a", "a2", &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_SUSPENDED}); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}

	check := func(atespace string, limit, offset int64, want ...string) {
		t.Helper()
		tasks, err := s.ListTasks(ctx, atespace, limit, offset)
		if err != nil {
			t.Fatalf("ListTasks(%q, %d, %d): %v", atespace, limit, offset, err)
		}
		var got []string
		for _, task := range tasks {
			got = append(got, task.GetMetadata().GetAtespace()+"/"+task.GetMetadata().GetName())
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("ListTasks(%q, %d, %d) = %v, want %v", atespace, limit, offset, got, want)
		}
	}
	check("a", 10, 0, "a/a3", "a/a2", "a/a1")
	check("*", 10, 0, "b/b1", "a/a3", "a/a2", "a/a1")
	check("*", 2, 2, "a/a2", "a/a1")
	check("a", 1, 1, "a/a2")

	for _, w := range []string{"w1", "w2"} {
		if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: w}}); err != nil {
			t.Fatalf("SaveWorkspace: %v", err)
		}
	}
	if list, err := s.ListWorkspaces(ctx, "*", 50, 0); err != nil || len(list) != 2 || list[0].GetMetadata().GetName() != "w2" {
		t.Errorf("ListWorkspaces = %v, %v; want w2 first", list, err)
	}
	if page, err := s.ListWorkspaces(ctx, "*", 1, 1); err != nil || len(page) != 1 || page[0].GetMetadata().GetName() != "w1" {
		t.Errorf("ListWorkspaces(limit=1, offset=1) = %v, %v; want [w1]", page, err)
	}
	if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "w1"}}); err != nil {
		t.Fatalf("SaveWorkspace: %v", err)
	}
	if list, err := s.ListWorkspaces(ctx, "*", 50, 0); err != nil || len(list) != 2 || list[0].GetMetadata().GetName() != "w1" {
		t.Errorf("ListWorkspaces after re-saving w1 = %v, %v; want w1 first", list, err)
	}
	for _, g := range []string{"g1", "g2"} {
		if err := s.SaveGateway(ctx, &v1alpha1.Gateway{Metadata: &v1alpha1.ObjectMeta{Name: g}}); err != nil {
			t.Fatalf("SaveGateway: %v", err)
		}
	}
	if list, err := s.ListGateways(ctx, "*"); err != nil || len(list) != 2 || list[0].GetMetadata().GetName() != "g2" {
		t.Errorf("ListGateways = %v, %v; want g2 first", list, err)
	}
	for _, m := range []string{"m1", "m2"} {
		if err := s.SaveModel(ctx, &v1alpha1.Model{Metadata: &v1alpha1.ObjectMeta{Name: m}}); err != nil {
			t.Fatalf("SaveModel: %v", err)
		}
	}
	if list, err := s.ListModels(ctx, "*"); err != nil || len(list) != 2 || list[0].GetMetadata().GetName() != "m2" {
		t.Errorf("ListModels = %v, %v; want m2 first", list, err)
	}
}

func TestUpdateWorkspaceStatus(t *testing.T) {
	s := openTest(t, Options{})
	ctx := t.Context()

	if err := s.UpdateWorkspaceStatus(ctx, "default", "missing", &v1alpha1.WorkspaceStatus{Phase: v1alpha1.WorkspacePhaseReady}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateWorkspaceStatus(missing) = %v, want ErrNotFound", err)
	}

	if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{
		Metadata: &v1alpha1.ObjectMeta{Name: "ws-1", Atespace: "default"},
	}); err != nil {
		t.Fatalf("SaveWorkspace: %v", err)
	}

	st := &v1alpha1.WorkspaceStatus{
		Phase:          v1alpha1.WorkspacePhaseFailed,
		LastSetupError: "clone failed",
		Conditions: []*v1alpha1.Condition{{
			Type:   v1alpha1.WorkspaceConditionSetupComplete,
			Status: "False",
			Reason: v1alpha1.WorkspaceReasonSetupFailed,
		}},
	}
	if err := s.UpdateWorkspaceStatus(ctx, "default", "ws-1", st); err != nil {
		t.Fatalf("UpdateWorkspaceStatus: %v", err)
	}

	got, err := s.GetWorkspace(ctx, "default", "ws-1")
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if got.GetStatus().GetPhase() != v1alpha1.WorkspacePhaseFailed ||
		got.GetStatus().GetLastSetupError() != "clone failed" ||
		len(got.GetStatus().GetConditions()) != 1 {
		t.Fatalf("GetWorkspace(ws-1) status = %+v, want Failed / clone failed / 1 condition", got.GetStatus())
	}
}

// TestLockRenewsLeaseWhileHeld verifies that a held lock outlives its TTL
// (because it is renewed) and that waiters acquire it only after release.
func TestLockRenewsLeaseWhileHeld(t *testing.T) {
	ttl := 300 * time.Millisecond
	s := openTest(t, Options{LockTTL: ttl, LockRetryInterval: 20 * time.Millisecond})
	ctx := context.Background()

	unlock, err := s.Lock(ctx, "task", "default", "renew")
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 4*ttl)
	defer cancel()
	if _, err := s.Lock(waitCtx, "task", "default", "renew"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected contender deadline while lease was held, got %v", err)
	}
	unlock()

	acquireCtx, cancel2 := context.WithTimeout(ctx, ttl)
	defer cancel2()
	unlock2, err := s.Lock(acquireCtx, "task", "default", "renew")
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	unlock2()
}

// TestLockTakesOverExpiredLease verifies that a lock orphaned by a crashed
// holder becomes available once its lease expires.
func TestLockTakesOverExpiredLease(t *testing.T) {
	ttl := 200 * time.Millisecond
	s := openTest(t, Options{LockTTL: ttl, LockRetryInterval: 20 * time.Millisecond})
	ctx := context.Background()

	// Start the clock before the INSERT. The lease expires ttl after the
	// database evaluates clock_timestamp(), which happens somewhere during the
	// INSERT's round trip, so timing from after it returns would undercount
	// by however long the round trip and commit took.
	start := time.Now()
	if _, err := s.pool.Exec(ctx, `INSERT INTO locks (key, token, expires_at) VALUES ($1, 'crashed', clock_timestamp() + $2 * interval '1 millisecond')`,
		"lock:task:default:orphan", ttl.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	acquireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := s.Lock(acquireCtx, "task", "default", "orphan")
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer unlock()
	if elapsed := time.Since(start); elapsed < ttl {
		t.Fatalf("acquired orphaned lock after %v, before its %v lease expired", elapsed, ttl)
	}
}

// TestRestartKeepsTasksAndReleasesLocks simulates a server crash. A task is
// saved and a lock is taken, then the store is closed without unlocking and
// reopened on the same database. The task must still be there, and the lock
// must be takeable once its lease runs out.
func TestRestartKeepsTasksAndReleasesLocks(t *testing.T) {
	ttl := 300 * time.Millisecond
	opts := Options{LockTTL: ttl, LockRetryInterval: 20 * time.Millisecond}
	s1 := openTest(t, opts)
	ctx := context.Background()
	task := &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Atespace: "default", Name: "survivor"}}
	if err := s1.SaveTask(ctx, task); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	if _, err := s1.Lock(ctx, "task", "default", "survivor"); err != nil {
		t.Fatalf("Lock before restart: %v", err)
	}
	// Crash: close without calling unlock, so the lease is never released.
	if err := s1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen without truncating, so the data from before the restart is kept.
	s2, err := Open(ctx, testURL(t), opts)
	if err != nil {
		t.Fatalf("Open after restart: %v", err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	got, err := s2.GetTask(ctx, "default", "survivor")
	if err != nil {
		t.Fatalf("GetTask after restart: %v", err)
	}
	if got.GetMetadata().GetName() != "survivor" {
		t.Fatalf("GetTask name = %q, want survivor", got.GetMetadata().GetName())
	}

	acquireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := s2.Lock(acquireCtx, "task", "default", "survivor")
	if err != nil {
		t.Fatalf("Lock after restart: %v", err)
	}
	unlock()
}

func TestSharedRLockAndExclusiveLock(t *testing.T) {
	ttl := 300 * time.Millisecond
	s := openTest(t, Options{LockTTL: ttl, LockRetryInterval: 20 * time.Millisecond})
	ctx := t.Context()

	// Multiple shared RLock holders coexist and renew independently past ttl.
	rUnlock1, err := s.RLock(ctx, "workspace", "default", "ws-rw")
	if err != nil {
		t.Fatalf("first RLock: %v", err)
	}
	rUnlock2, err := s.RLock(ctx, "workspace", "default", "ws-rw")
	if err != nil {
		t.Fatalf("second RLock: %v", err)
	}

	// Exclusive Lock must wait across multiple renewal intervals while RLock is held.
	waitCtx, cancel := context.WithTimeout(ctx, 2*ttl)
	defer cancel()
	if _, err := s.Lock(waitCtx, "workspace", "default", "ws-rw"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock while RLock held = %v, want DeadlineExceeded", err)
	}

	// Releasing only one of the two shared locks keeps exclusive Lock blocked.
	rUnlock1()
	shortCtx, cancel2 := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel2()
	if _, err := s.Lock(shortCtx, "workspace", "default", "ws-rw"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock with one RLock remaining = %v, want DeadlineExceeded", err)
	}

	// Releasing the last RLock unblocks exclusive Lock, which in turn blocks RLock.
	rUnlock2()
	wUnlock, err := s.Lock(ctx, "workspace", "default", "ws-rw")
	if err != nil {
		t.Fatalf("Lock after all RLock released: %v", err)
	}
	shortCtx2, cancel3 := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel3()
	if _, err := s.RLock(shortCtx2, "workspace", "default", "ws-rw"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RLock while exclusive Lock held = %v, want DeadlineExceeded", err)
	}
	wUnlock()
}

func TestSchemaUpgradesLegacySingleColumnLocksPK(t *testing.T) {
	s := openTest(t, Options{LockTTL: time.Second, LockRetryInterval: 20 * time.Millisecond})
	ctx := t.Context()

	// Recreate the pre-RLock locks schema (single-column PRIMARY KEY on key, no mode).
	if _, err := s.pool.Exec(ctx, `
		DROP TABLE locks;
		CREATE TABLE locks (
			key        text        PRIMARY KEY,
			token      text        NOT NULL,
			expires_at timestamptz NOT NULL
		);
	`); err != nil {
		t.Fatalf("recreating legacy locks table: %v", err)
	}
	if err := createSchema(ctx, s.pool); err != nil {
		t.Fatalf("createSchema upgrade: %v", err)
	}

	u1, err := s.RLock(ctx, "workspace", "default", "upgraded")
	if err != nil {
		t.Fatalf("first RLock after upgrade: %v", err)
	}
	defer u1()
	u2, err := s.RLock(ctx, "workspace", "default", "upgraded")
	if err != nil {
		t.Fatalf("second RLock after upgrade: %v", err)
	}
	defer u2()
}

func TestSaveTaskPreservesUnspecifiedState(t *testing.T) {
	s := openTest(t, Options{})
	ctx := t.Context()

	if err := s.SaveTask(ctx, &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: "t-unspec", Atespace: "default"},
	}); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	got, err := s.GetTask(ctx, "default", "t-unspec")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.GetStatus().GetState() != v1alpha1.TaskState_TASK_STATE_UNSPECIFIED {
		t.Fatalf("stored state = %v, want UNSPECIFIED", got.GetStatus().GetState())
	}
}

func TestListByIndexAndCustomIndex(t *testing.T) {
	s := openTest(t, Options{})
	ctx := t.Context()

	tasks := []*v1alpha1.Task{
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t1"},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-1"},
				Gateway:   &v1alpha1.GatewayRef{Name: "gw-1"},
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns1", Name: "t2"},
			Spec: &v1alpha1.TaskSpec{
				Workspace: &v1alpha1.WorkspaceRef{Name: "ws-1"},
			},
		},
		{
			Metadata: &v1alpha1.ObjectMeta{Atespace: "ns2", Name: "t3"},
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

	taskNames := func(items []*v1alpha1.Task) []string {
		var out []string
		for _, item := range items {
			out = append(out, item.GetMetadata().GetAtespace()+"/"+item.GetMetadata().GetName())
		}
		return out
	}

	// Newest first within ns1, no limit.
	got, err := store.ListByIndex(ctx, s, store.TaskByWorkspaceIndex, "ns1", "ws-1", 0)
	if err != nil || !slices.Equal(taskNames(got), []string{"ns1/t2", "ns1/t1"}) {
		t.Fatalf("ListByIndex(workspace, ns1, ws-1) = %v, %v; want [ns1/t2 ns1/t1]", taskNames(got), err)
	}

	// limit=1 returns the newest matching task.
	got, err = store.ListByIndex(ctx, s, store.TaskByWorkspaceIndex, "ns1", "ws-1", 1)
	if err != nil || !slices.Equal(taskNames(got), []string{"ns1/t2"}) {
		t.Fatalf("ListByIndex(workspace, ns1, ws-1, limit=1) = %v, %v; want [ns1/t2]", taskNames(got), err)
	}

	// Wildcard atespace spans all atespaces.
	got, err = store.ListByIndex(ctx, s, store.TaskByWorkspaceIndex, "*", "ws-1", 0)
	if err != nil || !slices.Equal(taskNames(got), []string{"ns2/t3", "ns1/t2", "ns1/t1"}) {
		t.Fatalf("ListByIndex(workspace, *, ws-1) = %v, %v; want [ns2/t3 ns1/t2 ns1/t1]", taskNames(got), err)
	}

	// Gateway index isolates by atespace.
	got, err = store.ListByIndex(ctx, s, store.TaskByGatewayIndex, "ns1", "gw-1", 0)
	if err != nil || !slices.Equal(taskNames(got), []string{"ns1/t1"}) {
		t.Fatalf("ListByIndex(gateway, ns1, gw-1) = %v, %v; want [ns1/t1]", taskNames(got), err)
	}

	// Delete removes the task from index results.
	if err := s.DeleteTask(ctx, "ns1", "t1"); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	got, err = store.ListByIndex(ctx, s, store.TaskByGatewayIndex, "ns1", "gw-1", 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("ListByIndex(gateway after delete) = %v, %v; want empty", taskNames(got), err)
	}

	// Custom index on workspaces created dynamically via AddIndex.
	if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "default", Name: "ws-ready"},
		Status:   &v1alpha1.WorkspaceStatus{Phase: v1alpha1.WorkspacePhaseReady},
	}); err != nil {
		t.Fatalf("SaveWorkspace: %v", err)
	}
	phaseIdx := store.Index[*v1alpha1.Workspace]{
		Name:      "phase",
		FieldPath: []string{"status", "phase"},
		Key:       func(ws *v1alpha1.Workspace) string { return ws.GetStatus().GetPhase() },
	}
	if _, err := store.ListByIndex(ctx, s, phaseIdx, "default", v1alpha1.WorkspacePhaseReady, 0); err == nil {
		t.Fatal("ListByIndex before AddIndex succeeded, want error")
	}
	if err := store.AddIndex(ctx, s, phaseIdx); err != nil {
		t.Fatalf("AddIndex: %v", err)
	}
	if err := store.AddIndex(ctx, s, phaseIdx); err != nil {
		t.Fatalf("AddIndex (idempotent): %v", err)
	}
	wsList, err := store.ListByIndex(ctx, s, phaseIdx, "default", v1alpha1.WorkspacePhaseReady, 0)
	if err != nil || len(wsList) != 1 || wsList[0].GetMetadata().GetName() != "ws-ready" {
		t.Fatalf("ListByIndex(workspace phase) = %v, %v; want [ws-ready]", wsList, err)
	}

	// Verify the Postgres query planner can use both built-in task indexes.
	for _, tc := range []struct {
		indexName string
		jsonPath  string
	}{
		{"tasks_idx_workspace", "spec,workspace,name"},
		{"tasks_idx_gateway", "spec,gateway,name"},
	} {
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				return err
			}
			rows, err := tx.Query(ctx,
				fmt.Sprintf(`EXPLAIN SELECT data FROM tasks WHERE atespace = $1 AND (data #>> '{%s}') = $2 ORDER BY saved_at DESC, atespace, name LIMIT 1`, tc.jsonPath),
				"ns1", "ws-1")
			if err != nil {
				return err
			}
			planLines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			plan := strings.Join(planLines, "\n")
			if !strings.Contains(plan, tc.indexName) {
				return fmt.Errorf("expected query plan to use %s, got:\n%s", tc.indexName, plan)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
