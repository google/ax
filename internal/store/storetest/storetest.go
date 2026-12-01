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

// Package storetest has tests that every store.Store must pass.
package storetest

import (
	"context"
	"errors"
	"testing"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
)

// TestRuns checks the run methods of s, which must hold no runs.
func TestRuns(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	newRun := func(atespace, id string, state v1alpha1.RunState) *store.RunRecord {
		return &store.RunRecord{
			Request: &v1alpha1.CreateRunRequest{Atespace: atespace, Agent: "bot", Steps: []*v1alpha1.Step{
				{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Hi."}}}}}},
			}},
			Run: &v1alpha1.Run{Id: id, Atespace: atespace, Agent: "bot", State: state},
		}
	}
	rec := newRun("default", "r1", v1alpha1.RunState_RUN_STATE_RUNNING)
	if err := s.CreateRun(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Version != 1 {
		t.Errorf("version after create = %d, want 1", rec.Version)
	}
	for _, r := range []*store.RunRecord{newRun("other", "r1", v1alpha1.RunState_RUN_STATE_RUNNING), newRun("default", "r2", v1alpha1.RunState_RUN_STATE_COMPLETED)} {
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetRun(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.Request, rec.Request) || !proto.Equal(got.Run, rec.Run) || got.Version != 1 {
		t.Errorf("GetRun = %+v, want %+v", got, rec)
	}
	if _, err := s.GetRun(ctx, "default", "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetRun of a missing run: error = %v, want ErrNotFound", err)
	}

	// Two writers read version 1; the second update conflicts.
	stale, err := s.GetRun(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	got.Run.State = v1alpha1.RunState_RUN_STATE_COMPLETED
	got.Run.Steps = append(got.Run.Steps, got.Request.Steps[0])
	if err := s.UpdateRun(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 {
		t.Errorf("version after update = %d, want 2", got.Version)
	}
	stale.Run.State = v1alpha1.RunState_RUN_STATE_CANCELLED
	if err := s.UpdateRun(ctx, stale); !errors.Is(err, store.ErrConflict) {
		t.Errorf("stale UpdateRun: error = %v, want ErrConflict", err)
	}
	if err := s.UpdateRun(ctx, newRun("default", "nope", v1alpha1.RunState_RUN_STATE_RUNNING)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateRun of a missing run: error = %v, want ErrNotFound", err)
	}
	updated, err := s.GetRun(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Run.GetState() != v1alpha1.RunState_RUN_STATE_COMPLETED || len(updated.Run.GetSteps()) != 1 || updated.Version != 2 {
		t.Errorf("run after update = %+v", updated)
	}

	running, err := s.ListRuns(ctx, v1alpha1.RunState_RUN_STATE_RUNNING)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].Run.GetAtespace() != "other" || running[0].Run.GetId() != "r1" {
		t.Errorf("ListRuns(RUNNING) = %v, want other/r1", running)
	}
	completed, err := s.ListRuns(ctx, v1alpha1.RunState_RUN_STATE_COMPLETED)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 2 {
		t.Errorf("ListRuns(COMPLETED) has %d runs, want 2", len(completed))
	}
}
