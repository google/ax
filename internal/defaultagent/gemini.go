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
	steps             []*v1alpha1.Step
	functions         []*v1alpha1.FunctionDeclaration
	generationConfig  map[string]any
}

// geminiResult is the steps of a model turn and the state it leaves the
// execution in.
type geminiResult struct {
	state v1alpha1.ExecutionState
	steps []*v1alpha1.Step
}

type geminiInteraction struct {
	Status string           `json:"status"`
	Steps  []map[string]any `json:"steps"`
}

type geminiError struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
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
	res := &geminiResult{}
	switch gi.Status {
	case "completed":
		res.state = v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED
	case "requires_action":
		res.state = v1alpha1.ExecutionState_EXECUTION_STATE_REQUIRES_ACTION
	case "incomplete":
		res.state = v1alpha1.ExecutionState_EXECUTION_STATE_INCOMPLETE
	default:
		return nil, status.Errorf(codes.Internal, "gemini interaction stopped with status %q", gi.Status)
	}
	for _, obj := range gi.Steps {
		s := &v1alpha1.Step{}
		if err := decode(obj, s); err != nil {
			// A step type AX does not serve, such as a built-in tool step.
			continue
		}
		res.steps = append(res.steps, s)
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
	input := make([]any, 0, len(req.steps))
	for _, s := range req.steps {
		obj, err := encode(s)
		if err != nil {
			return nil, err
		}
		input = append(input, obj)
	}
	body := map[string]any{
		"model": req.model,
		"input": input,
		"store": false,
	}
	if req.systemInstruction != "" {
		body["system_instruction"] = req.systemInstruction
	}
	if len(req.functions) > 0 {
		tools := make([]any, 0, len(req.functions))
		for _, f := range req.functions {
			obj, err := encode(f)
			if err != nil {
				return nil, err
			}
			obj[typeKey] = "function"
			tools = append(tools, obj)
		}
		body["tools"] = tools
	}
	if len(req.generationConfig) > 0 {
		body["generation_config"] = req.generationConfig
	}
	return json.Marshal(body)
}
