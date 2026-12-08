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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	callAgentToolName = "call_agent"
	defaultMaxRounds  = 10
	maxSubAgentDepth  = 3
)

type subAgentDepthKey struct{}

func subAgentDepth(ctx context.Context) int {
	d, _ := ctx.Value(subAgentDepthKey{}).(int)
	return d
}

// buildSubAgentTools constructs the Gemini Interactions API function declaration
// for call_agent when an in-process agent declares spec.sub_agents.
func buildSubAgentTools(subs []SubAgentInfo) []any {
	if len(subs) == 0 {
		return nil
	}
	names := make([]string, 0, len(subs))
	var desc strings.Builder
	desc.WriteString("Delegate a question or task to an authorized child agent and return its response. Available agents:")
	for _, sub := range subs {
		names = append(names, sub.Name)
		desc.WriteString("\n- ")
		desc.WriteString(sub.Name)
		if sub.DisplayName != "" {
			desc.WriteString(" (")
			desc.WriteString(sub.DisplayName)
			desc.WriteString(")")
		}
		if sub.Description != "" {
			desc.WriteString(": ")
			desc.WriteString(sub.Description)
		}
	}
	return []any{
		map[string]any{
			"type":        "function",
			"name":        callAgentToolName,
			"description": desc.String(),
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_name": map[string]any{
						"type":        "string",
						"description": "The metadata.name of the authorized sub-agent to invoke.",
						"enum":        names,
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "The prompt or task to send to the sub-agent.",
					},
				},
				"required": []string{"agent_name", "prompt"},
			},
		},
	}
}

// extractFunctionCalls returns every function_call step in steps.
func extractFunctionCalls(steps []map[string]any) []map[string]any {
	var calls []map[string]any
	for _, step := range steps {
		if step["type"] == "function_call" {
			calls = append(calls, step)
		}
	}
	return calls
}

func addUsage(dst, src *v1alpha1.Usage) *v1alpha1.Usage {
	if src == nil {
		return dst
	}
	if dst == nil {
		return &v1alpha1.Usage{
			InputTokens:  src.GetInputTokens(),
			OutputTokens: src.GetOutputTokens(),
			CachedTokens: src.GetCachedTokens(),
			TotalTokens:  src.GetTotalTokens(),
		}
	}
	dst.InputTokens += src.GetInputTokens()
	dst.OutputTokens += src.GetOutputTokens()
	dst.CachedTokens += src.GetCachedTokens()
	dst.TotalTokens += src.GetTotalTokens()
	return dst
}

// runSubAgentCall executes one call_agent function call against an authorized
// child Agent through AgentService.Send and waits for its turn to finish.
func (s *Server) runSubAgentCall(ctx context.Context, parentAtespace string, allowed []SubAgentInfo, call map[string]any) map[string]any {
	callID, _ := call["id"].(string)
	name, _ := call["name"].(string)

	resultStep := func(text string) map[string]any {
		return map[string]any{
			"type":    "function_result",
			"name":    name,
			"call_id": callID,
			"result": []any{
				map[string]any{"type": "text", "text": text},
			},
		}
	}

	if name != callAgentToolName {
		return resultStep(fmt.Sprintf("error: unknown tool %q", name))
	}
	if subAgentDepth(ctx) >= maxSubAgentDepth {
		return resultStep("error: maximum sub-agent delegation depth exceeded")
	}

	args, _ := call["arguments"].(map[string]any)
	targetName, _ := args["agent_name"].(string)
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(targetName) == "" || strings.TrimSpace(prompt) == "" {
		return resultStep("error: both agent_name and prompt are required")
	}

	var matched *SubAgentInfo
	for i := range allowed {
		if allowed[i].Name == targetName {
			matched = &allowed[i]
			break
		}
	}
	if matched == nil {
		return resultStep(fmt.Sprintf("error: agent %q is not in this agent's authorized sub_agents list", targetName))
	}

	targetAtespace := matched.Atespace
	if targetAtespace == "" {
		targetAtespace = parentAtespace
	}

	childCtx := context.WithValue(ctx, subAgentDepthKey{}, subAgentDepth(ctx)+1)
	sess, err := s.Send(childCtx, &v1alpha1.SendRequest{
		Agent: &v1alpha1.AgentRef{
			Name:     matched.Name,
			Atespace: targetAtespace,
		},
		Input:          &v1alpha1.InputEvent{Text: prompt},
		PermissionMode: v1alpha1.PermissionMode_PERMISSION_MODE_BYPASS,
	})
	if err != nil {
		return resultStep(fmt.Sprintf("error calling agent %q: %v", matched.Name, err))
	}

	finalSess, err := s.waitForSessionIdle(childCtx, targetAtespace, sess.GetId())
	if err != nil {
		// Propagate cancellation to the child session cleanly.
		_, _ = s.Cancel(context.Background(), &v1alpha1.CancelRequest{
			Atespace:  targetAtespace,
			SessionId: sess.GetId(),
		})
		return resultStep(fmt.Sprintf("error waiting for agent %q: %v", matched.Name, err))
	}

	res := finalSess.GetLastResult()
	if res.GetStatus() != v1alpha1.Status_STATUS_COMPLETED {
		return resultStep(fmt.Sprintf("sub-agent %q failed (%s): %s", matched.Name, res.GetStatus().String(), res.GetError()))
	}
	out := res.GetOutput()
	if out == "" {
		out = "(sub-agent returned empty output)"
	}
	return resultStep(out)
}

func (s *Server) waitForSessionIdle(ctx context.Context, atespace, id string) (*v1alpha1.Session, error) {
	changed, stop := s.watch(sessionKey(atespace, id))
	defer stop()
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()

	for {
		rec, err := s.sessions.GetSession(ctx, atespace, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "child session %q disappeared", id)
		}
		if err != nil {
			return nil, err
		}
		if rec.Session.GetStatus() != v1alpha1.Status_STATUS_RUNNING {
			return rec.Session, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		case <-poll.C:
		}
	}
}

func formatFunctionCallSummary(call map[string]any) string {
	args, _ := call["arguments"].(map[string]any)
	if len(args) == 0 {
		return ""
	}
	if target, ok := args["agent_name"].(string); ok {
		prompt, _ := args["prompt"].(string)
		if len(prompt) > 200 {
			prompt = prompt[:200] + "..."
		}
		return fmt.Sprintf("agent=%s prompt=%q", target, prompt)
	}
	raw, _ := json.Marshal(args)
	return string(raw)
}
