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

package tasklogs

import (
	"testing"
	"unicode/utf8"
)

func TestParseRecord(t *testing.T) {
	const uid = "11111111-2222-3333-4444-555555555555"
	const other = "99999999-2222-3333-4444-555555555555"
	// identity is the label group a v1.1.0 worker writes for container
	// output.
	identity := `{"ate.actor.uid":"` + uid + `","ate.actor.name":"task","ate.atespace":"default","ate.actor.container.name":"main"}`

	for _, tt := range []struct {
		name          string
		record        string
		wantContainer string
		wantLine      string
	}{
		{
			name:          "plain labels with text",
			record:        `{"time":"2026-01-01T00:00:00Z","message":"hello","labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      "hello",
		},
		{
			name:          "GCE labels with text",
			record:        `{"time":"2026-01-01T00:00:00Z","message":"hello","logging.googleapis.com/labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      "hello",
		},
		{
			name:          "both groups agree",
			record:        `{"message":"hello","labels":` + identity + `,"logging.googleapis.com/labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      "hello",
		},
		{
			name:          "second group has no identity",
			record:        `{"message":"hello","labels":` + identity + `,"logging.googleapis.com/labels":{"team":"a"}}`,
			wantContainer: "main",
			wantLine:      `{"labels":{"team":"a"},"message":"hello"}`,
		},
		{
			name:          "JSON output keeps the workload's fields",
			record:        `{"time":"2026-01-01T00:00:00Z","level":"info","msg":"<ok> & done","n":1.50,"labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      `{"level":"info","msg":"<ok> & done","n":1.50,"time":"2026-01-01T00:00:00Z"}`,
		},
		{
			name: "worker fields are removed",
			record: `{"message":"part","ate.log.partial":true,"log.iostream":"stderr",` +
				`"labels":{"ate.actor.uid":"` + uid + `","ate.actor.container.name":"main","ate.template.name":"tmpl","app":"web"}}`,
			wantContainer: "main",
			wantLine:      `{"labels":{"app":"web"},"message":"part"}`,
		},
		{
			name:          "text with the stream field is still text",
			record:        `{"time":"2026-01-01T00:00:00Z","message":"to stderr","log.iostream":"stderr","labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      "to stderr",
		},
		{
			name:          "message that is not a string stays JSON",
			record:        `{"message":{"a":1},"labels":` + identity + `}`,
			wantContainer: "main",
			wantLine:      `{"message":{"a":1}}`,
		},
		{
			name:          "invalid UTF-8 is replaced",
			record:        "{\"x\":\"\xff\",\"labels\":" + identity + `}`,
			wantContainer: "main",
			wantLine:      "{\"x\":\"\uFFFD\"}",
		},

		{name: "another actor", record: `{"message":"` + uid + `","labels":{"ate.actor.uid":"` + other + `","ate.actor.container.name":"main"}}`},
		{name: "groups name different actors", record: `{"message":"x","labels":` + identity + `,"logging.googleapis.com/labels":{"ate.actor.uid":"` + other + `"}}`},
		{name: "groups name different actors, reversed", record: `{"message":"x","logging.googleapis.com/labels":` + identity + `,"labels":{"ate.actor.uid":"` + other + `"}}`},
		{name: "groups name different containers", record: `{"message":"x","labels":` + identity + `,"logging.googleapis.com/labels":{"ate.actor.container.name":"sidecar"}}`},
		{name: "UID outside a label group", record: `{"message":"x","ate.actor.uid":"` + uid + `","ate.actor.container.name":"main"}`},
		{name: "UID is not a string", record: `{"message":"x","labels":{"ate.actor.uid":7,"ate.actor.container.name":"main"}}`},
		{name: "container is not a string", record: `{"message":"x","labels":{"ate.actor.uid":"` + uid + `","ate.actor.container.name":7}}`},
		{name: "labels are not an object", record: `{"message":"` + uid + `","labels":"` + uid + `"}`},
		{name: "lifecycle event has no container", record: `{"message":"Actor started","labels":{"ate.actor.uid":"` + uid + `","ate.actor.name":"task"}}`},
		{name: "container exit has no container label", record: `{"level":"WARN","message":"Actor container exited","ate.actor.exited_container.name":"main","labels":{"ate.actor.uid":"` + uid + `"}}`},
		{name: "empty container", record: `{"message":"x","labels":{"ate.actor.uid":"` + uid + `","ate.actor.container.name":""}}`},
		{name: "sandbox diagnostics", record: `{"message":"runsc","labels":{"ate.actor.uid":"` + uid + `","ate.actor.container.name":"_sandbox"}}`},
		{name: "data after the object", record: `{"message":"x","labels":` + identity + `} trailing`},
		{name: "not JSON", record: uid},
		{name: "null", record: `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			container, line, ok := parseRecord([]byte(tt.record), uid)
			if want := tt.wantContainer != ""; ok != want {
				t.Fatalf("parseRecord ok = %v, want %v (container %q, line %q)", ok, want, container, line)
			}
			if container != tt.wantContainer || line != tt.wantLine {
				t.Errorf("parseRecord = (%q, %q), want (%q, %q)", container, line, tt.wantContainer, tt.wantLine)
			}
			if !utf8.ValidString(line) {
				t.Errorf("line is not valid UTF-8: %q", line)
			}
		})
	}
}

func TestParseRecordNeedsUID(t *testing.T) {
	record := `{"message":"x","labels":{"ate.actor.uid":"","ate.actor.container.name":"main"}}`
	if _, _, ok := parseRecord([]byte(record), ""); ok {
		t.Fatal("parseRecord matched an empty UID")
	}
}
