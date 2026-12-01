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
	"reflect"
	"regexp"

	"github.com/google/ax/internal/resources"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// axDeepEqual is the deep-equal function declarative validation's generated
// code calls by name. It uses proto.Equal if both values are proto messages,
// and reflect.DeepEqual otherwise.
func axDeepEqual[T any](a, b T) bool {
	am, aok := any(a).(proto.Message)
	bm, bok := any(b).(proto.Message)
	if aok && bok {
		return proto.Equal(am, bm)
	}
	return reflect.DeepEqual(a, b)
}

// toErrorList turns the error of a check that is still written by hand into a
// field error on fldPath.
//
// TODO(#726): Drop it once those checks return field errors.
func toErrorList(fldPath *field.Path, err error) field.ErrorList {
	if err == nil {
		return nil
	}
	return field.ErrorList{field.Invalid(fldPath, field.OmitValueType{}, err.Error())}
}

// Resource names.
//
// A resource's name and atespace become Substrate resource names (the task's
// actor and ActorTemplate, and the atespace itself), which must be lowercase
// RFC 1123 labels. Checking them at apply time reports a bad name before
// Agent Substrate refuses it.

// MaxNameLength is the longest name or atespace a resource may have.
const MaxNameLength = 63

var nameRegexp = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ValidateName reports whether s can be used as a resource name or atespace: a
// lowercase RFC 1123 label of at most MaxNameLength characters.
func ValidateName(s string) error {
	if s == "" {
		return errors.New("must not be empty")
	}
	if len(s) > MaxNameLength || !nameRegexp.MatchString(s) {
		return fmt.Errorf("must be a lowercase RFC 1123 label: at most %d lowercase alphanumeric characters or '-', starting and ending with an alphanumeric character", MaxNameLength)
	}
	return nil
}

// Resource requirements.
//
// spec.resources.limits is copied onto the Substrate ActorTemplate, which
// enforces the same rules as below: cpu and memory only, each quantity greater
// than zero, and a cpu limit below 1000 cores. Checking them here means a bad
// value fails at apply time instead of when the template is created.

// ValidateResources reports the problems with a profile's resource
// requirements. A nil or empty value is valid: omitted cpu and memory limits
// default to 1 CPU (1000m) and 512Mi when the ActorTemplate is built.
func ValidateResources(ctx context.Context, reqs *v1alpha1.ResourcesSpec) field.ErrorList {
	if reqs == nil {
		return nil
	}
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_ResourcesSpec(ctx, op, field.NewPath("spec", "profile", "resources"), reqs, nil)
}

// This is needed because DV doesn't have a format for resource quantities.
func ValidateCustom_ResourceList_Cpu(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if _, err := resources.ParseCPUMillicores(*value); err != nil {
		return field.ErrorList{field.Invalid(fldPath, field.OmitValueType{}, err.Error())}
	}
	return nil
}

// This is needed because DV doesn't have a format for resource quantities.
func ValidateCustom_ResourceList_Memory(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if _, err := resources.ParseMemoryBytes(*value); err != nil {
		return field.ErrorList{field.Invalid(fldPath, field.OmitValueType{}, err.Error())}
	}
	return nil
}

// A profile that sets resources must name the image they apply to, because
// there is no server-wide default image.
func ValidateCustom_Profile(_ context.Context, _ operation.Operation, fldPath *field.Path, p, _ *v1alpha1.Profile) field.ErrorList {
	if p.GetResources() != nil && p.GetImage() == "" && p.GetAteTemplate() == nil {
		return field.ErrorList{field.Required(fldPath.Child("image"), "must be set when resources is set")}
	}
	return nil
}

// ProfileNamesImage reports whether p names the container image to run, either
// directly or through an existing ActorTemplate. On a valid profile, it is
// true exactly when p is set.
func ProfileNamesImage(p *v1alpha1.Profile) bool {
	return p.GetImage() != "" || p.GetAteTemplate().GetName() != ""
}

func validateGatewayRef(field string, ref *v1alpha1.GatewayRef) error {
	if ref == nil {
		return nil
	}
	if err := ValidateName(ref.GetName()); err != nil {
		return fmt.Errorf("%s.name: invalid value %q: %w", field, ref.GetName(), err)
	}
	return nil
}
