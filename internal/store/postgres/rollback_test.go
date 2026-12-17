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
	"os"
	"testing"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

// TestRollbackData runs in two builds. hack/test-postgres-rollback.sh has one
// release write one of each resource and the other read them back from the
// same database, in both directions. It catches a release that stores data the
// other one cannot read, which the other tests miss because they start from
// empty tables.
//
// Keep both phases working on what the previous release stores. A resource
// kind that is new in this release is written here one release before it is
// read.
func TestRollbackData(t *testing.T) {
	phase := os.Getenv("AX_TEST_POSTGRES_ROLLBACK")
	if phase == "" {
		t.Skip("AX_TEST_POSTGRES_ROLLBACK not set; hack/test-postgres-rollback.sh runs this test")
	}
	const atespace, name = "rollback", "written-by-newer-release"
	ctx := context.Background()
	// Not openTest: the read phase needs the rows the write phase left.
	s, err := Open(ctx, testURL(t), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	meta := func() *v1alpha1.ObjectMeta { return &v1alpha1.ObjectMeta{Atespace: atespace, Name: name} }

	switch phase {
	case "write":
		// Leftovers of an earlier run.
		for _, del := range []func(context.Context, string, string) error{
			s.DeleteTask, s.DeleteWorkspace, s.DeleteGateway, s.DeleteModel, s.DeleteSession,
		} {
			if err := del(ctx, atespace, name); err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("deleting leftovers: %v", err)
			}
		}
		if err := s.SaveWorkspace(ctx, &v1alpha1.Workspace{Metadata: meta()}); err != nil {
			t.Fatalf("SaveWorkspace: %v", err)
		}
		if err := s.SaveGateway(ctx, &v1alpha1.Gateway{Metadata: meta()}); err != nil {
			t.Fatalf("SaveGateway: %v", err)
		}
		if err := s.SaveModel(ctx, &v1alpha1.Model{Metadata: meta()}); err != nil {
			t.Fatalf("SaveModel: %v", err)
		}
		if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: meta()}); err != nil {
			t.Fatalf("SaveTask: %v", err)
		}
		if err := s.UpdateTaskStatus(ctx, atespace, name, &v1alpha1.TaskStatus{}); err != nil {
			t.Fatalf("UpdateTaskStatus: %v", err)
		}
		rec := &store.SessionRecord{Session: &v1alpha1.Session{
			Id: name, Atespace: atespace, State: v1alpha1.SessionState_SESSION_STATE_IDLE,
		}}
		events := []*v1alpha1.Event{{Type: &v1alpha1.Event_State{
			State: &v1alpha1.SessionStateEvent{State: v1alpha1.SessionState_SESSION_STATE_IDLE},
		}}}
		if err := s.CreateSession(ctx, rec, events, []byte(`[{"type":"user_input"}]`)); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}

	case "read":
		if _, err := s.GetWorkspace(ctx, atespace, name); err != nil {
			t.Errorf("GetWorkspace: %v", err)
		}
		if _, err := s.GetGateway(ctx, atespace, name); err != nil {
			t.Errorf("GetGateway: %v", err)
		}
		if _, err := s.GetModel(ctx, atespace, name); err != nil {
			t.Errorf("GetModel: %v", err)
		}
		if _, err := s.GetTask(ctx, atespace, name); err != nil {
			t.Errorf("GetTask: %v", err)
		}
		if tasks, err := s.ListTasks(ctx, atespace, 10, 0); err != nil || len(tasks) != 1 {
			t.Errorf("ListTasks = %d tasks, %v, want 1", len(tasks), err)
		}
		if _, err := s.GetSession(ctx, atespace, name); err != nil {
			t.Errorf("GetSession: %v", err)
		}
		if events, err := s.ListSessionEvents(ctx, atespace, name, 0); err != nil || len(events) != 1 {
			t.Errorf("ListSessionEvents = %d events, %v, want 1", len(events), err)
		}
		if _, err := s.GetSessionState(ctx, atespace, name); err != nil {
			t.Errorf("GetSessionState: %v", err)
		}
		// The previous release also writes to the newer schema.
		if err := s.UpdateTaskStatus(ctx, atespace, name, &v1alpha1.TaskStatus{}); err != nil {
			t.Errorf("UpdateTaskStatus: %v", err)
		}

	default:
		t.Fatalf("AX_TEST_POSTGRES_ROLLBACK = %q, want write or read", phase)
	}
}
