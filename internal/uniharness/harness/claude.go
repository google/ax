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
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
)

// Claude wraps Anthropic's Claude Code CLI (`claude`) in headless print mode
// with streaming input, so one process handles all inputs of a session:
//
//	claude -p --output-format stream-json --verbose --input-format stream-json [--resume ID] [--model M]
//
// Each input is written to stdin as a stream-json user message and ends with
// a result line; the CLI then waits for the next message until stdin closes.
// With permission_mode "ask" it also uses the CLI's control protocol (the one
// the Claude Agent SDK uses for canUseTool): permission prompts arrive as
// control_request lines, answered with control_response lines on stdin:
//
//	claude ... --permission-prompt-tool stdio
//
// A compaction is the CLI's /compact command, sent as an input.
type Claude struct {
	// Path optionally overrides the binary location (default: "claude" on PATH).
	Path string
}

func (c *Claude) Name() string            { return "claude" }
func (c *Claude) DisplayName() string     { return "Claude Code" }
func (c *Claude) Binary() (string, error) { return lookBinary(c.Path, "claude") }

func (c *Claude) args(req Request) []string {
	// Claude Code omits thinking text in non-interactive runs unless the
	// display is set explicitly. Some providers still return it empty.
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--input-format", "stream-json",
		"--thinking-display", "summarized"}
	if req.NativeSessionID != "" {
		args = append(args, "--resume", req.NativeSessionID)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	switch req.PermissionMode {
	case PermissionAcceptEdits:
		args = append(args, "--permission-mode", "acceptEdits")
	case PermissionBypass:
		args = append(args, "--dangerously-skip-permissions")
	case PermissionAsk:
		args = append(args, "--permission-prompt-tool", "stdio")
	}
	return args
}

func (c *Claude) Run(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	return runOnce(ctx, c, req, emit)
}

func (c *Claude) Compact(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	return compactOnce(ctx, c, req, emit)
}

func (c *Claude) Start(req Request) (Process, error) {
	bin, err := c.Binary()
	if err != nil {
		return nil, err
	}
	args := c.args(req)
	cleanup := func() {}
	if len(req.MCPServers) > 0 {
		// MCP config may carry secrets (headers, env), so it goes into a
		// private temp file rather than onto the command line where other
		// local users could read it via ps.
		path, rm, err := writeTempJSON(req.MCPServers)
		if err != nil {
			return nil, err
		}
		cleanup = rm
		args = append(args, "--mcp-config", path)
	}
	p := &claudeParser{nativeID: req.NativeSessionID}
	if req.PermissionMode == PermissionAsk {
		p.approve = req.Approve
	}
	lp, err := startProcess(command{bin: bin, args: args, dir: req.WorkDir, env: req.Env}, p)
	if err != nil {
		cleanup()
		return nil, err
	}
	go func() { <-lp.Exited(); cleanup() }()
	return lp, nil
}

func writeTempJSON(servers map[string]MCPServer) (string, func(), error) {
	data, err := mcpConfigJSON(servers)
	if err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp("", "uniharness-mcp-*.json") // created with mode 0600
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.Remove(f.Name()) }
	if _, err := f.Write(data); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return f.Name(), cleanup, nil
}

type claudeParser struct {
	nativeID string
	tools    map[string]string
	texts    []string
	final    *Result

	in *stdinWriter
	// Set in permission_mode "ask".
	approve func(context.Context, PermissionRequest) PermissionDecision
	ctx     context.Context // the current input's; nil between inputs
}

func (p *claudeParser) attach(in *stdinWriter) { p.in = in }

// begin returns the input as a stream-json user message. The prompt never
// appears on the command line, so it can never be parsed as a flag.
func (p *claudeParser) begin(ctx context.Context, req Request) ([]byte, error) {
	p.texts, p.final, p.ctx = nil, nil, ctx
	prompt := req.Prompt
	if req.compact {
		prompt = "/compact"
	}
	return marshalLine(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": prompt},
		"parent_tool_use_id": nil,
		"session_id":         "default",
	})
}

func (p *claudeParser) done() bool   { return p.final != nil }
func (p *claudeParser) broken() bool { return false }

// claudeControl is a control_request from the CLI.
type claudeControl struct {
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	} `json:"request"`
}

// handleControl answers a control_request. Permission prompts are decided
// asynchronously so the output keeps being read while the client thinks.
func (p *claudeParser) handleControl(line []byte) {
	var c claudeControl
	if err := json.Unmarshal(line, &c); err != nil || p.in == nil {
		return
	}
	in, ctx, approve := p.in, p.ctx, p.approve
	respond := func(response map[string]any) {
		_ = in.writeJSON(map[string]any{"type": "control_response", "response": response})
	}
	if c.Request.Subtype != "can_use_tool" || approve == nil || ctx == nil {
		respond(map[string]any{"subtype": "error", "request_id": c.RequestID, "error": "unsupported control request"})
		return
	}
	go func() {
		d := approve(ctx, PermissionRequest{Tool: c.Request.ToolName, Input: c.Request.Input})
		decision := map[string]any{"behavior": "deny", "message": d.Message}
		if d.Allow {
			input := c.Request.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			decision = map[string]any{"behavior": "allow", "updatedInput": input}
		} else if d.Message == "" {
			decision["message"] = "Permission denied by the uniharness client."
		}
		respond(map[string]any{"subtype": "success", "request_id": c.RequestID, "response": decision})
	}()
}

type claudeLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Message   struct {
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
	Usage   *struct {
		InputTokens     int64 `json:"input_tokens"`
		OutputTokens    int64 `json:"output_tokens"`
		CacheReadTokens int64 `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

func (p *claudeParser) parseLine(line []byte) []Event {
	if bytes.Contains(line, []byte(`"control_request"`)) {
		var t struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &t) == nil && t.Type == "control_request" {
			p.handleControl(line)
			return nil
		}
	}
	var l claudeLine
	if err := json.Unmarshal(line, &l); err != nil {
		return nil
	}
	var out []Event
	if l.SessionID != "" && l.SessionID != p.nativeID {
		p.nativeID = l.SessionID
		out = append(out, Event{Type: EventSession, NativeID: l.SessionID})
	}
	switch l.Type {
	case "assistant":
		for _, c := range l.Message.Content {
			switch c.Type {
			case "text":
				p.texts = append(p.texts, c.Text)
				out = append(out, Event{Type: EventText, Text: c.Text})
			case "thinking":
				if c.Thinking != "" { // empty when the provider redacts it
					out = append(out, Event{Type: EventThinking, Text: c.Thinking})
				}
			case "tool_use":
				if c.ID != "" {
					if p.tools == nil {
						p.tools = make(map[string]string)
					}
					p.tools[c.ID] = c.Name
				}
				out = append(out, Event{Type: EventToolUse, CallID: c.ID, Tool: c.Name, Text: toolSummary(c.Input)})
			}
		}
	case "user":
		for _, c := range l.Message.Content {
			if c.Type == "tool_result" {
				tool := p.tools[c.ToolUseID]
				delete(p.tools, c.ToolUseID)
				out = append(out, Event{Type: EventToolDone, CallID: c.ToolUseID, Tool: tool, IsError: c.IsError})
			}
		}
	case "result":
		r := Result{NativeSessionID: p.nativeID, Text: l.Result, IsError: l.IsError || l.Subtype != "success"}
		if l.Usage != nil {
			r.Usage = &Usage{
				InputTokens:  l.Usage.InputTokens,
				OutputTokens: l.Usage.OutputTokens,
				CachedTokens: l.Usage.CacheReadTokens,
				TotalTokens:  l.Usage.InputTokens + l.Usage.OutputTokens,
			}
		}
		p.final = &r
		out = append(out, Event{Type: EventResult, Text: r.Text, Usage: r.Usage})
	}
	return out
}

func (p *claudeParser) result() Result {
	if p.final != nil {
		return *p.final
	}
	return Result{NativeSessionID: p.nativeID, Text: strings.Join(p.texts, "\n")}
}
