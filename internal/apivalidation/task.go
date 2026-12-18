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
	"fmt"
	"strings"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"go.yaml.in/yaml/v4"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// SetupActorPrefix prefixes temporary Workspace setup actor names so the
// runner control server routes their claims and events to the workspace setup
// handler rather than looking up a Task row. Task names may not start with
// this prefix because a Task's Substrate actor is named after metadata.name.
const SetupActorPrefix = "ax-ws-setup-"

func ValidateCreateTaskRequest(ctx context.Context, req *v1alpha1.CreateTaskRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_CreateTaskRequest(ctx, op, nil, req, nil)
}

func ValidateListTasksRequest(ctx context.Context, req *v1alpha1.ListTasksRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_ListTasksRequest(ctx, op, nil, req, nil)
}

func ValidateForkTaskRequest(ctx context.Context, req *v1alpha1.ForkTaskRequest) field.ErrorList {
	op := operation.Operation{Type: operation.Create}
	return Validate_ForkTaskRequest(ctx, op, nil, req, nil)
}

// ValidateCustom_ForkTaskRequest checks cross-field rules on ForkTaskRequest:
// the forked task name cannot use the reserved workspace setup actor prefix and
// must differ from source_task.
func ValidateCustom_ForkTaskRequest(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *v1alpha1.ForkTaskRequest) field.ErrorList {
	var errs field.ErrorList
	name := value.GetName()
	if strings.HasPrefix(name, SetupActorPrefix) {
		errs = append(errs, field.Invalid(fldPath.Child("name"), name, fmt.Sprintf("prefix %q is reserved for workspace setup actors", SetupActorPrefix)))
	}
	if name != "" && name == value.GetSourceTask() {
		errs = append(errs, field.Invalid(fldPath.Child("name"), name, "must differ from source_task"))
	}
	return errs
}

// ValidateCustom_ForkOverrides rejects setting both gateway and no_gateway.
func ValidateCustom_ForkOverrides(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *v1alpha1.ForkOverrides) field.ErrorList {
	if value.GetNoGateway() && value.GetGateway() != nil {
		return field.ErrorList{field.Invalid(fldPath.Child("no_gateway"), true, "cannot be set together with gateway")}
	}
	return nil
}

// ValidateCustom_ForkOverrides_Config checks that overrides.config fits within
// MaxTaskConfigSize.
func ValidateCustom_ForkOverrides_Config(ctx context.Context, op operation.Operation, fldPath *field.Path, value, oldValue *structpb.Struct) field.ErrorList {
	return ValidateCustom_TaskSpec_Config(ctx, op, fldPath, value, oldValue)
}

// ValidateCustom_CreateTaskRequest_Task holds the rules that span more than
// one field of a task.
func ValidateCustom_CreateTaskRequest_Task(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *v1alpha1.Task) field.ErrorList {
	var errs field.ErrorList
	if name := value.GetMetadata().GetName(); strings.HasPrefix(name, SetupActorPrefix) {
		errs = append(errs, field.Invalid(fldPath.Child("metadata", "name"), name, fmt.Sprintf("prefix %q is reserved for workspace setup actors", SetupActorPrefix)))
	}
	// A task without a profile uses its Workspace's, which the API server
	// checks against the stored Workspace.
	if spec := value.GetSpec(); !ProfileNamesImage(spec.GetProfile()) && spec.GetWorkspace() == nil {
		errs = append(errs, field.Required(fldPath.Child("spec", "profile"), "must set image or ate_template.name unless spec.workspace names a Workspace with a profile"))
	}
	// The task, encoded as the control plane encodes it for AX_TASK_YAML, must
	// fit within MaxTaskYAMLSize. Larger tasks would be rejected by Substrate
	// when their template is created.
	errs = append(errs, ValidateTaskYAMLSize(fldPath, value)...)
	return errs
}

// ValidateTaskYAMLSize checks that task encoded as YAML fits within MaxTaskYAMLSize.
func ValidateTaskYAMLSize(fldPath *field.Path, value *v1alpha1.Task) field.ErrorList {
	if data, err := yaml.Marshal(value); err != nil {
		return field.ErrorList{field.Invalid(fldPath, field.OmitValueType{}, fmt.Sprintf("encoding task: %v", err))}
	} else if len(data) > MaxTaskYAMLSize {
		return field.ErrorList{field.TooLong(fldPath, nil, MaxTaskYAMLSize)}
	}
	return nil
}

// MaxEnvValueSize is the longest environment variable value Substrate accepts
// (EnvVar.value in ateapi.proto caps it at 32,768 characters). It is applied
// to the byte length, which is never less than the character count.
const MaxEnvValueSize = 32 << 10

// MaxTaskYAMLSize is the largest a task's launch configuration may be once
// encoded as YAML, the form in which it reaches the runner through the
// AX_TASK_YAML environment variable. It keeps 1 KiB of MaxEnvValueSize in
// reserve for the fields the control plane fills in after validation, such as
// metadata.atespace, metadata.uid, metadata.createTime, and spec.sessionId.
const MaxTaskYAMLSize = MaxEnvValueSize - 1<<10

// MaxTaskConfigSize is the largest spec.config a task may have, measured as
// its JSON encoding. The config travels inside AX_TASK_YAML, so it must fit
// within MaxTaskYAMLSize together with the rest of the spec; this limit leaves
// room for that and gives a more specific error than the limit on the whole
// task. The config's YAML encoding can be somewhat larger than its JSON
// encoding, so a config near this limit can still be rejected by that limit.
const MaxTaskConfigSize = 16 << 10

// ValidateCustom_TaskSpec_Config checks that spec.config fits within
// MaxTaskConfigSize. The config is otherwise opaque: its schema belongs to the
// runner, and AX does not interpret it.
func ValidateCustom_TaskSpec_Config(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *structpb.Struct) field.ErrorList {
	data, err := protojson.Marshal(value)
	if err != nil {
		return field.ErrorList{field.Invalid(fldPath, field.OmitValueType{}, err.Error())}
	}
	if len(data) > MaxTaskConfigSize {
		return field.ErrorList{field.TooLong(fldPath, nil, MaxTaskConfigSize)}
	}
	return nil
}
