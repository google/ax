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

package harness

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func feed(p lineParser, lines string) []Event {
	var out []Event
	for _, l := range strings.Split(strings.TrimSpace(lines), "\n") {
		out = append(out, p.parseLine([]byte(strings.TrimSpace(l)))...)
	}
	return out
}

func types(evs []Event) []EventType {
	var t []EventType
	for _, e := range evs {
		t = append(t, e.Type)
	}
	return t
}

func TestClaudeParser(t *testing.T) {
	p := &claudeParser{}
	evs := feed(p, `
{"type":"system","subtype":"init","session_id":"abc-123","tools":[]}
{"type":"assistant","session_id":"abc-123","message":{"content":[{"type":"thinking","thinking":"hmm"},{"type":"thinking","thinking":"","signature":"redacted"},{"type":"text","text":"Let me look."},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","session_id":"abc-123","message":{"content":[{"type":"tool_result","content":"a.go"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"Done.","session_id":"abc-123","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3}}
`)
	want := []EventType{EventSession, EventThinking, EventText, EventToolUse, EventToolDone, EventResult}
	if got := types(evs); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if e := evs[3]; e.Tool != "Bash" || e.Text != "ls" {
		t.Errorf("tool_use = %q %q, want Bash ls", e.Tool, e.Text)
	}
	r := p.result()
	if r.NativeSessionID != "abc-123" || r.Text != "Done." || r.IsError || r.Usage.TotalTokens != 15 || r.Usage.CachedTokens != 3 {
		t.Fatalf("result = %+v", r)
	}
}

func TestCodexParser(t *testing.T) {
	p := &codexParser{}
	evs := feed(p, `
{"type":"thread.started","thread_id":"0199a213-81c0"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"reasoning","text":"thinking"}}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","exit_code":0,"status":"completed"}}
{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"All good."}}
{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":7}}
`)
	want := []EventType{EventSession, EventThinking, EventToolUse, EventToolDone, EventText, EventResult}
	if got := types(evs); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	r := p.result()
	if r.NativeSessionID != "0199a213-81c0" || r.Text != "All good." || r.Usage.TotalTokens != 107 {
		t.Fatalf("result = %+v", r)
	}
}

func TestCodexParserFailure(t *testing.T) {
	p := &codexParser{}
	feed(p, `{"type":"turn.failed","error":{"message":"boom"}}`)
	if !p.result().IsError {
		t.Fatal("expected IsError")
	}
}

func TestArgs(t *testing.T) {
	req := Request{Prompt: "--evil prompt", WorkDir: "/w", Model: "m1", PermissionMode: PermissionAcceptEdits, NativeSessionID: "sid"}

	c := (&Claude{}).args(req)
	if slices.Contains(c, req.Prompt) {
		t.Errorf("claude: prompt must go via stdin, got args %v", c)
	}
	for _, want := range []string{"--resume", "sid", "--model", "m1", "acceptEdits"} {
		if !slices.Contains(c, want) {
			t.Errorf("claude args %v missing %q", c, want)
		}
	}

	x := (&Codex{}).args(req)
	if n := len(x); x[n-2] != "--" || x[n-1] != req.Prompt {
		t.Errorf("codex: prompt must follow --, got %v", x)
	}
	if i := slices.Index(x, "resume"); i < 0 || x[i+1] != "sid" {
		t.Errorf("codex: missing resume sid in %v", x)
	}
	if i := slices.Index(x, "--sandbox"); i < 0 || i+1 >= len(x) || x[i+1] != "workspace-write" {
		t.Errorf("codex: missing --sandbox workspace-write in %v", x)
	}

	for mode, want := range map[PermissionMode]string{PermissionAcceptEdits: "accept-edits", PermissionAsk: "", PermissionBypass: ""} {
		a, m := (&Antigravity{}).args(Request{Prompt: req.Prompt, PermissionMode: mode})
		if a[0] != "acp" || slices.Contains(a, req.Prompt) || m != want {
			t.Errorf("agy %s: args %v mode %q, want acp and mode %q", mode, a, m, want)
		}
		if bypass := slices.Contains(a, "--dangerously-skip-permissions"); bypass != (mode == PermissionBypass) {
			t.Errorf("agy %s: args %v", mode, a)
		}
	}
}

func TestParsePermissionMode(t *testing.T) {
	if m, err := ParsePermissionMode(""); err != nil || m != PermissionAsk {
		t.Fatal(m, err)
	}
	for _, bad := range []string{"yolo", "plan"} {
		if _, err := ParsePermissionMode(bad); err == nil {
			t.Fatalf("%q: expected error", bad)
		}
	}
}

func TestDefaultPermissionModeRemoved(t *testing.T) {
	if _, err := ParsePermissionMode("default"); err == nil {
		t.Fatal(`"default" must no longer be a valid permission_mode`)
	}
}

func TestToolSummary(t *testing.T) {
	for in, want := range map[string]string{
		`{"command":"ls -la","description":"list"}`: "ls -la",
		`{"file_path":"/a/b.go"}`:                   "/a/b.go",
		`{"command":["bash","-lc","ls"]}`:           "bash -lc ls",
		`{"other":1}`:                               "",
		`not json`:                                  "",
	} {
		if got := toolSummary(json.RawMessage(in)); got != want {
			t.Errorf("toolSummary(%s) = %q, want %q", in, got, want)
		}
	}
}

// Truncated text ends up in protobuf string fields, which reject invalid
// UTF-8, so a cut must never split a multibyte character.
func TestToolSummaryTruncatesOnRuneBoundary(t *testing.T) {
	// 'é' is two bytes; the leading "x" puts one astride the byte limit.
	cmd := "x" + strings.Repeat("é", maxToolSummary)
	in, _ := json.Marshal(map[string]string{"command": cmd})
	got := toolSummary(in)
	if !utf8.ValidString(got) {
		t.Fatalf("toolSummary returned invalid UTF-8: %q", got[len(got)-8:])
	}
	if !strings.HasSuffix(got, "…") || len(got) > maxToolSummary+len("…") {
		t.Fatalf("toolSummary not truncated: %d bytes", len(got))
	}
}

func TestTailBufferStringIsValidUTF8(t *testing.T) {
	tb := &tailBuffer{max: 5}
	tb.Write([]byte("ééé")) // 6 bytes: the tail starts inside the first 'é'
	if got := tb.String(); got != "éé" {
		t.Fatalf("tail = %q, want %q", got, "éé")
	}
	tb = &tailBuffer{max: 16}
	tb.Write([]byte("bad \xff byte"))
	if got := tb.String(); !utf8.ValidString(got) {
		t.Fatalf("tail is invalid UTF-8: %q", got)
	}
}
