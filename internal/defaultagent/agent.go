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
	"strings"
	"unicode"

	"github.com/google/ax/internal/model"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Agent is what the default agent needs to know about an agent to run it.
type Agent struct {
	// Model is the Gemini model, for example "gemini-3.8-flash".
	Model string
	// APIKey authenticates to the Gemini API.
	APIKey string
	// SystemInstruction is the model's system instruction.
	SystemInstruction string
	// GenerationConfig is the Gemini Interactions API generation_config.
	GenerationConfig map[string]any
}

// AgentResolver looks up the agent an execution is for. Errors should be
// gRPC status errors; they are returned to the client as they are.
type AgentResolver interface {
	ResolveAgent(ctx context.Context, atespace, name string) (*Agent, error)
}

// SecretFunc returns key of the Kubernetes Secret name in namespace.
type SecretFunc func(ctx context.Context, namespace, name, key string) (string, error)

// StoreResolver resolves agents from the Agent resources in a store. The
// agent's API key is in the Secret spec.model.secretKey of its atespace.
//
// The agent named "" is the default agent. It uses the atespace's
// "default-model" Model, as Tasks do, or the default model with the API key
// in the default Secret if there is no such Model.
type StoreResolver struct {
	Store store.Store
	// Secret reads the API key. If nil, it is model.GetKubernetesSecret.
	Secret SecretFunc
}

// ResolveAgent implements AgentResolver.
func (r *StoreResolver) ResolveAgent(ctx context.Context, atespace, name string) (*Agent, error) {
	if name == "" {
		return r.resolveDefault(ctx, atespace)
	}
	a, err := r.Store.GetAgent(ctx, atespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "agent %q not found in atespace %q", name, atespace)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting agent %q: %v", name, err)
	}
	return r.fromModelSpec(ctx, atespace, fmt.Sprintf("agent %q", name), a.GetSpec().GetModel())
}

func (r *StoreResolver) resolveDefault(ctx context.Context, atespace string) (*Agent, error) {
	m, err := r.Store.GetModel(ctx, atespace, model.DefaultModelResourceName)
	if errors.Is(err, store.ErrNotFound) {
		return r.fromModelSpec(ctx, atespace, "the default agent", &v1alpha1.ModelSpec{Provider: model.ProviderGoogle, Model: model.DefaultModel})
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting model %q: %v", model.DefaultModelResourceName, err)
	}
	return r.fromModelSpec(ctx, atespace, fmt.Sprintf("the default agent (model %q)", model.DefaultModelResourceName), m.GetSpec())
}

// fromModelSpec builds the agent that spec configures; who names it in
// errors.
func (r *StoreResolver) fromModelSpec(ctx context.Context, atespace, who string, spec *v1alpha1.ModelSpec) (*Agent, error) {
	if p := spec.GetProvider(); p != model.ProviderGoogle {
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
