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
	"sync"
)

// Codex wraps OpenAI's Codex CLI (`codex`). With permission_mode "ask" it
// runs Codex's app server, which asks its client for approvals and handles
// all inputs of a session in one process (see codexAppParser):
//
//	codex app-server [-c mcp_servers...]
//
// The other modes use the non-interactive `exec` mode, one process per input:
//
//	codex exec --json --skip-git-repo-check [-m M] [sandbox flags] -C DIR -- PROMPT
//	codex exec --json --skip-git-repo-check [...] -C DIR resume ID -- PROMPT
type Codex struct {
	// Path optionally overrides the binary location (default: "codex" on PATH).
	Path string
}

func (c *Codex) Name() string            { return "codex" }
func (c *Codex) DisplayName() string     { return "Codex" }
func (c *Codex) Binary() (string, error) { return lookBinary(c.Path, "codex") }

func (c *Codex) args(req Request) []string {
	args := []string{"exec", "--json", "--skip-git-repo-check"}
	if req.Model != "" {
		args = append(args, "-m", req.Model)
	}
	switch req.PermissionMode {
	case PermissionAcceptEdits:
		// `codex exec` never asks for approval; the sandbox limits writes to
		// the workdir. (--full-auto meant the same and was removed from Codex.)
		args = append(args, "--sandbox", "workspace-write")
	case PermissionBypass:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	if req.WorkDir != "" {
		args = append(args, "-C", req.WorkDir)
	}
	// TODO(security): Codex only accepts MCP servers as -c overrides, so any
	// secrets in headers/env are visible in the local process list.
	args = append(args, codexMCPOverrides(req.MCPServers)...)
	if req.NativeSessionID != "" {
		args = append(args, "resume", req.NativeSessionID)
	}
	// "--" guarantees the prompt is treated as a positional argument even if
	// it starts with a dash.
	return append(args, "--", req.Prompt)
}

func (c *Codex) Run(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	if req.PermissionMode == PermissionAsk {
		return runOnce(ctx, c, req, emit)
	}
	bin, err := c.Binary()
	if err != nil {
		return Result{}, err
	}
	return runCommand(ctx, command{bin: bin, args: c.args(req), dir: req.WorkDir, env: req.Env},
		&codexParser{nativeID: req.NativeSessionID}, emit)
}

// Compact uses the app server in every permission mode: `codex exec` has no
// way to compact a conversation.
func (c *Codex) Compact(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	p, err := c.startApp(req)
	if err != nil {
		return Result{}, err
	}
	defer p.Close()
	return p.Compact(ctx, req, emit)
}

// Start launches the app server for permission_mode "ask". In the other
// modes there is no process to keep: every input runs `codex exec`.
func (c *Codex) Start(req Request) (Process, error) {
	if _, err := c.Binary(); err != nil {
		return nil, err
	}
	if req.PermissionMode != PermissionAsk {
		return &codexExec{c: c, exited: make(chan struct{})}, nil
	}
	return c.startApp(req)
}

// startApp launches the app server for the session described by req.
func (c *Codex) startApp(req Request) (Process, error) {
	bin, err := c.Binary()
	if err != nil {
		return nil, err
	}
	// TODO(security): as with `codex exec`, MCP servers are -c overrides.
	args := append([]string{"app-server"}, codexMCPOverrides(req.MCPServers)...)
	lp, err := startProcess(command{bin: bin, args: args, dir: req.WorkDir, env: req.Env}, newCodexAppParser(req))
	if err != nil {
		return nil, err
	}
	return lp, nil
}

// codexExec is the Process of a Codex session that runs `codex exec` for
// every input.
type codexExec struct {
	c      *Codex
	exited chan struct{}
	once   sync.Once
}

func (e *codexExec) Send(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	return e.c.Run(ctx, req, emit)
}
func (e *codexExec) Compact(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	return e.c.Compact(ctx, req, emit)
}
func (e *codexExec) Exited() <-chan struct{} { return e.exited }
func (e *codexExec) Close()                  { e.once.Do(func() { close(e.exited) }) }

func codexItemFailed(status string, exitCode *int, errRaw json.RawMessage) bool {
	return status == "failed" || (exitCode != nil && *exitCode != 0) || (len(errRaw) > 0 && string(errRaw) != "null")
}

type codexParser struct {
	nativeID string
	lastMsg  string
	usage    *Usage
	failed   bool
}

type codexLine struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     *struct {
		ID       string          `json:"id"`
		Type     string          `json:"type"`
		Status   string          `json:"status"`
		ExitCode *int            `json:"exit_code"`
		Error    json.RawMessage `json:"error"`
		Text     string          `json:"text"`
		Command  string          `json:"command"`
		Tool     string          `json:"tool"`
		Server   string          `json:"server"`
		Query    string          `json:"query"`
		Message  string          `json:"message"`
	} `json:"item"`
	Usage *struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (p *codexParser) parseLine(line []byte) []Event {
	var l codexLine
	if err := json.Unmarshal(line, &l); err != nil {
		return nil
	}
	switch l.Type {
	case "thread.started":
		if l.ThreadID != "" {
			p.nativeID = l.ThreadID
			return []Event{{Type: EventSession, NativeID: l.ThreadID}}
		}
	case "item.started":
		if l.Item == nil {
			return nil
		}
		switch l.Item.Type {
		case "command_execution":
			return []Event{{Type: EventToolUse, CallID: l.Item.ID, Tool: "shell", Text: l.Item.Command}}
		case "mcp_tool_call":
			return []Event{{Type: EventToolUse, CallID: l.Item.ID, Tool: l.Item.Server + "." + l.Item.Tool}}
		case "web_search":
			return []Event{{Type: EventToolUse, CallID: l.Item.ID, Tool: "web_search", Text: l.Item.Query}}
		}
	case "item.completed":
		if l.Item == nil {
			return nil
		}
		isErr := codexItemFailed(l.Item.Status, l.Item.ExitCode, l.Item.Error)
		switch l.Item.Type {
		case "agent_message":
			p.lastMsg = l.Item.Text
			return []Event{{Type: EventText, Text: l.Item.Text}}
		case "reasoning":
			return []Event{{Type: EventThinking, Text: l.Item.Text}}
		case "command_execution":
			return []Event{{Type: EventToolDone, CallID: l.Item.ID, Tool: "shell", IsError: isErr}}
		case "mcp_tool_call":
			return []Event{{Type: EventToolDone, CallID: l.Item.ID, Tool: l.Item.Server + "." + l.Item.Tool, IsError: isErr}}
		case "web_search":
			return []Event{{Type: EventToolDone, CallID: l.Item.ID, Tool: "web_search", IsError: isErr}}
		case "file_change":
			return []Event{{Type: EventToolUse, CallID: l.Item.ID, Tool: "file_change"}}
		case "error":
			return []Event{{Type: EventError, Text: l.Item.Message}}
		}
	case "turn.completed":
		if l.Usage != nil {
			p.usage = &Usage{
				InputTokens:  l.Usage.InputTokens,
				OutputTokens: l.Usage.OutputTokens,
				CachedTokens: l.Usage.CachedInputTokens,
				TotalTokens:  l.Usage.InputTokens + l.Usage.OutputTokens,
			}
		}
		return []Event{{Type: EventResult, Text: p.lastMsg, Usage: p.usage}}
	case "turn.failed":
		p.failed = true
		msg := ""
		if l.Error != nil {
			msg = l.Error.Message
		}
		return []Event{{Type: EventError, Text: msg}}
	case "error":
		return []Event{{Type: EventError, Text: l.Message}}
	}
	return nil
}

func (p *codexParser) result() Result {
	return Result{NativeSessionID: p.nativeID, Text: p.lastMsg, Usage: p.usage, IsError: p.failed}
}
