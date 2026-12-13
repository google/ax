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
	"io"
	"testing"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func BenchmarkACPHandshake(b *testing.B) {
	initResp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)
	newResp := []byte(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s-1"}}`)
	modeResp := []byte(`{"jsonrpc":"2.0","id":3,"result":{}}`)
	modelResp := []byte(`{"jsonrpc":"2.0","id":4,"result":{}}`)
	in := &stdinWriter{w: nopWriteCloser{io.Discard}}
	req := Request{WorkDir: "/w", Prompt: "hello", Model: "m1"}

	b.ReportAllocs()
	for b.Loop() {
		p := newACPParser(req)
		p.mode = "accept-edits"
		p.attach(in)
		if _, err := p.begin(context.Background(), req); err != nil {
			b.Fatal(err)
		}
		p.parseLine(initResp)
		p.parseLine(newResp)
		p.parseLine(modeResp)
		p.parseLine(modelResp)
		if !p.ready {
			b.Fatal("handshake did not complete")
		}
	}
}

func BenchmarkACPParseUpdate(b *testing.B) {
	cases := []struct {
		name string
		line []byte
	}{
		{
			name: "text",
			line: []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Looking at internal/harness/acp.go now."}}}}`),
		},
		{
			name: "thinking",
			line: []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Checking how session/set_model is called during configure()."}}}}`),
		},
		{
			name: "tool_call",
			line: []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"call-1","name":"Read","kind":"read","title":"Read acp.go","rawInput":{"path":"internal/harness/acp.go"}}}}`),
		},
		{
			name: "tool_call_update",
			line: []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"call-1","name":"Read","status":"completed"}}}`),
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			p := newACPParser(Request{})
			p.ready = true
			b.ReportAllocs()
			for b.Loop() {
				p.text.Reset()
				evs := p.parseLine(tc.line)
				if len(evs) != 1 {
					b.Fatalf("got %d events, want 1", len(evs))
				}
			}
		})
	}
}

func BenchmarkACPPromptRoundTrip(b *testing.B) {
	req := Request{Prompt: "Run the tests."}
	in := &stdinWriter{w: nopWriteCloser{io.Discard}}
	chunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}`)
	promptResp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":12,"cachedReadTokens":40,"totalTokens":112}}}`)

	b.ReportAllocs()
	for b.Loop() {
		p := newACPParser(req)
		p.nativeID = "s-1"
		p.ready = true
		p.in = in
		if _, err := p.begin(context.Background(), req); err != nil {
			b.Fatal(err)
		}
		p.parseLine(chunk)
		evs := p.parseLine(promptResp)
		if len(evs) != 1 || evs[0].Type != EventResult {
			b.Fatalf("unexpected events: %+v", evs)
		}
	}
}

func BenchmarkACPProcessColdStart(b *testing.B) {
	script := `while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}\n'
      ;;
    *'"session/new"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s-1"}}\n'
      ;;
    *'"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}\n'
      ;;
  esac
done`
	req := Request{WorkDir: b.TempDir(), Prompt: "hi"}

	b.ReportAllocs()
	for b.Loop() {
		p := newACPParser(req)
		lp, err := startProcess(command{bin: "/bin/sh", args: []string{"-c", script}, dir: req.WorkDir}, p)
		if err != nil {
			b.Fatal(err)
		}
		res, err := lp.Send(context.Background(), req, func(Event) {})
		lp.Close()
		if err != nil || res.Text != "ok" {
			b.Fatalf("res=%+v err=%v", res, err)
		}
	}
}
