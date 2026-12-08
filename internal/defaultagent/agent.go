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
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SubAgentInfo describes an authorized child agent an orchestrator agent may call.
type SubAgentInfo struct {
	Name        string
	Atespace    string
	DisplayName string
	Description string
}

// Agent is what the default agent needs to know about an agent to run it.
type Agent struct {
	// Model is the Gemini model, for example "gemini-4-hydrogen".
	Model string
	// APIKey authenticates to the Gemini API.
	APIKey string
	// SystemInstruction is the model's system instruction.
	SystemInstruction string
	// GenerationConfig is the Gemini Interactions API generation_config.
	GenerationConfig map[string]any
	// Resource is set when this agent executes inside a sandboxed AX Task
	// (spec.profile names an image or ate_template). Nil for in-process agents.
	Resource *v1alpha1.Agent
	// Limits holds optional per-turn execution limits (max_turns, active_deadline_seconds).
	Limits *v1alpha1.AgentLimits
	// SubAgents lists child agents this agent is allowed to invoke via call_agent.
	SubAgents []SubAgentInfo
}

// AgentResolver looks up the agent a session is for. Errors should be
// gRPC status errors; they are returned to the client as they are.
type AgentResolver interface {
	ResolveAgent(ctx context.Context, atespace, name string) (*Agent, error)
}

// SecretFunc returns key of the Kubernetes Secret name in namespace.
type SecretFunc func(ctx context.Context, namespace, name, key string) (string, error)

// StoreResolver resolves agents from the Agent resources in a store. The
// agent's API key is in the Secret spec.model.secretKey of its atespace.
//
// The agent named "" is the default agent. It uses the default model with the
// API key in the default Secret.
type StoreResolver struct {
	Store store.Store
	// Secret reads the API key. If nil, it is model.GetKubernetesSecret.
	Secret SecretFunc
}

// ResolveAgent implements AgentResolver.
func (r *StoreResolver) ResolveAgent(ctx context.Context, atespace, name string) (*Agent, error) {
	if name == "" {
		return r.fromModelSpec(ctx, atespace, "the default agent", &v1alpha1.ModelSpec{Provider: model.ProviderGoogle, Model: model.DefaultModel})
	}
	a, err := r.Store.GetAgent(ctx, atespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "agent %q not found in atespace %q", name, atespace)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting agent %q: %v", name, err)
	}
	who := fmt.Sprintf("agent %q", name)
	spec := a.GetSpec()
	modelName := spec.GetModel().GetName()
	m, err := r.Store.GetModel(ctx, atespace, modelName)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.FailedPrecondition, "%s: model %q not found in atespace %q", who, modelName, atespace)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: getting model %q: %v", who, modelName, err)
	}
	if m.GetSpec().GetModel() == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s: model %q does not name a model", who, modelName)
	}
	// Sandboxed agents run inside their own AX Task and obtain LLM credentials
	// via their bound Gateway; ax-server never needs their API key.
	if apivalidation.ProfileNamesImage(spec.GetProfile()) {
		agent := &Agent{
			Model:    m.GetSpec().GetModel(),
			Resource: a,
			Limits:   spec.GetLimits(),
		}
		if sys, ok := m.GetSpec().GetParameters().AsMap()["systemInstruction"].(string); ok {
			agent.SystemInstruction = sys
		}
		return agent, nil
	}
	agent, err := r.fromModelSpec(ctx, atespace, who, m.GetSpec())
	if err != nil {
		return nil, err
	}
	if limits := spec.GetLimits(); limits != nil {
		agent.Limits = limits
	}
	if refs := spec.GetSubAgents(); len(refs) > 0 {
		subs := make([]SubAgentInfo, 0, len(refs))
		for _, ref := range refs {
			subName := ref.GetName()
			if subName == "" {
				continue
			}
			subAtespace := atespaceOrDefault(ref.GetAtespace())
			if ref.GetAtespace() == "" {
				subAtespace = atespace
			}
			info := SubAgentInfo{Name: subName, Atespace: subAtespace}
			if child, err := r.Store.GetAgent(ctx, subAtespace, subName); err == nil && child != nil {
				info.DisplayName = child.GetSpec().GetDisplayName()
				info.Description = child.GetSpec().GetDescription()
			}
			subs = append(subs, info)
		}
		if len(subs) > 0 {
			agent.SubAgents = subs
		}
	}
	return agent, nil
}

// fromModelSpec builds the agent that spec configures; who names it in
// errors.
func (r *StoreResolver) fromModelSpec(ctx context.Context, atespace, who string, spec *v1alpha1.ModelSpec) (*Agent, error) {
	// An empty provider is Google, as everywhere else in AX.
	if p := spec.GetProvider(); p != "" && p != model.ProviderGoogle {
		return nil, status.Errorf(codes.FailedPrecondition, "%s: model provider %q is not supported, only %q", who, p, model.ProviderGoogle)
	}
	secretName, secretKey := model.DefaultSecretName, model.DefaultSecretKey
	if ref := spec.GetSecretKey(); ref != nil {
		secretName, secretKey = ref.GetName(), ref.GetKey()
	}
	secret := r.Secret
	if secret == nil {
		secret = model.GetKubernetesSecret
	}
	apiKey, err := secret(ctx, atespace, secretName, secretKey)
	if (err != nil || apiKey == "") && r.Secret == nil {
		// When running in-cluster without cross-namespace secret RBAC, fall back
		// to the server's own namespace Secret or GEMINI_API_KEY env var.
		if podNS := os.Getenv("POD_NAMESPACE"); podNS != "" && podNS != atespace {
			if k, kErr := model.GetKubernetesSecret(ctx, podNS, secretName, secretKey); kErr == nil && k != "" {
				apiKey, err = k, nil
			}
		}
		if (err != nil || apiKey == "") && os.Getenv("GEMINI_API_KEY") != "" {
			apiKey, err = strings.TrimSpace(os.Getenv("GEMINI_API_KEY")), nil
		}
	}
	if err != nil || apiKey == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s: reading API key %s/%s: %v", who, secretName, secretKey, err)
	}

	agent := &Agent{
		Model:  spec.GetModel(),
		APIKey: apiKey,
	}
	if agent.Model == "" {
		agent.Model = model.DefaultModel
	}
	// spec.parameters are the camelCase generateContent settings, such as
	// maxOutputTokens. A systemInstruction entry is the system instruction, as
	// for the model client.
	for k, v := range spec.GetParameters().AsMap() {
		if k == "systemInstruction" {
			if s, ok := v.(string); ok {
				agent.SystemInstruction = s
			}
			continue
		}
		if agent.GenerationConfig == nil {
			agent.GenerationConfig = map[string]any{}
		}
		agent.GenerationConfig[snakeCase(k)] = v
	}
	return agent, nil
}

// snakeCase converts a camelCase key to snake_case: maxOutputTokens is
// max_output_tokens. Keys already in snake_case are unchanged.
func snakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}
