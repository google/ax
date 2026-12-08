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

package defaultagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TaskLifecycle bridges sandboxed Agent sessions to AX Tasks on Agent Substrate.
type TaskLifecycle interface {
	EnsureAndResumeTask(ctx context.Context, task *v1alpha1.Task) error
	SuspendTask(ctx context.Context, atespace, name string) error
	DeleteTask(ctx context.Context, atespace, name string) error
	ExecInTask(ctx context.Context, atespace, name string, req *runnerexec.Request, onChunk func(runnerexec.Chunk)) (*controller.ExecResult, error)
}

// WithTaskLifecycle enables sandboxed Agent execution via AX Tasks.
func WithTaskLifecycle(tl TaskLifecycle) Option {
	return func(s *Server) { s.tasks = tl }
}

// agentTaskName derives a deterministic, Kubernetes-short-name-safe backing
// Task name for a sandboxed Agent session.
func agentTaskName(agentName, sessionID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(agentName) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case unicode.IsSpace(r) || r == '_' || r == '.':
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "agent"
	}
	if len(slug) > 36 {
		slug = strings.TrimRight(slug[:36], "-")
	}
	shortID := strings.ReplaceAll(strings.ToLower(sessionID), "-", "")
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	return fmt.Sprintf("ag-%s-%s", slug, shortID)
}

// harnessEnvelope matches kube-agents coreagentwire.Envelope on stdin.
type harnessEnvelope struct {
	Message      string            `json:"message"`
	Session      string            `json:"session,omitempty"`
	History      []json.RawMessage `json:"history,omitempty"`
	Policy       map[string]any    `json:"policy,omitempty"`
	Instructions []string          `json:"instructions,omitempty"`
	MaxTurns     int               `json:"max_turns,omitempty"`
}

// harnessEvent matches one JSONL line emitted on stdout by core-agent-harness.
type harnessEvent struct {
	Type    string          `json:"type"`
	Session string          `json:"session,omitempty"`
	Model   string          `json:"model,omitempty"`
	Text    string          `json:"text,omitempty"`
	ID      string          `json:"id,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	Failed  bool            `json:"failed,omitempty"`
	Error   string          `json:"error,omitempty"`
	Reason  string          `json:"reason,omitempty"`
	Usage   *struct {
		Input    int64 `json:"input"`
		Output   int64 `json:"output"`
		Cached   int64 `json:"cached,omitempty"`
		Thoughts int64 `json:"thoughts,omitempty"`
	} `json:"usage,omitempty"`
	Event json.RawMessage `json:"event,omitempty"`
}

type sandboxTurnResult struct {
	output        string
	events        []*v1alpha1.Event
	usage         *v1alpha1.Usage
	historyEvents []json.RawMessage
	resetHistory  bool
}

func (s *Server) buildBackingTask(atespace, taskName, sessionID string, agent *v1alpha1.Agent) *v1alpha1.Task {
	spec := agent.GetSpec()
	taskSpec := &v1alpha1.TaskSpec{
		Profile:   proto.CloneOf(spec.GetProfile()),
		Workspace: proto.CloneOf(spec.GetWorkspace()),
		Gateway:   proto.CloneOf(spec.GetGateway()),
		Debug:     spec.GetDebug(),
		SessionId: sessionID,
	}
	for _, e := range spec.GetEnv() {
		taskSpec.Env = append(taskSpec.Env, proto.CloneOf(e))
	}
	if boot := extractStringSlice(spec.GetConfig().AsMap(), "bootstrapCommands"); len(boot) > 0 {
		taskSpec.Commands = boot
	}
	return &v1alpha1.Task{
		ApiVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.KindTask,
		Metadata: &v1alpha1.ObjectMeta{
			Name:     taskName,
			Atespace: atespace,
			Labels: map[string]string{
				"ax.io/agent":   agent.GetMetadata().GetName(),
				"ax.io/session": sessionID,
			},
		},
		Spec: taskSpec,
	}
}

func (s *Server) runSandboxedTurn(ctx context.Context, rec *store.SessionRecord, resolved *Agent) (*sandboxTurnResult, error) {
	if s.tasks == nil {
		return nil, status.Error(codes.FailedPrecondition, "sandboxed agent execution is not configured on this server")
	}
	agent := resolved.Resource
	atespace := rec.Session.GetAgent().GetAtespace()
	sessionID := rec.Session.GetId()
	taskName := rec.Session.GetTaskName()
	if taskName == "" {
		taskName = agentTaskName(agent.GetMetadata().GetName(), sessionID)
		rec.Session.TaskName = taskName
	}

	task := s.buildBackingTask(atespace, taskName, sessionID, agent)
	if err := s.tasks.EnsureAndResumeTask(ctx, task); err != nil {
		return nil, status.Errorf(codes.Internal, "preparing sandbox task %q: %v", taskName, err)
	}

	spec := agent.GetSpec()
	cmd := append([]string(nil), spec.GetCommands()...)
	if len(cmd) == 0 {
		modelName := resolved.Model
		if modelName == "" {
			modelName = "gemini-3-flash-preview"
		}
		cmd = []string{"core-agent-harness", "--model", modelName}
	}

	envJSON, err := buildHarnessEnvelope(rec, resolved, cmd)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "building harness envelope: %v", err)
	}

	execReq := &runnerexec.Request{
		Command: cmd,
		Stdin:   string(envJSON) + "\n",
	}
	if deadline := spec.GetLimits().GetActiveDeadlineSeconds(); deadline > 0 {
		execReq.TimeoutSeconds = int(deadline)
	}
	if waitURL, _ := spec.GetConfig().AsMap()["bootstrapReadyURL"].(string); waitURL != "" {
		execReq.WaitURL = waitURL
	}

	execRes, err := s.tasks.ExecInTask(ctx, atespace, taskName, execReq, nil)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "executing sandbox turn in task %q: %v", taskName, err)
	}

	return parseSandboxExecResult(execRes)
}

func buildHarnessEnvelope(rec *store.SessionRecord, resolved *Agent, cmd []string) ([]byte, error) {
	spec := resolved.Resource.GetSpec()
	cfgMap := spec.GetConfig().AsMap()

	var history []json.RawMessage
	for _, item := range rec.History.AsSlice() {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if m["type"] == "harness_event" {
			if raw, ok := m["raw"].(string); ok && raw != "" {
				history = append(history, json.RawMessage(raw))
			}
		}
	}

	var instructions []string
	if resolved.SystemInstruction != "" {
		instructions = append(instructions, resolved.SystemInstruction)
	}
	instructions = append(instructions, extractStringSlice(cfgMap, "instructions")...)
	if harnessCfg, ok := cfgMap["harness"].(map[string]any); ok {
		instructions = append(instructions, extractStringSlice(harnessCfg, "instructions")...)
	}

	var policy map[string]any
	if p, ok := cfgMap["policy"].(map[string]any); ok {
		policy = p
	} else if harnessCfg, ok := cfgMap["harness"].(map[string]any); ok {
		if p, ok := harnessCfg["policy"].(map[string]any); ok {
			policy = p
		}
	}
	if policy == nil && len(cmd) > 0 && strings.Contains(filepath.Base(cmd[0]), "core-agent-harness") {
		policy = map[string]any{
			"tools":             []string{"bash", "read_file", "read_many_files", "stat", "list_dir", "glob", "grep"},
			"any_shell_command": true,
		}
	}

	env := harnessEnvelope{
		Message:      rec.Session.GetLastResult().GetInput(),
		Session:      rec.Session.GetId(),
		History:      history,
		Policy:       policy,
		Instructions: instructions,
		MaxTurns:     int(spec.GetLimits().GetMaxTurns()),
	}
	return json.Marshal(env)
}

func parseSandboxExecResult(res *controller.ExecResult) (*sandboxTurnResult, error) {
	out := &sandboxTurnResult{}
	var textBuilder strings.Builder
	var thinkingBuilder strings.Builder
	sawHarness := false
	sawResult := false

	flushThinking := func() {
		if thinkingBuilder.Len() > 0 {
			out.events = append(out.events, &v1alpha1.Event{
				Type: &v1alpha1.Event_Thinking{Thinking: &v1alpha1.ThinkingEvent{Text: thinkingBuilder.String()}},
			})
			thinkingBuilder.Reset()
		}
	}
	flushText := func() {
		if textBuilder.Len() > 0 {
			out.events = append(out.events, &v1alpha1.Event{
				Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: textBuilder.String()}},
			})
			textBuilder.Reset()
		}
	}

	for _, line := range strings.Split(res.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var ev harnessEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "init":
			sawHarness = true
		case "thinking":
			sawHarness = true
			thinkingBuilder.WriteString(ev.Text)
		case "text":
			sawHarness = true
			flushThinking()
			textBuilder.WriteString(ev.Text)
		case "tool_call":
			sawHarness = true
			flushThinking()
			flushText()
			out.events = append(out.events, &v1alpha1.Event{
				Type: &v1alpha1.Event_ToolUse{ToolUse: &v1alpha1.ToolUseEvent{
					Tool: ev.Tool,
					Text: strings.TrimSpace(string(ev.Input)),
				}},
			})
		case "tool_result":
			sawHarness = true
			out.events = append(out.events, &v1alpha1.Event{
				Type: &v1alpha1.Event_ToolResult{ToolResult: &v1alpha1.ToolResultEvent{
					Tool: ev.Tool,
				}},
			})
		case "event":
			sawHarness = true
			if len(ev.Event) > 0 {
				if isHarnessHistoryBoundary(ev.Event) {
					out.resetHistory = true
					out.historyEvents = nil
				}
				out.historyEvents = append(out.historyEvents, ev.Event)
			}
		case "result":
			sawHarness = true
			sawResult = true
			flushThinking()
			if textBuilder.Len() > 0 {
				flushText()
			} else if ev.Text != "" {
				out.events = append(out.events, &v1alpha1.Event{
					Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: ev.Text}},
				})
			}
			out.output = ev.Text
			if ev.Usage != nil {
				out.usage = &v1alpha1.Usage{
					InputTokens:  ev.Usage.Input,
					OutputTokens: ev.Usage.Output,
					CachedTokens: ev.Usage.Cached,
					TotalTokens:  ev.Usage.Input + ev.Usage.Output,
				}
			}
			if ev.Failed {
				errMsg := ev.Error
				if errMsg == "" {
					errMsg = "sandbox agent harness reported failure"
				}
				if ev.Reason != "" {
					errMsg = fmt.Sprintf("%s (%s)", errMsg, ev.Reason)
				}
				return nil, status.Error(codes.Internal, errMsg)
			}
		}
	}
	flushThinking()
	flushText()

	if !sawHarness {
		if res.ExitCode != 0 {
			detail := strings.TrimSpace(res.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(res.Stdout)
			}
			if detail == "" {
				detail = res.Error
			}
			return nil, status.Errorf(codes.Internal, "sandbox command exited with code %d: %s", res.ExitCode, detail)
		}
		out.output = strings.TrimSpace(res.Stdout)
		if out.output != "" {
			out.events = append(out.events, &v1alpha1.Event{
				Type: &v1alpha1.Event_Output{Output: &v1alpha1.OutputEvent{Text: out.output}},
			})
		}
		return out, nil
	}

	if !sawResult && res.ExitCode != 0 {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = res.Error
		}
		return nil, status.Errorf(codes.Internal, "sandbox harness exited with code %d: %s", res.ExitCode, detail)
	}
	if out.output == "" {
		// Reconstruct from accumulated OutputEvents if result.text was empty.
		var sb strings.Builder
		for _, ev := range out.events {
			if o := ev.GetOutput(); o != nil {
				sb.WriteString(o.GetText())
			}
		}
		out.output = sb.String()
	}
	return out, nil
}

func isHarnessHistoryBoundary(raw json.RawMessage) bool {
	var ev struct {
		CustomMetadata map[string]any `json:"customMetadata"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return false
	}
	tag, _ := ev.CustomMetadata["compaction"].(string)
	return tag == "summary" || tag == "checkpoint"
}

func recordSandbox(rec *store.SessionRecord, now *timestamppb.Timestamp, res *sandboxTurnResult) error {
	result := rec.Session.GetLastResult()
	history := proto.CloneOf(rec.History)
	if history == nil || res.resetHistory {
		history = &structpb.ListValue{}
	}
	for _, raw := range res.historyEvents {
		v, err := structpb.NewStruct(map[string]any{
			"type": "harness_event",
			"raw":  string(raw),
		})
		if err != nil {
			return status.Errorf(codes.Internal, "encoding harness history event: %v", err)
		}
		history.Values = append(history.Values, structpb.NewStructValue(v))
	}
	rec.History = history
	for _, ev := range res.events {
		publish(rec, now, ev)
	}
	result.Output = res.output
	result.Usage = res.usage
	finish(rec, now, &v1alpha1.StatusEvent{
		Status: v1alpha1.Status_STATUS_COMPLETED,
		Usage:  res.usage,
	})
	return nil
}

func extractStringSlice(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) maybeAutoSuspend(atespace, taskName string) {
	if s.tasks == nil || taskName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.tasks.SuspendTask(ctx, atespace, taskName); err != nil {
		slog.Warn("auto-suspending sandbox task failed", "atespace", atespace, "task", taskName, "error", err)
	}
}
