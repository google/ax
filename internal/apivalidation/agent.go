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

package apivalidation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func ValidateCreateAgentRequest(ctx context.Context, req *v1alpha1.CreateAgentRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	errs := Validate_CreateAgentRequest(ctx, op, nil, req, nil)
	if len(errs) > 0 {
		return errs
	}
	return toErrorList(field.NewPath("agent"), validateAgent(req.Agent))
}

func ValidateUpdateAgentRequest(ctx context.Context, req *v1alpha1.UpdateAgentRequest) field.ErrorList {
	// Call the generated validation.
	// We model this as a create rather than an update because updates assume
	// the existence of a "current" value, which we do not have. This is
	// validating the request itself.
	op := operation.Operation{Type: operation.Create}
	errs := Validate_UpdateAgentRequest(ctx, op, nil, req, nil)
	if len(errs) > 0 {
		return errs
	}
	return toErrorList(field.NewPath("agent"), validateAgent(req.Agent))
}

// validateAgent checks the fields that the generated validation only requires
// to be present. The referenced Workspace and Gateway need not exist yet.
func validateAgent(a *v1alpha1.Agent) error {
	spec := a.GetSpec()
	ws := spec.GetWorkspace()
	if err := ValidateName(ws.GetName()); err != nil {
		return fmt.Errorf("spec.workspace.name: invalid value %q: %w", ws.GetName(), err)
	}
	if p := ws.GetPath(); p != "" && !strings.HasPrefix(p, "/") {
		return fmt.Errorf("spec.workspace: path %q must be absolute", p)
	}
	if strings.TrimSpace(spec.GetGoal().GetText()) == "" {
		return errors.New("spec.goal.text: must not be empty")
	}
	if spec.GetModel().GetProvider() == "" {
		return errors.New("spec.model.provider: must not be empty")
	}
	if spec.GetModel().GetModel() == "" {
		return errors.New("spec.model.model: must not be empty")
	}
	return validateGatewayRef("spec.gateway", spec.GetGateway())
}
