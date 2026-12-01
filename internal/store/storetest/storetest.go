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

// TestExecutions checks the execution methods of s, which must hold no
// executions.
func TestExecutions(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	newExecution := func(atespace, id string, state v1alpha1.ExecutionState) *store.ExecutionRecord {
		return &store.ExecutionRecord{
			Request: &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: atespace}, Steps: []*v1alpha1.Step{
				{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: "Hi."}}}}}},
			}},
			Execution: &v1alpha1.Execution{Id: id, Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: atespace}, State: state},
		}
	}
	rec := newExecution("default", "r1", v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING)
	if err := s.CreateExecution(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Version != 1 {
		t.Errorf("version after create = %d, want 1", rec.Version)
	}
	for _, r := range []*store.ExecutionRecord{newExecution("other", "r1", v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING), newExecution("default", "r2", v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED)} {
		if err := s.CreateExecution(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetExecution(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.Request, rec.Request) || !proto.Equal(got.Execution, rec.Execution) || got.Version != 1 {
		t.Errorf("GetExecution = %+v, want %+v", got, rec)
	}
	if _, err := s.GetExecution(ctx, "default", "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetExecution of a missing execution: error = %v, want ErrNotFound", err)
	}

	// Two writers read version 1; the second update conflicts.
	stale, err := s.GetExecution(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	got.Execution.State = v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED
	got.Execution.Steps = append(got.Execution.Steps, got.Request.Steps[0])
	if err := s.UpdateExecution(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 {
		t.Errorf("version after update = %d, want 2", got.Version)
	}
	stale.Execution.State = v1alpha1.ExecutionState_EXECUTION_STATE_CANCELLED
	if err := s.UpdateExecution(ctx, stale); !errors.Is(err, store.ErrConflict) {
		t.Errorf("stale UpdateExecution: error = %v, want ErrConflict", err)
	}
	if err := s.UpdateExecution(ctx, newExecution("default", "nope", v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateExecution of a missing execution: error = %v, want ErrNotFound", err)
	}
	updated, err := s.GetExecution(ctx, "default", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Execution.GetState() != v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED || len(updated.Execution.GetSteps()) != 1 || updated.Version != 2 {
		t.Errorf("execution after update = %+v", updated)
	}

	running, err := s.ListExecutions(ctx, v1alpha1.ExecutionState_EXECUTION_STATE_RUNNING)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].Execution.GetAgent().GetAtespace() != "other" || running[0].Execution.GetId() != "r1" {
		t.Errorf("ListExecutions(RUNNING) = %v, want other/r1", running)
	}
	completed, err := s.ListExecutions(ctx, v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 2 {
		t.Errorf("ListExecutions(COMPLETED) has %d executions, want 2", len(completed))
	}

	if err := s.DeleteExecution(ctx, "default", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetExecution(ctx, "default", "r1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetExecution of a deleted execution: error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteExecution(ctx, "default", "r1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting a deleted execution: error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetExecution(ctx, "other", "r1"); err != nil {
		t.Errorf("GetExecution of other/r1 after deleting default/r1: %v", err)
	}
}
