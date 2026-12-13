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
	"encoding/json"
	"strings"
)

// codexAppParser drives `codex app-server`, Codex's JSON-RPC server over
// stdio (one message per line, without the "jsonrpc" field). uniharness uses it
// for permission_mode "ask": unlike `codex exec`, it sends approval requests
// to its client. The handshake runs once per process:
//
//	initialize → initialized → thread/start (or thread/resume)
//
// and then every input is one turn/start call, which ends with a
// turn/completed notification. A compaction is a thread/compact/start call,
// which runs as a turn too. `codex exec` cannot compact, so uniharness uses the
// app server for compactions in every permission mode.
//
// The server's approval requests are answered through Request.Approve.
// Without an Approve callback they are declined.
type codexAppParser struct {
	req      Request // session settings; Prompt is the current input's
	nativeID string  // Codex thread id
	in       *stdinWriter

	nextID  int
	pending map[int]string // request id → method
	ready   bool           // handshake done; turns can be started
	fatal   *Result        // the handshake failed; the process is unusable

	changes map[string]json.RawMessage // fileChange item id → its changes
	total   Usage                      // thread usage so far
	base    Usage                      // thread usage when the current input started

	// The current input.
	ctx       context.Context // nil between inputs
	prompting bool            // an input is waiting for or running a turn
	lastMsg   string
	final     *Result
}

func newCodexAppParser(req Request) *codexAppParser {
	return &codexAppParser{req: req, nativeID: req.NativeSessionID,
		pending: map[int]string{}, changes: map[string]json.RawMessage{}}
}

// Codex approval policy and sandbox for permission_mode "ask": commands that
// are not known to be safe and all file changes need approval, and what is
// approved still runs sandboxed to the working directory.
const (
	codexAskApproval = "untrusted"
	codexAskSandbox  = "workspace-write"
)

type codexAppMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (p *codexAppParser) attach(in *stdinWriter) {
	p.in = in
	p.call("initialize", map[string]any{
		"clientInfo": map[string]any{"name": "uniharness", "title": "uniharness", "version": "1"},
	})
}

// begin starts an input. The turn is started right away if the handshake is
// done, otherwise as soon as it completes.
func (p *codexAppParser) begin(ctx context.Context, req Request) ([]byte, error) {
	p.ctx, p.final, p.prompting = ctx, nil, true
	p.lastMsg, p.base = "", p.total
	p.req.Prompt, p.req.compact = req.Prompt, req.compact
	if p.fatal != nil {
		r := *p.fatal
		p.final = &r
		return nil, nil
	}
	if !p.ready {
		return nil, nil
	}
	return p.turnLine()
}

func (p *codexAppParser) done() bool   { return p.final != nil }
func (p *codexAppParser) broken() bool { return p.fatal != nil }

func (p *codexAppParser) request(method string, params any) ([]byte, error) {
	p.nextID++
	p.pending[p.nextID] = method
	return marshalLine(map[string]any{"id": p.nextID, "method": method, "params": params})
}

func (p *codexAppParser) call(method string, params any) {
	if b, err := p.request(method, params); err == nil {
		_ = p.in.writeRaw(b)
	}
}

func (p *codexAppParser) reply(id json.RawMessage, result any) {
	_ = p.in.writeJSON(map[string]any{"id": id, "result": result})
}

func (p *codexAppParser) turnLine() ([]byte, error) {
	if p.req.compact {
		return p.request("thread/compact/start", map[string]any{"threadId": p.nativeID})
	}
	return p.request("turn/start", map[string]any{
		"threadId": p.nativeID,
		"input":    []any{map[string]any{"type": "text", "text": p.req.Prompt}},
	})
}

func (p *codexAppParser) threadParams() map[string]any {
	params := map[string]any{"cwd": p.req.WorkDir, "approvalPolicy": codexAskApproval, "sandbox": codexAskSandbox}
	// A compaction of a session that runs `codex exec` keeps what its
	// permission mode means there: never ask.
	switch p.req.PermissionMode {
	case PermissionAcceptEdits:
		params["approvalPolicy"] = "never"
	case PermissionBypass:
		params["approvalPolicy"], params["sandbox"] = "never", "danger-full-access"
	}
	if p.req.Model != "" {
		params["model"] = p.req.Model
	}
	if p.nativeID != "" {
		params["threadId"] = p.nativeID
	}
	return params
}

// finish ends the current input with r.
func (p *codexAppParser) finish(r Result) {
	r.NativeSessionID = p.nativeID
	p.final = &r
	p.prompting = false
}

// fail records that the handshake failed. The current input, if any, ends
// with the error and so will any later one.
func (p *codexAppParser) fail(msg string) []Event {
	r := Result{IsError: true, Text: msg, NativeSessionID: p.nativeID}
	p.fatal = &r
	if !p.prompting {
		return nil
	}
	p.finish(r)
	return []Event{{Type: EventError, Text: msg}}
}

func (p *codexAppParser) parseLine(line []byte) []Event {
	var m codexAppMessage
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	switch {
	case m.Method != "" && len(m.ID) > 0: // request from Codex
		p.handleServerRequest(m)
		return nil
	case m.Method != "":
		return p.handleNotification(m)
	default: // response to one of our requests
		return p.handleResponse(m)
	}
}

func (p *codexAppParser) handleResponse(m codexAppMessage) []Event {
	var id int
	if json.Unmarshal(m.ID, &id) != nil {
		return nil
	}
	method := p.pending[id]
	delete(p.pending, id)
	errMsg := ""
	if m.Error != nil {
		errMsg = ": " + m.Error.Message
	}

	switch method {
	case "initialize":
		if m.Error != nil {
			return p.fail("initialize failed" + errMsg)
		}
		_ = p.in.writeJSON(map[string]any{"method": "initialized"})
		if p.nativeID != "" {
			p.call("thread/resume", p.threadParams())
		} else {
			p.call("thread/start", p.threadParams())
		}
	case "thread/start", "thread/resume":
		var r struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if m.Error != nil || json.Unmarshal(m.Result, &r) != nil || r.Thread.ID == "" {
			if method == "thread/resume" {
				return p.fail("could not resume session" + errMsg)
			}
			return p.fail("thread/start failed" + errMsg)
		}
		p.nativeID, p.ready = r.Thread.ID, true
		if p.prompting {
			if b, err := p.turnLine(); err == nil {
				_ = p.in.writeRaw(b)
			}
		}
		return []Event{{Type: EventSession, NativeID: r.Thread.ID}}
	case "turn/start", "thread/compact/start":
		if m.Error != nil {
			p.finish(Result{IsError: true, Text: m.Error.Message})
			return []Event{{Type: EventError, Text: m.Error.Message}}
		}
	}
	return nil
}

// codexAppItem is a thread item, in the fields uniharness uses.
type codexAppItem struct {
	Type     string          `json:"type"`
	ID       string          `json:"id"`
	Status   string          `json:"status"`
	ExitCode *int            `json:"exitCode"`
	Error    json.RawMessage `json:"error"`
	Text     string          `json:"text"`
	Summary  []string        `json:"summary"`
	Content  json.RawMessage `json:"content"` // []string for reasoning items
	Command  string          `json:"command"`
	Server   string          `json:"server"`
	Tool     string          `json:"tool"`
	Query    string          `json:"query"`
	Changes  json.RawMessage `json:"changes"`
}

func (p *codexAppParser) handleNotification(m codexAppMessage) []Event {
	var n struct {
		ThreadID string        `json:"threadId"`
		Item     *codexAppItem `json:"item"`
		Turn     *struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
		TokenUsage *struct {
			Total struct {
				InputTokens       int64 `json:"inputTokens"`
				CachedInputTokens int64 `json:"cachedInputTokens"`
				OutputTokens      int64 `json:"outputTokens"`
				TotalTokens       int64 `json:"totalTokens"`
			} `json:"total"`
		} `json:"tokenUsage"`
	}
	if json.Unmarshal(m.Params, &n) != nil {
		return nil
	}
	if n.ThreadID != "" && n.ThreadID != p.nativeID {
		return nil // another thread, e.g. a subagent's
	}
	switch m.Method {
	case "item/started":
		if n.Item == nil {
			return nil
		}
		switch it := n.Item; it.Type {
		case "commandExecution":
			return []Event{{Type: EventToolUse, CallID: it.ID, Tool: "shell", Text: it.Command}}
		case "fileChange":
			p.changes[it.ID] = it.Changes
			return []Event{{Type: EventToolUse, CallID: it.ID, Tool: "file_change", Text: changedPaths(it.Changes)}}
		case "mcpToolCall":
			return []Event{{Type: EventToolUse, CallID: it.ID, Tool: it.Server + "." + it.Tool}}
		case "webSearch":
			return []Event{{Type: EventToolUse, CallID: it.ID, Tool: "web_search", Text: it.Query}}
		}
	case "item/completed":
		if n.Item == nil {
			return nil
		}
		switch it := n.Item; it.Type {
		case "agentMessage":
			if it.Text == "" {
				return nil
			}
			p.lastMsg = it.Text
			return []Event{{Type: EventText, Text: it.Text}}
		case "reasoning":
			text := strings.Join(it.Summary, "\n\n")
			if text == "" {
				var content []string
				_ = json.Unmarshal(it.Content, &content)
				text = strings.Join(content, "\n\n")
			}
			if text != "" {
				return []Event{{Type: EventThinking, Text: text}}
			}
		case "fileChange":
			delete(p.changes, it.ID)
			return []Event{{Type: EventToolDone, CallID: it.ID, Tool: "file_change", IsError: codexItemFailed(it.Status, it.ExitCode, it.Error)}}
		case "commandExecution":
			return []Event{{Type: EventToolDone, CallID: it.ID, Tool: "shell", IsError: codexItemFailed(it.Status, it.ExitCode, it.Error)}}
		case "mcpToolCall":
			return []Event{{Type: EventToolDone, CallID: it.ID, Tool: it.Server + "." + it.Tool, IsError: codexItemFailed(it.Status, it.ExitCode, it.Error)}}
		case "webSearch":
			return []Event{{Type: EventToolDone, CallID: it.ID, Tool: "web_search", IsError: codexItemFailed(it.Status, it.ExitCode, it.Error)}}
		}
	case "thread/tokenUsage/updated":
		if t := n.TokenUsage; t != nil {
			p.total = Usage{InputTokens: t.Total.InputTokens, OutputTokens: t.Total.OutputTokens,
				CachedTokens: t.Total.CachedInputTokens, TotalTokens: t.Total.TotalTokens}
		}
	case "turn/completed":
		if n.Turn == nil || !p.prompting {
			return nil
		}
		res := Result{Text: p.lastMsg, Usage: p.turnUsage()}
		if n.Turn.Status != "completed" {
			res.IsError = true
			msg := "turn " + n.Turn.Status
			if n.Turn.Error != nil && n.Turn.Error.Message != "" {
				msg = n.Turn.Error.Message
			}
			if res.Text == "" {
				res.Text = msg
			}
			p.finish(res)
			return []Event{{Type: EventError, Text: msg}}
		}
		p.finish(res)
		return []Event{{Type: EventResult, Text: res.Text, Usage: res.Usage}}
	}
	return nil
}

// turnUsage is the usage of the current input: Codex reports totals for the
// whole thread.
func (p *codexAppParser) turnUsage() *Usage {
	u := Usage{
		InputTokens:  p.total.InputTokens - p.base.InputTokens,
		OutputTokens: p.total.OutputTokens - p.base.OutputTokens,
		CachedTokens: p.total.CachedTokens - p.base.CachedTokens,
		TotalTokens:  p.total.TotalTokens - p.base.TotalTokens,
	}
	if u == (Usage{}) {
		return nil
	}
	return &u
}

// changedPaths lists the files of a fileChange item's changes.
func changedPaths(changes json.RawMessage) string {
	var cs []struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(changes, &cs)
	paths := make([]string, 0, len(cs))
	for _, c := range cs {
		paths = append(paths, c.Path)
	}
	return strings.Join(paths, ", ")
}

// handleServerRequest answers a request from Codex. Approval requests are
// decided asynchronously so the output keeps being read while the client
// thinks.
func (p *codexAppParser) handleServerRequest(m codexAppMessage) {
	var r struct {
		ItemID          string          `json:"itemId"`
		Command         *string         `json:"command"`
		Cwd             *string         `json:"cwd"`
		Reason          *string         `json:"reason"`
		Permissions     json.RawMessage `json:"permissions"`
		ServerName      string          `json:"serverName"`
		Message         string          `json:"message"`
		Mode            string          `json:"mode"`
		RequestedSchema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"requestedSchema"`
	}
	_ = json.Unmarshal(m.Params, &r)
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	input := map[string]any{}
	set := func(key string, v any) {
		switch x := v.(type) {
		case string:
			if x == "" {
				return
			}
		case json.RawMessage:
			if len(x) == 0 || string(x) == "null" {
				return
			}
		}
		input[key] = v
	}

	var pr PermissionRequest
	var allow, deny any
	switch m.Method {
	case "item/commandExecution/requestApproval":
		set("command", str(r.Command))
		set("cwd", str(r.Cwd))
		set("reason", str(r.Reason))
		pr = PermissionRequest{Tool: "shell", Title: str(r.Command)}
		allow, deny = map[string]any{"decision": "accept"}, map[string]any{"decision": "decline"}
	case "item/fileChange/requestApproval":
		changes := p.changes[r.ItemID]
		set("reason", str(r.Reason))
		set("changes", changes)
		pr = PermissionRequest{Tool: "file_change", Title: changedPaths(changes)}
		allow, deny = map[string]any{"decision": "accept"}, map[string]any{"decision": "decline"}
	case "item/permissions/requestApproval":
		set("cwd", str(r.Cwd))
		set("reason", str(r.Reason))
		set("permissions", r.Permissions)
		pr = PermissionRequest{Tool: "permissions", Title: str(r.Reason)}
		allow = map[string]any{"permissions": r.Permissions, "scope": "turn"}
		deny = map[string]any{"permissions": map[string]any{}}
	case "mcpServer/elicitation/request":
		// Codex asks to approve MCP tool calls with an elicitation that has
		// no fields. Elicitations that need user input are declined.
		deny = map[string]any{"action": "decline"}
		if r.Mode == "url" || len(r.RequestedSchema.Properties) > 0 {
			p.reply(m.ID, deny)
			return
		}
		set("server", r.ServerName)
		set("message", r.Message)
		pr = PermissionRequest{Tool: "mcp." + r.ServerName, Title: r.Message}
		allow = map[string]any{"action": "accept", "content": map[string]any{}}
	default:
		_ = p.in.writeJSON(map[string]any{"id": m.ID, "error": map[string]any{
			"code": -32601, "message": "method not supported by uniharness: " + m.Method}})
		return
	}
	pr.Input, _ = json.Marshal(input)

	ctx, approve := p.ctx, p.req.Approve
	if ctx == nil || approve == nil { // nobody can answer
		p.reply(m.ID, deny)
		return
	}
	go func() {
		if d := approve(ctx, pr); d.Allow && ctx.Err() == nil {
			p.reply(m.ID, allow)
			return
		}
		p.reply(m.ID, deny)
	}()
}

func (p *codexAppParser) result() Result {
	if p.final != nil {
		return *p.final
	}
	return Result{NativeSessionID: p.nativeID, Text: p.lastMsg}
}
