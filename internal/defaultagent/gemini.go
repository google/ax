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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DefaultBaseURL is the Gemini API endpoint.
const DefaultBaseURL = "https://generativelanguage.googleapis.com"

// maxErrorBody bounds how much of an error response is read.
const maxErrorBody = 64 << 10

// geminiClient calls the Gemini Interactions API. It runs every turn
// stateless (store=false), sending the whole conversation as input steps, so
// Gemini keeps no state that AX would have to delete.
type geminiClient struct {
	baseURL string
	http    *http.Client
}

// geminiRequest is one model turn.
type geminiRequest struct {
	apiKey            string
	model             string
	systemInstruction string
	// input is the conversation: Interactions API steps, oldest first.
	input            []any
	generationConfig map[string]any
	// tools holds optional Interactions API tool declarations.
	tools []any
}

// geminiResult is a model turn.
type geminiResult struct {
	// steps are the steps the model added, as the API returned them.
	steps []map[string]any
	// incomplete reports that the model stopped at its output token limit.
	incomplete bool
	// requiresAction reports that the model emitted function_call steps waiting for function_result.
	requiresAction bool
	usage          *v1alpha1.Usage
}

type geminiInteraction struct {
	Status string           `json:"status"`
	Steps  []map[string]any `json:"steps"`
	Usage  *struct {
		TotalInputTokens  int64 `json:"total_input_tokens"`
		TotalOutputTokens int64 `json:"total_output_tokens"`
		TotalCachedTokens int64 `json:"total_cached_tokens"`
		TotalTokens       int64 `json:"total_tokens"`
	} `json:"usage"`
}

type geminiError struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// userInput returns the user_input step holding text.
func userInput(text string) map[string]any {
	return map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": text}}}
}

// stepText returns the text of the content parts in the step's key field:
// "content" of a model_output step, or "summary" of a thought step.
func stepText(step map[string]any, key string) string {
	var b strings.Builder
	parts, _ := step[key].([]any)
	for _, p := range parts {
		if part, ok := p.(map[string]any); ok && part["type"] == "text" {
			text, _ := part["text"].(string)
			b.WriteString(text)
		}
	}
	return b.String()
}

// create runs one model turn. Errors are gRPC status errors.
func (c *geminiClient) create(ctx context.Context, req *geminiRequest) (*geminiResult, error) {
	body, err := req.body()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "encoding the Gemini request: %v", err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.baseURL, "/")+"/v1beta/interactions", bytes.NewReader(body))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("x-goog-api-key", req.apiKey)
	resp, err := c.http.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Unavailable, "calling Gemini: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		msg := strings.TrimSpace(string(b))
		var ge geminiError
		if json.Unmarshal(b, &ge) == nil && ge.Error.Message != "" {
			msg = ge.Error.Message
		}
		return nil, status.Errorf(httpCode(resp.StatusCode), "gemini: %s", msg)
	}

	var gi geminiInteraction
	if err := json.NewDecoder(resp.Body).Decode(&gi); err != nil {
		return nil, status.Errorf(codes.Internal, "decoding the Gemini response: %v", err)
	}
	res := &geminiResult{steps: gi.Steps}
	switch gi.Status {
	case "completed":
	case "incomplete":
		res.incomplete = true
	case "requires_action":
		if len(req.tools) == 0 {
			return nil, status.Errorf(codes.Internal, "gemini interaction stopped with status %q", gi.Status)
		}
		res.requiresAction = true
	default:
		return nil, status.Errorf(codes.Internal, "gemini interaction stopped with status %q", gi.Status)
	}
	if u := gi.Usage; u != nil {
		res.usage = &v1alpha1.Usage{
			InputTokens:  u.TotalInputTokens,
			OutputTokens: u.TotalOutputTokens,
			CachedTokens: u.TotalCachedTokens,
			TotalTokens:  u.TotalTokens,
		}
	}
	return res, nil
}

// httpCode maps the HTTP status of a Gemini error to a gRPC code.
func httpCode(code int) codes.Code {
	switch code {
	case http.StatusBadRequest:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	}
	if code >= 500 {
		return codes.Unavailable
	}
	return codes.Unknown
}

func (req *geminiRequest) body() ([]byte, error) {
	body := map[string]any{
		"model": req.model,
		"input": req.input,
		"store": false,
	}
	if req.systemInstruction != "" {
		body["system_instruction"] = req.systemInstruction
	}
	if len(req.generationConfig) > 0 {
		body["generation_config"] = req.generationConfig
	}
	if len(req.tools) > 0 {
		body["tools"] = req.tools
	}
	return json.Marshal(body)
}
