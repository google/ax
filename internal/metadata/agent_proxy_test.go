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

package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/internal/interactions"
)

func TestServer_ProxiesInteractionsAPI(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+interactions.BasePath+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		interactions.WriteJSON(w, http.StatusOK, interactions.Interaction{
			ID:     r.PathValue("id"),
			Status: interactions.StatusCompleted,
		})
	})
	mux.HandleFunc("POST "+interactions.BasePath, func(w http.ResponseWriter, _ *http.Request) {
		sw := interactions.NewSSEWriter(w)
		_ = sw.Event(interactions.SSEEvent{
			EventType:   interactions.EventInteractionCreated,
			EventID:     "1",
			Interaction: &interactions.SSEInteraction{ID: "550e8400-e29b-41d4-a716-446655440000", Status: interactions.StatusInProgress},
		})
		_ = sw.Event(interactions.SSEEvent{
			EventType: interactions.EventStepDelta,
			EventID:   "2",
			Index:     interactions.IntPtr(0),
			Delta:     &interactions.Delta{Type: interactions.DeltaText, Text: "hi"},
		})
		_ = sw.Done()
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	srv := NewServer(0, nil, nil, ServerOptions{
		AgentAddr: strings.TrimPrefix(upstream.URL, "http://"),
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	}()

	base := "http://" + srv.probeAddr
	resp, err := http.Get(base + interactions.BasePath + "/550e8400-e29b-41d4-a716-446655440000")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	var ix interactions.Interaction
	if err := json.NewDecoder(resp.Body).Decode(&ix); err != nil {
		t.Fatal(err)
	}
	if ix.ID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("id = %q", ix.ID)
	}

	sresp, err := http.Post(base+interactions.BasePath, "application/json", strings.NewReader(`{"input":"hi","stream":true}`))
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	defer sresp.Body.Close()
	sr := interactions.NewSSEReader(sresp.Body)
	var count int
	for {
		_, ka, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("SSE Next: %v", err)
		}
		if !ka {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("received %d streamed events, want 2", count)
	}

	// Prefix lookalike is not proxied.
	other, err := http.Get(base + interactions.BasePath + "-extra")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Fatalf("lookalike status = %d, want 404", other.StatusCode)
	}
}
