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

// Package interactions defines the wire types and HTTP/SSE helpers for the
// subset of the Gemini Interactions API (v1beta) served by ax-server and
// uniharness.
//
// Only foreground agent interactions (background=false) with text input are
// supported. Field names and JSON encodings match the v1beta Interactions API
// so standard GenAI SDKs can call it directly.
package interactions

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// BasePath is the HTTP route prefix for the Interactions API.
	BasePath = "/v1beta/interactions"
	// MaxBodyBytes caps incoming CreateInteraction request bodies (inputs are
	// capped at 1 MiB; this leaves headroom for JSON framing and config).
	MaxBodyBytes = 2 << 20
	// MaxSSEEventBytes caps a single SSE frame read from an upstream server.
	MaxSSEEventBytes = 16 << 20
)

// Status is the lifecycle status of an Interaction.
type Status string

const (
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
)

// IsTerminal reports whether s is a supported terminal interaction status.
func (s Status) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

// StepType identifies a Step variant.
type StepType string

const (
	StepUserInput      StepType = "user_input"
	StepModelOutput    StepType = "model_output"
	StepThought        StepType = "thought"
	StepFunctionCall   StepType = "function_call"
	StepFunctionResult StepType = "function_result"
)

// SSE event_type values.
const (
	EventInteractionCreated   = "interaction.created"
	EventInteractionCompleted = "interaction.completed"
	EventStepStart            = "step.start"
	EventStepDelta            = "step.delta"
	EventStepStop             = "step.stop"
	EventError                = "error"
)

// Delta type values.
const (
	DeltaText           = "text"
	DeltaThoughtSummary = "thought_summary"
)

// AgentConfig type values.
const (
	AgentConfigDynamic     = "dynamic"
	AgentConfigAntigravity = "antigravity"
)

// CreateRequest is the JSON body of POST /v1beta/interactions.
type CreateRequest struct {
	Agent                 string          `json:"agent,omitempty"`
	AgentConfig           *AgentConfig    `json:"agent_config,omitempty"`
	Background            *bool           `json:"background,omitempty"`
	Input                 json.RawMessage `json:"input,omitempty"`
	PreviousInteractionID string          `json:"previous_interaction_id,omitempty"`
	Store                 *bool           `json:"store,omitempty"`
	Stream                *bool           `json:"stream,omitempty"`

	// Known Interactions API fields that are not supported yet. They are
	// decoded so callers get an explicit 400 instead of having them ignored.
	Model              string          `json:"model,omitempty"`
	ContinuationToken  string          `json:"continuation_token,omitempty"`
	Environment        json.RawMessage `json:"environment,omitempty"`
	GenerationConfig   json.RawMessage `json:"generation_config,omitempty"`
	ResponseFormat     json.RawMessage `json:"response_format,omitempty"`
	ResponseMimeType   string          `json:"response_mime_type,omitempty"`
	ResponseModalities json.RawMessage `json:"response_modalities,omitempty"`
	SafetySettings     json.RawMessage `json:"safety_settings,omitempty"`
	ServiceTier        string          `json:"service_tier,omitempty"`
	SystemInstruction  string          `json:"system_instruction,omitempty"`
	Tools              json.RawMessage `json:"tools,omitempty"`
	WebhookConfig      json.RawMessage `json:"webhook_config,omitempty"`
}

// ShouldStore reports whether the interaction should be persisted (default true).
func (r *CreateRequest) ShouldStore() bool {
	return r == nil || r.Store == nil || *r.Store
}

// ShouldStream reports whether the caller asked for an SSE stream (default false).
func (r *CreateRequest) ShouldStream() bool {
	return r != nil && r.Stream != nil && *r.Stream
}

// ValidateUnsupported rejects Interactions API fields that AX does not support.
func (r *CreateRequest) ValidateUnsupported() error {
	if r.Background != nil && *r.Background {
		return errors.New("background interactions are not supported yet")
	}
	if r.Model != "" {
		return errors.New("model interactions are not supported; set agent and pass model in agent_config")
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"continuation_token", r.ContinuationToken != ""},
		{"environment", hasJSONValue(r.Environment)},
		{"generation_config", hasJSONValue(r.GenerationConfig)},
		{"response_format", hasJSONValue(r.ResponseFormat)},
		{"response_mime_type", r.ResponseMimeType != ""},
		{"response_modalities", hasJSONValue(r.ResponseModalities)},
		{"safety_settings", hasJSONValue(r.SafetySettings)},
		{"service_tier", r.ServiceTier != ""},
		{"system_instruction", r.SystemInstruction != ""},
		{"tools", hasJSONValue(r.Tools)},
		{"webhook_config", hasJSONValue(r.WebhookConfig)},
	} {
		if f.set {
			return fmt.Errorf("%s is not supported", f.name)
		}
	}
	return nil
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}")) {
		return false
	}
	return true
}

// AgentConfig carries agent and (on ax-server) sandbox configuration.
//
// With type "dynamic", model, gateway, and resources are accepted.
// With type "antigravity", only model is accepted.
type AgentConfig struct {
	Type      string         `json:"type"`
	Model     string         `json:"model,omitempty"`
	Gateway   *GatewayConfig `json:"gateway,omitempty"`
	Resources *Resources     `json:"resources,omitempty"`
}

// GatewayConfig references an existing AX Gateway in the default atespace.
type GatewayConfig struct {
	Name string `json:"name"`
}

// Resources configures sandbox resource limits for a conversation's Task.
type Resources struct {
	Limits *ResourceList `json:"limits,omitempty"`
}

// ResourceList holds CPU and memory limits in AX Task quantity syntax.
type ResourceList struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// UnmarshalJSON strictly decodes AgentConfig and rejects unknown fields so
// misspelled or unsupported options fail loudly.
func (c *AgentConfig) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var disc struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &disc); err != nil {
		return fmt.Errorf("agent_config: %w", err)
	}
	switch disc.Type {
	case AgentConfigDynamic:
		type dynamic struct {
			Type      string         `json:"type"`
			Model     string         `json:"model,omitempty"`
			Gateway   *GatewayConfig `json:"gateway,omitempty"`
			Resources *Resources     `json:"resources,omitempty"`
		}
		var d dynamic
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			return fmt.Errorf("agent_config: %w", err)
		}
		*c = AgentConfig(d)
		return nil
	case AgentConfigAntigravity:
		var a struct {
			Type  string `json:"type"`
			Model string `json:"model,omitempty"`
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return fmt.Errorf("agent_config: %w", err)
		}
		*c = AgentConfig{Type: a.Type, Model: a.Model}
		return nil
	default:
		return fmt.Errorf("agent_config.type %q is not supported (want %q or %q)", disc.Type, AgentConfigDynamic, AgentConfigAntigravity)
	}
}

// Clone returns a deep copy of c, or nil when c is nil.
func (c *AgentConfig) Clone() *AgentConfig {
	if c == nil {
		return nil
	}
	out := &AgentConfig{Type: c.Type, Model: c.Model}
	if c.Gateway != nil {
		gw := *c.Gateway
		out.Gateway = &gw
	}
	if c.Resources != nil {
		res := &Resources{}
		if c.Resources.Limits != nil {
			lim := *c.Resources.Limits
			res.Limits = &lim
		}
		out.Resources = res
	}
	return out
}

// ExtractInputText extracts a plain-text prompt from an Interactions API input
// value: a string, a single text Content object, an array of text Content
// objects, or an array of user_input Steps containing text Content.
func ExtractInputText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("input is required")
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", fmt.Errorf("input: %w", err)
		}
		return s, nil
	case '{':
		var c Content
		if err := json.Unmarshal(trimmed, &c); err != nil {
			return "", fmt.Errorf("input: %w", err)
		}
		if c.Type != "text" {
			return "", fmt.Errorf("input: only text content is supported (got %q)", c.Type)
		}
		return c.Text, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return "", fmt.Errorf("input: %w", err)
		}
		if len(items) == 0 {
			return "", errors.New("input must not be empty")
		}
		var kind string
		var parts []string
		for _, item := range items {
			var disc struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(item, &disc); err != nil {
				return "", fmt.Errorf("input: %w", err)
			}
			switch disc.Type {
			case "text":
				if kind != "" && kind != "content" {
					return "", errors.New("input: cannot mix content blocks and steps")
				}
				kind = "content"
				var c Content
				if err := json.Unmarshal(item, &c); err != nil {
					return "", fmt.Errorf("input: %w", err)
				}
				parts = append(parts, c.Text)
			case string(StepUserInput):
				if kind != "" && kind != "step" {
					return "", errors.New("input: cannot mix content blocks and steps")
				}
				kind = "step"
				var st struct {
					Content []Content `json:"content"`
				}
				if err := json.Unmarshal(item, &st); err != nil {
					return "", fmt.Errorf("input: %w", err)
				}
				var b strings.Builder
				for _, c := range st.Content {
					if c.Type != "text" {
						return "", fmt.Errorf("input: only text content is supported (got %q)", c.Type)
					}
					b.WriteString(c.Text)
				}
				parts = append(parts, b.String())
			default:
				return "", fmt.Errorf("input: only text content and user_input steps are supported (got %q)", disc.Type)
			}
		}
		if kind == "step" {
			return strings.Join(parts, "\n"), nil
		}
		return strings.Join(parts, ""), nil
	default:
		return "", errors.New("input must be a string, text content object, or array of text content or user_input steps")
	}
}

// Interaction is the JSON resource returned by POST/GET/cancel on
// /v1beta/interactions.
type Interaction struct {
	ID                    string          `json:"id"`
	Agent                 string          `json:"agent,omitempty"`
	AgentConfig           *AgentConfig    `json:"agent_config,omitempty"`
	PreviousInteractionID string          `json:"previous_interaction_id,omitempty"`
	Status                Status          `json:"status"`
	Input                 json.RawMessage `json:"input,omitempty"`
	Steps                 []Step          `json:"steps,omitempty"`
	Usage                 *Usage          `json:"usage,omitempty"`
	Errors                []Error         `json:"errors,omitempty"`
	Created               string          `json:"created,omitempty"`
	Updated               string          `json:"updated,omitempty"`
}

// WithoutInput returns a shallow copy of i with Input cleared.
func (i *Interaction) WithoutInput() *Interaction {
	if i == nil {
		return nil
	}
	cp := *i
	cp.Input = nil
	return &cp
}

// Clone returns a deep copy of i.
func (i *Interaction) Clone() *Interaction {
	if i == nil {
		return nil
	}
	cp := *i
	cp.AgentConfig = i.AgentConfig.Clone()
	cp.Input = bytes.Clone(i.Input)
	if i.Steps != nil {
		cp.Steps = make([]Step, len(i.Steps))
		for idx, st := range i.Steps {
			cp.Steps[idx] = st.Clone()
		}
	}
	if i.Usage != nil {
		u := *i.Usage
		cp.Usage = &u
	}
	cp.Errors = slices.Clone(i.Errors)
	return &cp
}

// SSEInteraction is the partial interaction payload emitted inside
// interaction.created and interaction.completed SSE events.
type SSEInteraction struct {
	ID      string `json:"id"`
	Object  string `json:"object,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Status  Status `json:"status"`
	Steps   []Step `json:"steps,omitempty"`
	Usage   *Usage `json:"usage,omitempty"`
	Created string `json:"created,omitempty"`
	Updated string `json:"updated,omitempty"`
}

// ToSSE returns the SSE lifecycle payload for i.
func (i *Interaction) ToSSE() *SSEInteraction {
	return &SSEInteraction{
		ID:      i.ID,
		Object:  "interaction",
		Agent:   i.Agent,
		Status:  i.Status,
		Steps:   i.Steps,
		Usage:   i.Usage,
		Created: i.Created,
		Updated: i.Updated,
	}
}

// Content is a text content block.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// TextContent returns a Content block with type "text".
func TextContent(text string) Content {
	return Content{Type: "text", Text: text}
}

// Step is one step of an Interaction.
type Step struct {
	Type StepType `json:"type"`

	// model_output, user_input
	Content []Content `json:"content,omitempty"`

	// thought
	Summary []Content `json:"summary,omitempty"`

	// function_call
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`

	// function_result (also uses Name)
	CallID  string `json:"call_id,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Result  string `json:"result,omitempty"`
}

// Clone returns a copy of s with independent slices and argument map.
func (s Step) Clone() Step {
	cp := s
	cp.Content = slices.Clone(s.Content)
	cp.Summary = slices.Clone(s.Summary)
	if s.Arguments != nil {
		cp.Arguments = maps.Clone(s.Arguments)
	}
	return cp
}

// MarshalJSON encodes only the fields belonging to s.Type, preserving required
// empty fields such as function_call.arguments ({}) and function_result.result ("").
func (s Step) MarshalJSON() ([]byte, error) {
	switch s.Type {
	case StepUserInput, StepModelOutput:
		return json.Marshal(struct {
			Type    StepType  `json:"type"`
			Content []Content `json:"content,omitempty"`
		}{Type: s.Type, Content: s.Content})
	case StepThought:
		return json.Marshal(struct {
			Type    StepType  `json:"type"`
			Summary []Content `json:"summary,omitempty"`
		}{Type: s.Type, Summary: s.Summary})
	case StepFunctionCall:
		args := s.Arguments
		if args == nil {
			args = map[string]any{}
		}
		return json.Marshal(struct {
			Type      StepType       `json:"type"`
			ID        string         `json:"id"`
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}{Type: s.Type, ID: s.ID, Name: s.Name, Arguments: args})
	case StepFunctionResult:
		return json.Marshal(struct {
			Type    StepType `json:"type"`
			CallID  string   `json:"call_id"`
			Name    string   `json:"name,omitempty"`
			IsError bool     `json:"is_error,omitempty"`
			Result  string   `json:"result"`
		}{Type: s.Type, CallID: s.CallID, Name: s.Name, IsError: s.IsError, Result: s.Result})
	default:
		return nil, fmt.Errorf("unknown step type %q", s.Type)
	}
}

// Usage reports token usage for an interaction.
type Usage struct {
	TotalInputTokens  int64 `json:"total_input_tokens,omitempty"`
	TotalOutputTokens int64 `json:"total_output_tokens,omitempty"`
	TotalCachedTokens int64 `json:"total_cached_tokens,omitempty"`
	TotalTokens       int64 `json:"total_tokens,omitempty"`
}

// Error describes an interaction or HTTP API error.
type Error struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// ErrorResponse is the JSON body returned for 4xx/5xx responses.
type ErrorResponse struct {
	Error Error `json:"error"`
}

// Delta is the incremental payload of a step.delta SSE event.
type Delta struct {
	Type    string   `json:"type"`
	Text    string   `json:"text,omitempty"`
	Content *Content `json:"content,omitempty"`
}

// MarshalJSON ensures text deltas always include the required "text" key.
func (d Delta) MarshalJSON() ([]byte, error) {
	switch d.Type {
	case DeltaText:
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: d.Type, Text: d.Text})
	case DeltaThoughtSummary:
		return json.Marshal(struct {
			Type    string   `json:"type"`
			Content *Content `json:"content,omitempty"`
		}{Type: d.Type, Content: d.Content})
	default:
		return nil, fmt.Errorf("unknown delta type %q", d.Type)
	}
}

// SSEEvent is a single InteractionSSEEvent payload.
type SSEEvent struct {
	EventType   string          `json:"event_type"`
	EventID     string          `json:"event_id,omitempty"`
	Interaction *SSEInteraction `json:"interaction,omitempty"`
	Index       *int            `json:"index,omitempty"`
	Step        *Step           `json:"step,omitempty"`
	Delta       *Delta          `json:"delta,omitempty"`
	Error       *Error          `json:"error,omitempty"`
}

// IntPtr returns a pointer to v (used for SSEEvent.Index so index 0 is kept).
func IntPtr(v int) *int { return &v }

// FormatTime formats t as UTC RFC 3339 (YYYY-MM-DDThh:mm:ssZ).
func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// IsCanonicalUUID reports whether s is a lowercase hyphenated 36-character UUID.
func IsCanonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range 36 {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// StepAccumulator tracks partial steps from streamed step.start and step.delta
// events so an interrupted stream can preserve what was already emitted.
type StepAccumulator struct {
	steps []Step
	bytes int
}

const maxAccumulatedSteps = 4096

// Apply incorporates ev into the accumulated steps, ignoring out-of-range
// indices or data beyond MaxSSEEventBytes.
func (a *StepAccumulator) Apply(ev SSEEvent) {
	if ev.Index == nil || *ev.Index < 0 || *ev.Index >= maxAccumulatedSteps {
		return
	}
	idx := *ev.Index
	switch ev.EventType {
	case EventStepStart:
		if ev.Step == nil || idx != len(a.steps) {
			return
		}
		st := ev.Step.Clone()
		a.steps = append(a.steps, st)
	case EventStepDelta:
		if ev.Delta == nil || idx >= len(a.steps) {
			return
		}
		st := &a.steps[idx]
		switch ev.Delta.Type {
		case DeltaText:
			if st.Type != StepModelOutput || a.bytes+len(ev.Delta.Text) > MaxSSEEventBytes {
				return
			}
			a.bytes += len(ev.Delta.Text)
			if len(st.Content) == 0 {
				st.Content = []Content{TextContent(ev.Delta.Text)}
			} else {
				st.Content[len(st.Content)-1].Text += ev.Delta.Text
			}
		case DeltaThoughtSummary:
			if st.Type != StepThought || ev.Delta.Content == nil || ev.Delta.Content.Type != "text" {
				return
			}
			text := ev.Delta.Content.Text
			if a.bytes+len(text) > MaxSSEEventBytes {
				return
			}
			a.bytes += len(text)
			if len(st.Summary) == 0 {
				st.Summary = []Content{TextContent(text)}
			} else {
				st.Summary[len(st.Summary)-1].Text += text
			}
		}
	}
}

// Steps returns the accumulated steps.
func (a *StepAccumulator) Steps() []Step {
	if len(a.steps) == 0 {
		return nil
	}
	out := make([]Step, len(a.steps))
	for i, st := range a.steps {
		out[i] = st.Clone()
	}
	return out
}
