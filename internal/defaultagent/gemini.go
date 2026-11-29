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
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

// DefaultBaseURL is the Gemini API endpoint.
const DefaultBaseURL = "https://generativelanguage.googleapis.com"

// maxErrorBody bounds how much of an error response is read.
const maxErrorBody = 64 << 10

// geminiClient calls the Gemini Interactions API. It runs every interaction
// stateless (store=false), sending the whole conversation as input steps, so
// Gemini keeps no state that AX would have to delete.
type geminiClient struct {
	baseURL string
	http    *http.Client
}

// geminiRequest is one interaction for Gemini to run to its end.
type geminiRequest struct {
	apiKey            string
	model             string
	systemInstruction string
	inputs            []*v1alpha1.Step
	tools             []*v1alpha1.Tool
	generationConfig  map[string]any
	continuationToken string
}

// geminiResult is how a Gemini interaction stopped.
type geminiResult struct {
	status            v1alpha1.InteractionStatus
	steps             []*v1alpha1.Step
	continuationToken string
	err               *v1alpha1.InteractionError
}

type geminiInteraction struct {
	Status            string           `json:"status"`
	Steps             []map[string]any `json:"steps"`
	ContinuationToken string           `json:"continuation_token"`
}

type geminiError struct {
	Error struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// create runs req on Gemini. An error is a failure of the request itself;
// failures Gemini reports are in the result.
func (c *geminiClient) create(ctx context.Context, req *geminiRequest) (*geminiResult, error) {
	body, err := req.body()
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.baseURL, "/")+"/v1beta/interactions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("x-goog-api-key", req.apiKey)
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		var ge geminiError
		ierr := &v1alpha1.InteractionError{Code: http.StatusText(resp.StatusCode), Message: strings.TrimSpace(string(b))}
		if json.Unmarshal(b, &ge) == nil && ge.Error.Message != "" {
			ierr.Message = ge.Error.Message
			if ge.Error.Status != "" {
				ierr.Code = ge.Error.Status
			}
		}
		return &geminiResult{status: v1alpha1.InteractionStatus_INTERACTION_STATUS_FAILED, err: ierr}, nil
	}

	var gi geminiInteraction
	if err := json.NewDecoder(resp.Body).Decode(&gi); err != nil {
		return nil, fmt.Errorf("decoding Gemini interaction: %w", err)
	}
	res := &geminiResult{
		status:            v1alpha1.InteractionStatus(enumNumber(v1alpha1.InteractionStatus(0).Descriptor(), gi.Status)),
		continuationToken: gi.ContinuationToken,
	}
	for _, obj := range gi.Steps {
		s := &v1alpha1.Step{}
		if err := decode(obj, s); err != nil {
			// A step type AX does not serve, such as a built-in tool step.
			continue
		}
		res.steps = append(res.steps, s)
	}
	if res.status == v1alpha1.InteractionStatus_INTERACTION_STATUS_UNSPECIFIED {
		return nil, fmt.Errorf("gemini interaction has unknown status %q", gi.Status)
	}
	return res, nil
}

func (req *geminiRequest) body() ([]byte, error) {
	inputs := make([]any, 0, len(req.inputs))
	for _, s := range req.inputs {
		obj, err := encode(s)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, obj)
	}
	body := map[string]any{
		"model": req.model,
		"input": inputs,
		"store": false,
	}
	if req.systemInstruction != "" {
		body["system_instruction"] = req.systemInstruction
	}
	if len(req.tools) > 0 {
		tools := make([]any, 0, len(req.tools))
		for _, t := range req.tools {
			obj, err := encode(t)
			if err != nil {
				return nil, err
			}
			tools = append(tools, obj)
		}
		body["tools"] = tools
	}
	if len(req.generationConfig) > 0 {
		body["generation_config"] = req.generationConfig
	}
	if req.continuationToken != "" {
		body["continuation_token"] = req.continuationToken
	}
	return json.Marshal(body)
}
