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

package interactions

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractInputText(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "string", raw: `"hello"`, want: "hello"},
		{name: "content object", raw: `{"type":"text","text":"hi"}`, want: "hi"},
		{name: "content array", raw: `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, want: "ab"},
		{name: "user_input steps", raw: `[{"type":"user_input","content":[{"type":"text","text":"one"}]},{"type":"user_input","content":[{"type":"text","text":"two"}]}]`, want: "one\ntwo"},
		{name: "empty", raw: ``, wantErr: true},
		{name: "null", raw: `null`, wantErr: true},
		{name: "empty array", raw: `[]`, wantErr: true},
		{name: "image content", raw: `{"type":"image","mime_type":"image/png"}`, wantErr: true},
		{name: "mixed array", raw: `[{"type":"text","text":"a"},{"type":"user_input","content":[]}]`, wantErr: true},
		{name: "function_result step", raw: `[{"type":"function_result","call_id":"1","result":"ok"}]`, wantErr: true},
		{name: "number", raw: `42`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractInputText(json.RawMessage(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ExtractInputText(%s) err = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ExtractInputText(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAgentConfigUnmarshal(t *testing.T) {
	var dyn AgentConfig
	if err := json.Unmarshal([]byte(`{"type":"dynamic","model":"m1","gateway":{"name":"gw"},"resources":{"limits":{"cpu":"1","memory":"1Gi"}}}`), &dyn); err != nil {
		t.Fatalf("dynamic: %v", err)
	}
	if dyn.Model != "m1" || dyn.Gateway.Name != "gw" || dyn.Resources.Limits.CPU != "1" || dyn.Resources.Limits.Memory != "1Gi" {
		t.Fatalf("unexpected dynamic config: %+v", dyn)
	}

	var agy AgentConfig
	if err := json.Unmarshal([]byte(`{"type":"antigravity","model":"m2"}`), &agy); err != nil {
		t.Fatalf("antigravity: %v", err)
	}
	if agy.Model != "m2" {
		t.Fatalf("unexpected antigravity config: %+v", agy)
	}

	for _, bad := range []string{
		`{"type":"deep-research"}`,
		`{"type":"dynamic","cpu":"1"}`,
		`{"type":"antigravity","gateway":{"name":"gw"}}`,
		`{"type":"antigravity","max_total_tokens":"100"}`,
		`{"model":"m1"}`,
	} {
		var cfg AgentConfig
		if err := json.Unmarshal([]byte(bad), &cfg); err == nil {
			t.Errorf("expected error for %s, got nil", bad)
		}
	}
}

func TestStepMarshalRequiredFields(t *testing.T) {
	call, err := json.Marshal(Step{Type: StepFunctionCall, ID: "c1", Name: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	if string(call) != `{"type":"function_call","id":"c1","name":"shell","arguments":{}}` {
		t.Fatalf("function_call = %s", call)
	}
	res, err := json.Marshal(Step{Type: StepFunctionResult, CallID: "c1", Name: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	if string(res) != `{"type":"function_result","call_id":"c1","name":"shell","result":""}` {
		t.Fatalf("function_result = %s", res)
	}
}

func TestSSERoundTrip(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := NewSSEWriter(rec)
	if err := sw.Event(SSEEvent{
		EventType:   EventInteractionCreated,
		EventID:     "1",
		Interaction: &SSEInteraction{ID: "550e8400-e29b-41d4-a716-446655440000", Object: "interaction", Status: StatusInProgress},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sw.Keepalive(); err != nil {
		t.Fatal(err)
	}
	if err := sw.Event(SSEEvent{
		EventType: EventStepDelta,
		EventID:   "2",
		Index:     IntPtr(0),
		Delta:     &Delta{Type: DeltaText, Text: "hi"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sw.Done(); err != nil {
		t.Fatal(err)
	}
	if err := sw.Event(SSEEvent{EventType: "bad\nevent"}); err == nil {
		t.Fatal("expected error for newline in event type")
	}

	sr := NewSSEReader(strings.NewReader(rec.Body.String()))
	ev1, ka, err := sr.Next()
	if err != nil || ka || ev1.EventType != EventInteractionCreated {
		t.Fatalf("ev1 = %+v, ka=%v, err=%v", ev1, ka, err)
	}
	_, ka, err = sr.Next()
	if err != nil || !ka {
		t.Fatalf("keepalive: ka=%v, err=%v", ka, err)
	}
	ev2, ka, err := sr.Next()
	if err != nil || ka || ev2.Index == nil || *ev2.Index != 0 || ev2.Delta.Text != "hi" {
		t.Fatalf("ev2 = %+v, ka=%v, err=%v", ev2, ka, err)
	}
	if _, _, err := sr.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("end = %v, want io.EOF", err)
	}

	// Missing [DONE] sentinel reports ErrUnexpectedEOF.
	trunc := NewSSEReader(strings.NewReader("event: error\ndata: {\"event_type\":\"error\"}\n\n"))
	if _, _, err := trunc.Next(); err != nil {
		t.Fatalf("first event: %v", err)
	}
	if _, _, err := trunc.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated end = %v, want ErrUnexpectedEOF", err)
	}
}

func TestReadCreateRequestLimitsAndType(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, BasePath, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	if _, err := ReadCreateRequest(req); err == nil {
		t.Fatal("expected error for text/plain")
	}

	big := `{"input":"` + strings.Repeat("a", MaxBodyBytes) + `"}`
	req = httptest.NewRequest(http.MethodPost, BasePath, strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	var he *HTTPError
	if _, err := ReadCreateRequest(req); !errors.As(err, &he) || he.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body err = %v, want 413", err)
	}
}

func TestIsCanonicalUUID(t *testing.T) {
	if !IsCanonicalUUID("550e8400-e29b-41d4-a716-446655440000") {
		t.Fatal("expected valid canonical UUID")
	}
	for _, bad := range []string{
		"",
		"550E8400-E29B-41D4-A716-446655440000",
		"550e8400e29b41d4a716446655440000",
		"urn:uuid:550e8400-e29b-41d4-a716-446655440000",
		"../550e8400-e29b-41d4-a716-44665544",
	} {
		if IsCanonicalUUID(bad) {
			t.Errorf("IsCanonicalUUID(%q) = true, want false", bad)
		}
	}
}
