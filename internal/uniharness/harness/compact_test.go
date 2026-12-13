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
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCompact checks that every agent turns a compaction into its own
// compact command, in the process that handles the session's inputs.
func TestCompact(t *testing.T) {
	allow := func(context.Context, PermissionRequest) PermissionDecision { return PermissionDecision{Allow: true} }
	for _, tc := range []struct {
		fake string
		h    Live
		want string // results of: an input, a compaction, an input
	}{
		{"claude", &Claude{Path: os.Args[0]}, `r1:allow::{"command":"ls"}|compacted|turn 2 r1:allow::{"command":"ls"}`},
		{"acp", &Antigravity{Path: os.Args[0]}, "p1:yes|compacted|turn 2 p1:yes"},
		{"codex", &Codex{Path: os.Args[0]}, "accept:accept|compacted|turn 2 accept:accept"},
	} {
		t.Run(tc.fake, func(t *testing.T) {
			t.Setenv("UNIHARNESS_FAKE", tc.fake)
			req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAsk, Approve: allow}
			p, err := tc.h.Start(req)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			var got []string
			for _, compact := range []bool{false, true, false} {
				req.Prompt = "go"
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				send := p.Send
				if compact {
					send = p.Compact
				}
				res, err := send(ctx, req, func(Event) {})
				cancel()
				if err != nil || res.IsError {
					t.Fatalf("compact=%v: %+v, %v", compact, res, err)
				}
				got = append(got, res.Text)
			}
			if s := strings.Join(got, "|"); s != tc.want {
				t.Fatalf("results = %q, want %q", s, tc.want)
			}
		})
	}
}

// TestCodexExecCompact: `codex exec` has no compact command, so sessions
// that use it compact through the app server.
func TestCodexExecCompact(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "codex")
	c := &Codex{Path: os.Args[0]}
	req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAcceptEdits, NativeSessionID: "codex-thread"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.Compact(ctx, req, func(Event) {})
	if err != nil || res.IsError || res.Text != "compacted" || res.NativeSessionID != "codex-thread" {
		t.Fatalf("result = %+v, %v", res, err)
	}
}
