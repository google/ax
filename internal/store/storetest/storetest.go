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
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
)

// TestSessions checks the session methods of s, which must hold no sessions.
func TestSessions(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	newSession := func(atespace, id string, state v1alpha1.SessionState) (*store.SessionRecord, []*v1alpha1.Event, []byte) {
		rec := &store.SessionRecord{
			Session: &v1alpha1.Session{Id: id, Atespace: atespace, State: state},
		}
		events := []*v1alpha1.Event{
			{Type: &v1alpha1.Event_State{State: &v1alpha1.SessionStateEvent{State: state}}},
		}
		return rec, events, []byte(`[{"type":"user_input"}]`)
	}
	equalRec := func(a, b *store.SessionRecord) bool {
		return proto.Equal(a.Session, b.Session) && a.Version == b.Version && a.LastSeq == b.LastSeq
	}
	equalEvents := func(a, b []*v1alpha1.Event) bool {
		return slices.EqualFunc(a, b, func(x, y *v1alpha1.Event) bool { return proto.Equal(x, y) })
	}

	rec, ev1, state1 := newSession("default", "s1", v1alpha1.SessionState_SESSION_STATE_RUNNING)
	if err := s.CreateSession(ctx, rec, ev1, state1); err != nil {
		t.Fatal(err)
	}
	if rec.Version != 1 || rec.LastSeq != 1 || ev1[0].GetSeq() != 1 {
		t.Errorf("after create: version=%d lastSeq=%d seq=%d, want 1/1/1", rec.Version, rec.LastSeq, ev1[0].GetSeq())
	}
	dupRec, dupEv, dupState := newSession("default", "s1", v1alpha1.SessionState_SESSION_STATE_IDLE)
	if err := s.CreateSession(ctx, dupRec, dupEv, dupState); !errors.Is(err, store.ErrConflict) {
		t.Errorf("creating an existing session: error = %v, want ErrConflict", err)
	}
	for _, seed := range []struct {
		atespace, id string
		state        v1alpha1.SessionState
	}{
		{"other", "s1", v1alpha1.SessionState_SESSION_STATE_RUNNING},
		{"default", "s2", v1alpha1.SessionState_SESSION_STATE_IDLE},
	} {
		r, e, _ := newSession(seed.atespace, seed.id, seed.state)
		if err := s.CreateSession(ctx, r, e, nil); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetSession(ctx, "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !equalRec(got, rec) {
		t.Errorf("GetSession = %+v, want %+v", got, rec)
	}
	if _, err := s.GetSession(ctx, "default", "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetSession of a missing session: error = %v, want ErrNotFound", err)
	}
	gotState, err := s.GetSessionState(ctx, "default", "s1")
	if err != nil || !bytes.Equal(gotState, state1) {
		t.Errorf("GetSessionState = %q, %v; want %q", gotState, err, state1)
	}
	if nilState, err := s.GetSessionState(ctx, "default", "s2"); err != nil || nilState != nil {
		t.Errorf("GetSessionState without saved state = %v, %v; want nil", nilState, err)
	}

	// Updating with nil state appends events while preserving stored state.
	stale, err := s.GetSession(ctx, "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	got.Session.State = v1alpha1.SessionState_SESSION_STATE_IDLE
	ev2 := []*v1alpha1.Event{{Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: "Hello."}}}}
	if err := s.UpdateSession(ctx, got, ev2, nil); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.LastSeq != 2 || ev2[0].GetSeq() != 2 {
		t.Errorf("after update: version=%d lastSeq=%d seq=%d, want 2/2/2", got.Version, got.LastSeq, ev2[0].GetSeq())
	}
	if st, err := s.GetSessionState(ctx, "default", "s1"); err != nil || !bytes.Equal(st, state1) {
		t.Errorf("state after nil-state update = %q, %v; want %q", st, err, state1)
	}

	// A stale version conflicts without appending events or changing state.
	stale.Session.State = v1alpha1.SessionState_SESSION_STATE_RUNNING
	staleEv := []*v1alpha1.Event{{Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: "Stale."}}}}
	if err := s.UpdateSession(ctx, stale, staleEv, []byte("stale")); !errors.Is(err, store.ErrConflict) {
		t.Errorf("stale UpdateSession: error = %v, want ErrConflict", err)
	}
	missingRec, _, _ := newSession("default", "nope", v1alpha1.SessionState_SESSION_STATE_RUNNING)
	if err := s.UpdateSession(ctx, missingRec, nil, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateSession of a missing session: error = %v, want ErrNotFound", err)
	}

	// Updating with non-nil state replaces the stored state.
	state2 := []byte(`[{"type":"user_input"},{"type":"model_output"}]`)
	if err := s.UpdateSession(ctx, got, nil, state2); err != nil {
		t.Fatal(err)
	}
	if st, err := s.GetSessionState(ctx, "default", "s1"); err != nil || !bytes.Equal(st, state2) {
		t.Errorf("state after replacement = %q, %v; want %q", st, err, state2)
	}

	// ListSessionEvents returns strictly events after sinceSeq in order.
	allEvents := []*v1alpha1.Event{ev1[0], ev2[0]}
	if evs, err := s.ListSessionEvents(ctx, "default", "s1", 0); err != nil || !equalEvents(evs, allEvents) {
		t.Errorf("ListSessionEvents(0) = %v, %v; want %v", evs, err, allEvents)
	}
	if evs, err := s.ListSessionEvents(ctx, "default", "s1", 1); err != nil || !equalEvents(evs, ev2) {
		t.Errorf("ListSessionEvents(1) = %v, %v; want %v", evs, err, ev2)
	}
	if evs, err := s.ListSessionEvents(ctx, "default", "s1", 2); err != nil || len(evs) != 0 {
		t.Errorf("ListSessionEvents(2) = %v, %v; want empty", evs, err)
	}

	if err := s.DeleteSession(ctx, "default", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "default", "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetSession of a deleted session: error = %v, want ErrNotFound", err)
	}
	if evs, err := s.ListSessionEvents(ctx, "default", "s1", 0); err != nil || len(evs) != 0 {
		t.Errorf("ListSessionEvents of a deleted session = %v, %v; want empty", evs, err)
	}
	if st, err := s.GetSessionState(ctx, "default", "s1"); err != nil || st != nil {
		t.Errorf("GetSessionState of a deleted session = %v, %v; want nil", st, err)
	}
	if err := s.DeleteSession(ctx, "default", "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting a deleted session: error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetSession(ctx, "other", "s1"); err != nil {
		t.Errorf("GetSession of other/s1 after deleting default/s1: %v", err)
	}
}
