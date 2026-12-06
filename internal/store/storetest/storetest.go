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
	"slices"
	"testing"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestSessions checks the session methods of s, which must hold no sessions.
func TestSessions(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	newSession := func(atespace, id string, status v1alpha1.Status) *store.SessionRecord {
		history, err := structpb.NewList([]any{map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "Hi."}}}})
		if err != nil {
			t.Fatal(err)
		}
		return &store.SessionRecord{
			Session: &v1alpha1.Session{Id: id, Agent: &v1alpha1.AgentRef{Name: "bot", Atespace: atespace}, Status: status},
			History: history,
			Events: []*v1alpha1.Event{
				{Seq: 1, Type: &v1alpha1.Event_Status{Status: &v1alpha1.StatusEvent{Status: status, Error: "Hi."}}},
			},
		}
	}
	equal := func(a, b *store.SessionRecord) bool {
		return proto.Equal(a.Session, b.Session) && proto.Equal(a.History, b.History) && slices.EqualFunc(a.Events, b.Events, func(x, y *v1alpha1.Event) bool { return proto.Equal(x, y) }) && a.Version == b.Version
	}
	rec := newSession("default", "s1", v1alpha1.Status_STATUS_RUNNING)
	if err := s.CreateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Version != 1 {
		t.Errorf("version after create = %d, want 1", rec.Version)
	}
	if err := s.CreateSession(ctx, newSession("default", "s1", v1alpha1.Status_STATUS_IDLE)); !errors.Is(err, store.ErrConflict) {
		t.Errorf("creating an existing session: error = %v, want ErrConflict", err)
	}
	for _, r := range []*store.SessionRecord{newSession("other", "s1", v1alpha1.Status_STATUS_RUNNING), newSession("default", "s2", v1alpha1.Status_STATUS_IDLE)} {
		if err := s.CreateSession(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetSession(ctx, "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !equal(got, rec) {
		t.Errorf("GetSession = %+v, want %+v", got, rec)
	}
	if _, err := s.GetSession(ctx, "default", "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetSession of a missing session: error = %v, want ErrNotFound", err)
	}

	// Two writers read version 1; the second update conflicts.
	stale, err := s.GetSession(ctx, "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	got.Session.Status = v1alpha1.Status_STATUS_IDLE
	got.History.Values = append(got.History.Values, structpb.NewStringValue("more"))
	got.Events = append(got.Events, &v1alpha1.Event{Seq: 2, Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: "Hello."}}})
	if err := s.SaveSession(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 {
		t.Errorf("version after save = %d, want 2", got.Version)
	}
	stale.Session.LastResult = &v1alpha1.Result{Status: v1alpha1.Status_STATUS_CANCELED}
	if err := s.SaveSession(ctx, stale); !errors.Is(err, store.ErrConflict) {
		t.Errorf("stale SaveSession: error = %v, want ErrConflict", err)
	}
	if err := s.SaveSession(ctx, newSession("default", "nope", v1alpha1.Status_STATUS_RUNNING)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("SaveSession of a missing session: error = %v, want ErrNotFound", err)
	}
	updated, err := s.GetSession(ctx, "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !equal(updated, got) {
		t.Errorf("session after save = %+v, want %+v", updated, got)
	}

	running, err := s.ListSessions(ctx, "", "", v1alpha1.Status_STATUS_RUNNING)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].Session.GetAgent().GetAtespace() != "other" || running[0].Session.GetId() != "s1" {
		t.Errorf("ListSessions(RUNNING) = %v, want other/s1", running)
	}
	idle, err := s.ListSessions(ctx, "", "", v1alpha1.Status_STATUS_IDLE)
	if err != nil {
		t.Fatal(err)
	}
	if len(idle) != 2 {
		t.Errorf("ListSessions(IDLE) has %d sessions, want 2", len(idle))
	}
	byAgent, err := s.ListSessions(ctx, "default", "bot", v1alpha1.Status_STATUS_UNSPECIFIED)
	if err != nil {
		t.Fatal(err)
	}
	if len(byAgent) != 2 || byAgent[0].Session.GetId() != "s1" || byAgent[1].Session.GetId() != "s2" {
		t.Errorf("ListSessions(default, bot) = %v, want [s1, s2]", byAgent)
	}
	noneByAgent, err := s.ListSessions(ctx, "default", "other-bot", v1alpha1.Status_STATUS_UNSPECIFIED)
	if err != nil {
		t.Fatal(err)
	}
	if len(noneByAgent) != 0 {
		t.Errorf("ListSessions(default, other-bot) = %v, want empty", noneByAgent)
	}

	if err := s.DeleteSession(ctx, "default", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "default", "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetSession of a deleted session: error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteSession(ctx, "default", "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting a deleted session: error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetSession(ctx, "other", "s1"); err != nil {
		t.Errorf("GetSession of other/s1 after deleting default/s1: %v", err)
	}
}
