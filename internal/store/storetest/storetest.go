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
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/google/ax/internal/store"
)

// TestInteractions checks the interaction methods of s, which must hold no
// interactions.
func TestInteractions(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()

	equalJSON := func(a, b json.RawMessage) bool {
		var va, vb any
		if err := json.Unmarshal(a, &va); err != nil {
			t.Fatalf("unmarshal a (%s): %v", a, err)
		}
		if err := json.Unmarshal(b, &vb); err != nil {
			t.Fatalf("unmarshal b (%s): %v", b, err)
		}
		return reflect.DeepEqual(va, vb)
	}
	equalRec := func(a, b *store.InteractionRecord) bool {
		return a.Atespace == b.Atespace &&
			a.ID == b.ID &&
			a.SessionID == b.SessionID &&
			a.PreviousInteractionID == b.PreviousInteractionID &&
			a.Head == b.Head &&
			equalJSON(a.Data, b.Data)
	}

	i1 := &store.InteractionRecord{
		Atespace:  "default",
		ID:        "i1",
		SessionID: "s1",
		Data:      json.RawMessage(`{"id":"i1","status":"in_progress"}`),
	}
	if err := s.CreateInteraction(ctx, i1); err != nil {
		t.Fatal(err)
	}
	if !i1.Head {
		t.Errorf("after create: i1.Head = false, want true")
	}

	// Duplicate ID and duplicate root head in the same session both conflict.
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i1", SessionID: "s2", Data: json.RawMessage(`{"id":"i1"}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate ID: err = %v, want ErrConflict", err)
	}
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i1-alt", SessionID: "s1", Data: json.RawMessage(`{"id":"i1-alt"}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate session head: err = %v, want ErrConflict", err)
	}

	// Same ID in another atespace and another session in default succeed.
	for _, seed := range []*store.InteractionRecord{
		{Atespace: "other", ID: "i1", SessionID: "s1", Data: json.RawMessage(`{"id":"i1","status":"completed"}`)},
		{Atespace: "default", ID: "j1", SessionID: "s2", Data: json.RawMessage(`{"id":"j1","status":"completed"}`)},
	} {
		if err := s.CreateInteraction(ctx, seed); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetInteraction(ctx, "", "i1")
	if err != nil {
		t.Fatal(err)
	}
	if !equalRec(got, i1) {
		t.Errorf("GetInteraction(i1) = %+v, want %+v", got, i1)
	}
	// Mutating the returned slice must not affect the stored record.
	got.Data[0] = 'X'
	if got2, err := s.GetInteraction(ctx, "default", "i1"); err != nil || !equalRec(got2, i1) {
		t.Errorf("GetInteraction after caller mutation = %+v, %v", got2, err)
	}
	if _, err := s.GetInteraction(ctx, "default", "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetInteraction(missing) = %v, want ErrNotFound", err)
	}

	// UpdateInteraction replaces Data and preserves metadata.
	updated := json.RawMessage(`{"id":"i1","status":"completed"}`)
	if err := s.UpdateInteraction(ctx, "default", "i1", updated); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateInteraction(ctx, "default", "nope", updated); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateInteraction(missing) = %v, want ErrNotFound", err)
	}
	if got, err := s.GetInteraction(ctx, "default", "i1"); err != nil || !equalJSON(got.Data, updated) || !got.Head {
		t.Errorf("after update: got = %+v, err = %v", got, err)
	}

	// Chaining errors: missing previous, cross-session, and duplicate ID (must not clear i1.Head).
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i2", SessionID: "s1", PreviousInteractionID: "missing", Data: json.RawMessage(`{}`),
	}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing previous: err = %v, want ErrNotFound", err)
	}
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i2", SessionID: "s2", PreviousInteractionID: "i1", Data: json.RawMessage(`{}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("cross-session previous: err = %v, want ErrConflict", err)
	}
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "j1", SessionID: "s1", PreviousInteractionID: "i1", Data: json.RawMessage(`{}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate ID on chain: err = %v, want ErrConflict", err)
	}
	if head, err := s.GetSessionHeadInteraction(ctx, "default", "s1"); err != nil || head.ID != "i1" {
		t.Fatalf("head after failed chain = %+v, %v; want i1", head, err)
	}

	// Valid chain i1 -> i2 moves head to i2 and rejects branching from i1.
	i2 := &store.InteractionRecord{
		Atespace:              "default",
		ID:                    "i2",
		SessionID:             "s1",
		PreviousInteractionID: "i1",
		Data:                  json.RawMessage(`{"id":"i2","status":"completed"}`),
	}
	if err := s.CreateInteraction(ctx, i2); err != nil {
		t.Fatal(err)
	}
	if got1, err := s.GetInteraction(ctx, "default", "i1"); err != nil || got1.Head {
		t.Errorf("i1 after chaining i2: head=%v, err=%v; want false", got1.Head, err)
	}
	if head, err := s.GetSessionHeadInteraction(ctx, "default", "s1"); err != nil || head.ID != "i2" {
		t.Errorf("head = %+v, %v; want i2", head, err)
	}
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i3", SessionID: "s1", PreviousInteractionID: "i1", Data: json.RawMessage(`{}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("branch from non-head: err = %v, want ErrConflict", err)
	}
	if n, err := s.CountInteractionsBySession(ctx, "default", "s1"); err != nil || n != 2 {
		t.Errorf("count(s1) = %d, %v; want 2", n, err)
	}

	// Deleting the head does not promote i1.
	if err := s.DeleteInteraction(ctx, "default", "i2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSessionHeadInteraction(ctx, "default", "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("head after deleting i2: err = %v, want ErrNotFound", err)
	}
	if err := s.CreateInteraction(ctx, &store.InteractionRecord{
		Atespace: "default", ID: "i3", SessionID: "s1", PreviousInteractionID: "i1", Data: json.RawMessage(`{}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("branch from i1 after deleting head: err = %v, want ErrConflict", err)
	}
	if n, err := s.CountInteractionsBySession(ctx, "default", "s1"); err != nil || n != 1 {
		t.Errorf("count(s1) after deleting i2 = %d, %v; want 1", n, err)
	}

	// Deleting the remaining interaction empties s1 without affecting other/i1.
	if err := s.DeleteInteraction(ctx, "default", "i1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteInteraction(ctx, "default", "i1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting already deleted interaction: err = %v, want ErrNotFound", err)
	}
	if n, err := s.CountInteractionsBySession(ctx, "default", "s1"); err != nil || n != 0 {
		t.Errorf("count(s1) after deleting i1 = %d, %v; want 0", n, err)
	}
	if _, err := s.GetInteraction(ctx, "other", "i1"); err != nil {
		t.Errorf("other/i1 after deleting default/i1: %v", err)
	}
}
