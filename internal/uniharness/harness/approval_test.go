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

//go:build unix

package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as fake harness CLIs: when UNIHARNESS_FAKE is set it
// behaves like `claude` (stream-json control protocol), an ACP agent or
// `codex app-server` instead of running tests.
func TestMain(m *testing.M) {
	switch os.Getenv("UNIHARNESS_FAKE") {
	case "claude":
		fakeClaude()
		os.Exit(0)
	case "acp":
		fakeACP()
		os.Exit(0)
	case "codex":
		fakeCodexApp()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeClaude() {
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	// Like the real CLI, it initializes before the first message arrives.
	out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "claude-sess"})
	for turn := 1; in.Scan(); turn++ { // one stream-json user message per input
		var user struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		_ = json.Unmarshal(in.Bytes(), &user)
		if user.Message.Content == "exit" {
			os.Exit(2)
		}
		if user.Message.Content == "hang" {
			time.Sleep(time.Hour)
		}
		if user.Message.Content == "/compact" {
			turn--
			out.Encode(map[string]any{"type": "system", "subtype": "compact_boundary", "session_id": "claude-sess"})
			out.Encode(map[string]any{"type": "result", "subtype": "success", "result": "compacted", "session_id": "claude-sess"})
			continue
		}
		out.Encode(map[string]any{"type": "control_request", "request_id": "r1", "request": map[string]any{
			"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "ls"}}})
		in.Scan()
		var resp struct {
			Response struct {
				RequestID string `json:"request_id"`
				Response  struct {
					Behavior     string          `json:"behavior"`
					Message      string          `json:"message"`
					UpdatedInput json.RawMessage `json:"updatedInput"`
				} `json:"response"`
			} `json:"response"`
		}
		_ = json.Unmarshal(in.Bytes(), &resp)
		answer := fmt.Sprintf("%s:%s:%s", resp.Response.RequestID, resp.Response.Response.Behavior, resp.Response.Response.Message)
		if resp.Response.Response.Behavior == "allow" {
			answer += ":" + string(resp.Response.Response.UpdatedInput)
		}
		if turn > 1 {
			answer = fmt.Sprintf("turn %d %s", turn, answer)
		}
		out.Encode(map[string]any{"type": "assistant", "session_id": "claude-sess", "message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": answer}}}})
		out.Encode(map[string]any{"type": "result", "subtype": "success", "result": answer, "session_id": "claude-sess"})
	}
}

func fakeACP() {
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	reply := func(id json.RawMessage, result any) {
		out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	notify := func(update map[string]any) {
		out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "acp-sess", "update": update}})
	}
	mode := ""
	prompts := 0
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		switch m.Method {
		case "initialize":
			reply(m.ID, map[string]any{"protocolVersion": 1})
		case "session/new":
			reply(m.ID, map[string]any{"sessionId": "acp-sess"})
		case "session/resume":
			reply(m.ID, map[string]any{})
		case "session/set_mode":
			var p struct {
				ModeID string `json:"modeId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			mode = p.ModeID
			reply(m.ID, map[string]any{})
		case "session/prompt":
			if strings.Contains(string(m.Params), `"/compact"`) {
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "compacted"}})
				reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			notify(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "pondering"}})
			notify(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "name": "run_command", "title": "echo hi", "status": "pending"})
			out.Encode(map[string]any{"jsonrpc": "2.0", "id": "p1", "method": "session/request_permission", "params": map[string]any{
				"sessionId": "acp-sess",
				"toolCall":  map[string]any{"toolCallId": "t1", "name": "run_command", "title": "echo hi", "rawInput": map[string]any{"CommandLine": "echo hi"}},
				"options": []any{
					map[string]any{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
					map[string]any{"optionId": "no", "name": "Deny", "kind": "reject_once"},
				}}})
			in.Scan()
			var r struct {
				ID     string `json:"id"`
				Result struct {
					Outcome struct {
						Outcome  string `json:"outcome"`
						OptionID string `json:"optionId"`
					} `json:"outcome"`
				} `json:"result"`
			}
			_ = json.Unmarshal(in.Bytes(), &r)
			notify(map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "t1",
				"status":        "completed",
				"content":       []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "hi"}}},
			})
			text := r.ID + ":" + r.Result.Outcome.OptionID
			if mode != "" {
				text = mode + "|" + text
			}
			if prompts++; prompts > 1 {
				text = fmt.Sprintf("turn %d %s", prompts, text)
			}
			notify(map[string]any{"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{"type": "text", "text": text}})
			reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 3, "outputTokens": 2, "totalTokens": 5}})
		}
	}
}

// fakeCodexApp asks to approve a command and a file change in every turn.
func fakeCodexApp() {
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	notify := func(method string, params map[string]any) {
		params["threadId"] = "codex-thread"
		out.Encode(map[string]any{"method": method, "params": params})
	}
	// ask sends an approval request and returns the client's decision.
	ask := func(id any, method string, params map[string]any) string {
		out.Encode(map[string]any{"id": id, "method": method, "params": params})
		in.Scan()
		var r struct {
			Result struct {
				Decision string `json:"decision"`
			} `json:"result"`
		}
		_ = json.Unmarshal(in.Bytes(), &r)
		return r.Result.Decision
	}
	turns := 0
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ThreadID       string `json:"threadId"`
				ApprovalPolicy string `json:"approvalPolicy"`
				Sandbox        string `json:"sandbox"`
				Input          []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		reply := func(result any) { out.Encode(map[string]any{"id": m.ID, "result": result}) }
		switch m.Method {
		case "initialize":
			reply(map[string]any{"userAgent": "fake"})
		case "thread/start", "thread/resume":
			if (m.Params.ApprovalPolicy != "untrusted" && m.Params.ApprovalPolicy != "never") || m.Params.Sandbox != "workspace-write" ||
				(m.Method == "thread/resume") != (m.Params.ThreadID == "codex-thread") {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": "bad thread params"}})
				continue
			}
			reply(map[string]any{"thread": map[string]any{"id": "codex-thread"}})
		case "thread/compact/start":
			reply(map[string]any{})
			notify("item/started", map[string]any{"item": map[string]any{"type": "contextCompaction", "id": "k"}})
			notify("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "a", "text": "compacted"}})
			notify("turn/completed", map[string]any{"turn": map[string]any{"status": "completed"}})
		case "turn/start":
			turns++
			reply(map[string]any{"turn": map[string]any{"id": "t", "status": "inProgress"}})
			if m.Params.Input[0].Text == "fail" {
				notify("turn/completed", map[string]any{"turn": map[string]any{"status": "failed", "error": map[string]any{"message": "boom"}}})
				continue
			}
			notify("item/completed", map[string]any{"item": map[string]any{"type": "reasoning", "id": "r", "summary": []string{"pondering"}}})
			// Another thread's output is not part of this session.
			out.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "other",
				"item": map[string]any{"type": "agentMessage", "id": "x", "text": "not mine"}}})
			notify("item/started", map[string]any{"item": map[string]any{"type": "commandExecution", "id": "c", "command": "echo hi"}})
			cmd := ask(7, "item/commandExecution/requestApproval", map[string]any{"threadId": "codex-thread", "itemId": "c", "command": "echo hi", "cwd": "/w", "reason": nil})
			notify("item/completed", map[string]any{"item": map[string]any{"type": "commandExecution", "id": "c", "command": "echo hi"}})
			notify("item/started", map[string]any{"item": map[string]any{"type": "fileChange", "id": "f",
				"changes": []any{map[string]any{"path": "/w/a.txt", "kind": map[string]any{"type": "add"}, "diff": "+a"}}}})
			file := ask("f-1", "item/fileChange/requestApproval", map[string]any{"threadId": "codex-thread", "itemId": "f"})
			notify("item/completed", map[string]any{"item": map[string]any{"type": "fileChange", "id": "f"}})
			text := cmd + ":" + file
			if turns > 1 {
				text = fmt.Sprintf("turn %d %s", turns, text)
			}
			notify("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "a", "text": text}})
			notify("thread/tokenUsage/updated", map[string]any{"tokenUsage": map[string]any{
				"total": map[string]any{"inputTokens": 3 * turns, "outputTokens": 2 * turns, "cachedInputTokens": turns, "totalTokens": 5 * turns}}})
			notify("turn/completed", map[string]any{"turn": map[string]any{"status": "completed"}})
		}
	}
}

func TestCodexAskMode(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "codex")
	c := &Codex{Path: os.Args[0]}
	for _, tc := range []struct {
		allow    bool
		nativeID string
		want     string
	}{
		{true, "", "accept:accept"},
		{false, "codex-thread", "decline:decline"}, // resumes an existing thread
	} {
		var asked []PermissionRequest
		var events []string
		req := Request{Prompt: "say hi", WorkDir: t.TempDir(), PermissionMode: PermissionAsk, NativeSessionID: tc.nativeID,
			Approve: func(ctx context.Context, r PermissionRequest) PermissionDecision {
				asked = append(asked, r)
				return PermissionDecision{Allow: tc.allow}
			}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := c.Run(ctx, req, func(e Event) { events = append(events, string(e.Type)) })
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if len(asked) != 2 || asked[0].Tool != "shell" || asked[0].Title != "echo hi" || string(asked[0].Input) != `{"command":"echo hi","cwd":"/w"}` {
			t.Fatalf("command permission request = %+v", asked)
		}
		if asked[1].Tool != "file_change" || asked[1].Title != "/w/a.txt" || !strings.Contains(string(asked[1].Input), `"diff":"+a"`) {
			t.Fatalf("file change permission request = %+v", asked[1])
		}
		if res.Text != tc.want || res.IsError || res.NativeSessionID != "codex-thread" || res.Usage == nil || res.Usage.TotalTokens != 5 {
			t.Fatalf("result = %+v, want %q", res, tc.want)
		}
		if got, want := strings.Join(events, ","), "session,thinking,tool_use,tool_result,tool_use,tool_result,text,result"; got != want {
			t.Fatalf("events = %s, want %s", got, want)
		}
	}
}

func TestCodexAskModeFailedTurn(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "codex")
	c := &Codex{Path: os.Args[0]}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var events []string
	res, err := c.Run(ctx, Request{Prompt: "fail", WorkDir: t.TempDir(), PermissionMode: PermissionAsk},
		func(e Event) { events = append(events, string(e.Type)+":"+e.Text) })
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Text != "boom" || strings.Join(events, ",") != "session:,error:boom" {
		t.Fatalf("result = %+v, events = %v", res, events)
	}
}

// One app server handles all inputs; usage is reported per input.
func TestCodexProcessReuse(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "codex")
	c := &Codex{Path: os.Args[0]}
	req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAsk,
		Approve: func(context.Context, PermissionRequest) PermissionDecision { return PermissionDecision{Allow: true} }}
	p, err := c.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	got := sendAll(t, p, req, "one", "two")
	if want := "accept:accept|turn 2 accept:accept"; strings.Join(got, "|") != want {
		t.Fatalf("results = %q, want %q (one process for all inputs)", got, want)
	}
	req.Prompt = "three"
	res, err := p.Send(context.Background(), req, func(Event) {})
	if err != nil || res.Usage == nil || res.Usage.TotalTokens != 5 || res.Usage.CachedTokens != 1 {
		t.Fatalf("third input: %+v, %v (usage must be per input)", res, err)
	}
}

func TestClaudeAskMode(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "claude")
	c := &Claude{Path: os.Args[0]}
	for _, allow := range []bool{true, false} {
		var asked PermissionRequest
		req := Request{Prompt: "list files", WorkDir: t.TempDir(), PermissionMode: PermissionAsk,
			Approve: func(ctx context.Context, r PermissionRequest) PermissionDecision {
				asked = r
				return PermissionDecision{Allow: allow, Message: "nope"}
			}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := c.Run(ctx, req, func(Event) {})
		cancel()
		if err != nil {
			t.Fatalf("allow=%v: %v", allow, err)
		}
		if asked.Tool != "Bash" || string(asked.Input) != `{"command":"ls"}` {
			t.Fatalf("permission request = %+v", asked)
		}
		want := `r1:deny:nope`
		if allow {
			want = `r1:allow::{"command":"ls"}`
		}
		if res.Text != want || res.NativeSessionID != "claude-sess" {
			t.Fatalf("allow=%v: result %+v, want text %q", allow, res, want)
		}
	}
}

func TestACPAskMode(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "acp")
	a := &Antigravity{Path: os.Args[0]}
	for _, tc := range []struct {
		allow    bool
		nativeID string
		want     string
	}{
		{true, "", "p1:yes"},
		{false, "acp-sess", "p1:no"}, // resumes an existing session
	} {
		var asked PermissionRequest
		var events []string
		req := Request{Prompt: "say hi", WorkDir: t.TempDir(), PermissionMode: PermissionAsk, NativeSessionID: tc.nativeID,
			Approve: func(ctx context.Context, r PermissionRequest) PermissionDecision {
				asked = r
				return PermissionDecision{Allow: tc.allow}
			}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := a.Run(ctx, req, func(e Event) { events = append(events, string(e.Type)) })
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if asked.Tool != "run_command" || asked.Title != "echo hi" || string(asked.Input) != `{"CommandLine":"echo hi"}` {
			t.Fatalf("permission request = %+v", asked)
		}
		if res.Text != tc.want || res.NativeSessionID != "acp-sess" || res.Usage == nil || res.Usage.TotalTokens != 5 {
			t.Fatalf("result = %+v, want %q", res, tc.want)
		}
		if got := strings.Join(events, ","); !strings.Contains(got, "tool_use,tool_result,text,result") {
			t.Fatalf("events = %s", got)
		}
	}
}

func TestAskModeDeniesWhenCanceled(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "acp")
	a := &Antigravity{Path: os.Args[0]}
	ctx, cancel := context.WithCancel(context.Background())
	req := Request{Prompt: "x", WorkDir: t.TempDir(), PermissionMode: PermissionAsk,
		Approve: func(ctx context.Context, r PermissionRequest) PermissionDecision {
			cancel() // nobody answers; the input is canceled
			<-ctx.Done()
			return PermissionDecision{}
		}}
	done := make(chan error, 1)
	go func() { _, err := a.Run(ctx, req, func(Event) {}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("canceled ask-mode run did not stop")
	}
}

func TestACPAcceptEditsMode(t *testing.T) {
	// Non-ask modes still run over ACP: the session mode is set first,
	// thinking is streamed, and permission requests are denied.
	t.Setenv("UNIHARNESS_FAKE", "acp")
	a := &Antigravity{Path: os.Args[0]}
	var evs []Event
	req := Request{Prompt: "say hi", WorkDir: t.TempDir(), PermissionMode: PermissionAcceptEdits}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := a.Run(ctx, req, func(e Event) { evs = append(evs, e) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "accept-edits|p1:no" {
		t.Fatalf("result = %q, want accept-edits|p1:no", res.Text)
	}
	var thinking, tool string
	for _, e := range evs {
		switch e.Type {
		case EventThinking:
			thinking += e.Text
		case EventToolUse:
			tool = e.Tool + " " + e.Text
		}
	}
	if thinking != "pondering" || tool != "run_command echo hi" {
		t.Fatalf("thinking = %q, tool = %q", thinking, tool)
	}
}

// sendAll sends inputs to p one after another and returns the results' text.
func sendAll(t *testing.T, p Process, req Request, inputs ...string) []string {
	t.Helper()
	var out []string
	for _, in := range inputs {
		req.Prompt = in
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := p.Send(ctx, req, func(Event) {})
		cancel()
		if err != nil {
			t.Fatalf("input %q: %v", in, err)
		}
		out = append(out, res.Text)
	}
	return out
}

func TestClaudeProcessReuse(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "claude")
	c := &Claude{Path: os.Args[0]}
	req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAsk,
		Approve: func(context.Context, PermissionRequest) PermissionDecision { return PermissionDecision{Allow: true} }}
	p, err := c.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	got := sendAll(t, p, req, "one", "two")
	want := []string{`r1:allow::{"command":"ls"}`, `turn 2 r1:allow::{"command":"ls"}`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("results = %q, want %q (one process for both inputs)", got, want)
	}

	// The process dies in the middle of an input: the input fails and the
	// process is gone.
	req.Prompt = "exit"
	if _, err := p.Send(context.Background(), req, func(Event) {}); err == nil || !strings.Contains(err.Error(), "code 2") {
		t.Fatalf("err = %v, want exit code 2", err)
	}
	select {
	case <-p.Exited():
	case <-time.After(5 * time.Second):
		t.Fatal("process not reaped")
	}
	if _, err := p.Send(context.Background(), req, func(Event) {}); err == nil {
		t.Fatal("Send on an exited process succeeded")
	}
}

func TestClaudeProcessCancel(t *testing.T) {
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 300 * time.Millisecond
	t.Setenv("UNIHARNESS_FAKE", "claude")
	c := &Claude{Path: os.Args[0]}
	req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAcceptEdits, Prompt: "hang"}
	p, err := c.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.Send(ctx, req, func(Event) {}); err != context.DeadlineExceeded {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	select {
	case <-p.Exited():
	case <-time.After(5 * time.Second):
		t.Fatal("canceled process was not stopped")
	}
}

func TestACPProcessReuse(t *testing.T) {
	t.Setenv("UNIHARNESS_FAKE", "acp")
	a := &Antigravity{Path: os.Args[0]}
	req := Request{WorkDir: t.TempDir(), PermissionMode: PermissionAsk,
		Approve: func(context.Context, PermissionRequest) PermissionDecision { return PermissionDecision{Allow: true} }}
	p, err := a.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	got := sendAll(t, p, req, "one", "two", "three")
	want := []string{"p1:yes", "turn 2 p1:yes", "turn 3 p1:yes"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("results = %q, want %q (one process for all inputs)", got, want)
	}
}
