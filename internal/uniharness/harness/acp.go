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
	"os"
	"strings"
)

// acpParser drives an agent that speaks the Agent Client Protocol (ACP,
// https://agentclientprotocol.com) over stdio: JSON-RPC 2.0, one message per
// line. uniharness acts as the client. The handshake runs once per process,
// right after it starts (overlapping with the first input's arrival):
//
//	initialize → [authenticate] → session/new (or session/resume → session/load) →
//	[session/set_mode] → [session/set_model]
//
// and then every input is one session/prompt call. A compaction is the
// agent's /compact command, sent as a prompt. The agent exits when stdin
// closes.
//
// The agent's session/request_permission calls are answered through
// Request.Approve, which is what makes permission_mode "ask" work. Without
// an Approve callback they are denied.
type acpParser struct {
	req      Request // session settings; Prompt is the current input's
	nativeID string  // ACP session id
	mode     string  // ACP session mode to set before prompting, if any
	modeSet  bool
	in       *stdinWriter

	nextID    int
	pending   map[int]string // request id → method
	replaying bool           // session/load replays history; ignore it
	ready     bool           // handshake done; prompts can be sent
	fatal     *Result        // the handshake failed; the process is unusable

	// The current input.
	ctx       context.Context // nil between inputs
	prompting bool            // an input is waiting for or running session/prompt
	text      strings.Builder
	final     *Result
}

func newACPParser(req Request) *acpParser {
	return &acpParser{req: req, nativeID: req.NativeSessionID, pending: map[int]string{}}
}

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (p *acpParser) attach(in *stdinWriter) {
	p.in = in
	p.call("initialize", map[string]any{
		"protocolVersion": 1,
		// uniharness does not offer file system or terminal access to the agent;
		// the agent uses its own tools, gated by permission requests.
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	})
}

// begin starts an input. The prompt is sent right away if the handshake is
// done, otherwise as soon as it completes.
func (p *acpParser) begin(ctx context.Context, req Request) ([]byte, error) {
	p.ctx, p.final, p.prompting = ctx, nil, true
	p.text.Reset()
	p.req.Prompt, p.req.compact = req.Prompt, req.compact
	if p.fatal != nil {
		r := *p.fatal
		p.final = &r
		return nil, nil
	}
	if !p.ready {
		return nil, nil
	}
	return p.promptLine()
}

func (p *acpParser) done() bool   { return p.final != nil }
func (p *acpParser) broken() bool { return p.fatal != nil }

func (p *acpParser) request(method string, params any) ([]byte, error) {
	p.nextID++
	p.pending[p.nextID] = method
	return marshalLine(map[string]any{"jsonrpc": "2.0", "id": p.nextID, "method": method, "params": params})
}

func (p *acpParser) call(method string, params any) {
	if b, err := p.request(method, params); err == nil {
		_ = p.in.writeRaw(b)
	}
}

func (p *acpParser) reply(id json.RawMessage, result any) {
	_ = p.in.writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (p *acpParser) replyError(id json.RawMessage, code int, msg string) {
	_ = p.in.writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (p *acpParser) sessionParams() map[string]any {
	return map[string]any{"sessionId": p.nativeID, "cwd": p.req.WorkDir, "mcpServers": acpMCPServers(p.req.MCPServers)}
}

// finish ends the current input with r.
func (p *acpParser) finish(r Result) {
	r.NativeSessionID = p.nativeID
	p.final = &r
	p.prompting = false
}

// fail records that the handshake failed. The current input, if any, ends
// with the error and so will any later one.
func (p *acpParser) fail(msg string) []Event {
	r := Result{IsError: true, Text: msg, NativeSessionID: p.nativeID}
	p.fatal = &r
	if !p.prompting {
		return nil
	}
	p.finish(r)
	return []Event{{Type: EventError, Text: msg}}
}

func (p *acpParser) parseLine(line []byte) []Event {
	var m acpMessage
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	switch {
	case m.Method != "" && len(m.ID) > 0: // request from the agent
		p.handleAgentRequest(m)
		return nil
	case m.Method != "": // notification
		if m.Method == "session/update" && !p.replaying {
			return p.handleUpdate(m.Params)
		}
		return nil
	default: // response to one of our requests
		return p.handleResponse(m)
	}
}

func (p *acpParser) handleResponse(m acpMessage) []Event {
	var id int
	if json.Unmarshal(m.ID, &id) != nil {
		return nil
	}
	method := p.pending[id]
	delete(p.pending, id)
	failed := m.Error != nil

	switch method {
	case "initialize":
		if failed {
			return p.fail("initialize failed: " + m.Error.Message)
		}
		if methodID := p.authMethod(m.Result); methodID != "" {
			p.call("authenticate", map[string]any{"methodId": methodID})
			return nil
		}
		p.openSession()
	case "authenticate":
		if failed {
			return p.fail("authenticate failed: " + m.Error.Message)
		}
		p.openSession()
	case "session/resume":
		if failed { // older agents: fall back to load, which replays history
			p.replaying = true
			p.call("session/load", p.sessionParams())
			return nil
		}
		p.configure()
	case "session/load":
		p.replaying = false
		if failed {
			return p.fail("could not resume session: " + m.Error.Message)
		}
		p.configure()
	case "session/new":
		var r struct {
			SessionID string `json:"sessionId"`
		}
		if failed || json.Unmarshal(m.Result, &r) != nil || r.SessionID == "" {
			msg := "session/new failed"
			if failed {
				msg += ": " + m.Error.Message
			}
			return p.fail(msg)
		}
		p.nativeID = r.SessionID
		p.configure()
		return []Event{{Type: EventSession, NativeID: r.SessionID}}
	case "session/set_mode":
		// Setting the mode is best effort.
		p.modeSet = true
		p.configure()
	case "session/set_model":
		// Never send a prompt to a different model after an explicit choice.
		if failed {
			return p.fail("session/set_model failed: " + m.Error.Message)
		}
		p.handshakeDone()
	case "session/prompt":
		if failed {
			p.finish(Result{IsError: true, Text: m.Error.Message})
			return []Event{{Type: EventError, Text: m.Error.Message}}
		}
		var r struct {
			StopReason string `json:"stopReason"`
			Usage      *struct {
				InputTokens      int64 `json:"inputTokens"`
				OutputTokens     int64 `json:"outputTokens"`
				CachedReadTokens int64 `json:"cachedReadTokens"`
				TotalTokens      int64 `json:"totalTokens"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(m.Result, &r)
		res := Result{Text: strings.TrimRight(p.text.String(), "\n"), IsError: r.StopReason == "refusal"}
		if r.Usage != nil {
			res.Usage = &Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens,
				CachedTokens: r.Usage.CachedReadTokens, TotalTokens: r.Usage.TotalTokens}
		}
		p.finish(res)
		return []Event{{Type: EventResult, Text: res.Text, Usage: res.Usage}}
	}
	return nil
}

// openSession creates or resumes the ACP session once initialize (and any
// required authenticate step) has succeeded.
func (p *acpParser) openSession() {
	if p.nativeID != "" {
		p.call("session/resume", p.sessionParams())
	} else {
		p.call("session/new", map[string]any{"cwd": p.req.WorkDir, "mcpServers": acpMCPServers(p.req.MCPServers)})
	}
}

// authMethod picks an ACP authentication method to run after initialize when
// the agent advertises one matching the credentials in the environment.
func (p *acpParser) authMethod(initResult json.RawMessage) string {
	var r struct {
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	if json.Unmarshal(initResult, &r) != nil {
		return ""
	}
	for _, m := range r.AuthMethods {
		if m.ID == "gemini-api-key" && p.env("GEMINI_API_KEY") != "" {
			return m.ID
		}
	}
	return ""
}

func (p *acpParser) env(key string) string {
	if v, ok := p.req.Env[key]; ok {
		return v
	}
	return os.Getenv(key)
}

// configure applies the session mode and model, then completes the handshake.
func (p *acpParser) configure() {
	if p.mode != "" && !p.modeSet {
		p.call("session/set_mode", map[string]any{"sessionId": p.nativeID, "modeId": p.mode})
		return
	}
	if p.req.Model != "" {
		p.call("session/set_model", map[string]any{"sessionId": p.nativeID, "modelId": p.req.Model})
		return
	}
	p.handshakeDone()
}

// handshakeDone sends the prompt of an input that arrived during the handshake.
func (p *acpParser) handshakeDone() {
	p.ready = true
	if p.prompting {
		if b, err := p.promptLine(); err == nil {
			_ = p.in.writeRaw(b)
		}
	}
}

func (p *acpParser) promptLine() ([]byte, error) {
	prompt := p.req.Prompt
	if p.req.compact {
		prompt = "/compact"
	}
	return p.request("session/prompt", map[string]any{
		"sessionId": p.nativeID,
		"prompt":    []any{map[string]any{"type": "text", "text": prompt}},
	})
}

type acpToolCall struct {
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"` // Antigravity extension
	Title      string          `json:"title"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	RawInput   json.RawMessage `json:"rawInput"`
}

func (t acpToolCall) tool() string {
	switch {
	case t.Name != "":
		return t.Name
	case t.Kind != "":
		return t.Kind
	}
	return t.Title
}

func (p *acpParser) handleUpdate(params json.RawMessage) []Event {
	var u struct {
		Update struct {
			acpToolCall
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &u) != nil {
		return nil
	}
	up := u.Update
	var chunk struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	switch up.SessionUpdate {
	case "agent_message_chunk":
		if json.Unmarshal(up.Content, &chunk) == nil && chunk.Type == "text" && chunk.Text != "" {
			p.text.WriteString(chunk.Text)
			return []Event{{Type: EventText, Text: chunk.Text}}
		}
	case "agent_thought_chunk":
		if json.Unmarshal(up.Content, &chunk) == nil && chunk.Text != "" {
			return []Event{{Type: EventThinking, Text: chunk.Text}}
		}
	case "tool_call":
		text := toolSummary(up.RawInput)
		if text == "" {
			text = up.Title
		}
		return []Event{{Type: EventToolUse, CallID: up.ToolCallID, Tool: up.tool(), Text: text}}
	case "tool_call_update":
		if up.Status == "completed" || up.Status == "failed" {
			return []Event{{Type: EventToolDone, CallID: up.ToolCallID, Tool: up.tool(), IsError: up.Status == "failed"}}
		}
	}
	return nil
}

func (p *acpParser) handleAgentRequest(m acpMessage) {
	if m.Method != "session/request_permission" {
		p.replyError(m.ID, -32601, "method not supported by uniharness: "+m.Method)
		return
	}
	var r struct {
		ToolCall acpToolCall `json:"toolCall"`
		Options  []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(m.Params, &r); err != nil {
		p.replyError(m.ID, -32602, "invalid params")
		return
	}
	pick := func(kinds ...string) string {
		for _, k := range kinds {
			for _, o := range r.Options {
				if o.Kind == k {
					return o.OptionID
				}
			}
		}
		return ""
	}
	ctx, approve := p.ctx, p.req.Approve
	if ctx == nil { // not during an input: nobody can answer
		p.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		return
	}
	go func() {
		var d PermissionDecision // deny unless asked and allowed
		if approve != nil {
			d = approve(ctx, PermissionRequest{Tool: r.ToolCall.tool(), Title: r.ToolCall.Title, Input: r.ToolCall.RawInput})
		}
		option := pick("reject_once", "reject_always")
		if d.Allow {
			option = pick("allow_once", "allow_always")
		}
		if option == "" || ctx.Err() != nil {
			p.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			return
		}
		p.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": option}})
	}()
}

func (p *acpParser) result() Result {
	if p.final != nil {
		return *p.final
	}
	return Result{NativeSessionID: p.nativeID, Text: strings.TrimRight(p.text.String(), "\n")}
}
