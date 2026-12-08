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
	"path"
	"reflect"
	"strings"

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

// A profile that sets resources, security, or image_volumes must name the image
// they apply to, because there is no server-wide default image and user-supplied
// ate_templates cannot be mutated.
func ValidateCustom_Profile(_ context.Context, _ operation.Operation, fldPath *field.Path, p, _ *v1alpha1.Profile) field.ErrorList {
	var errs field.ErrorList
	if p.GetAteTemplate() != nil {
		if p.GetSecurity() != nil {
			errs = append(errs, field.Forbidden(fldPath.Child("security"), "may not be set when ate_template is set"))
		}
		if len(p.GetImageVolumes()) > 0 {
			errs = append(errs, field.Forbidden(fldPath.Child("image_volumes"), "may not be set when ate_template is set"))
		}
		return errs
	}
	if p.GetImage() == "" {
		if p.GetResources() != nil {
			errs = append(errs, field.Required(fldPath.Child("image"), "must be set when resources is set"))
		} else if p.GetSecurity() != nil {
			errs = append(errs, field.Required(fldPath.Child("image"), "must be set when security is set"))
		} else if len(p.GetImageVolumes()) > 0 {
			errs = append(errs, field.Required(fldPath.Child("image"), "must be set when image_volumes is set"))
		}
	}
	seenNames := map[string]bool{
		"workspace":           true,
		"egress-trust-bundle": true,
		"ax-runner":           true,
	}
	seenPaths := map[string]bool{}
	for i, iv := range p.GetImageVolumes() {
		ivPath := fldPath.Child("image_volumes").Index(i)
		if name := iv.GetName(); name != "" {
			if seenNames[name] {
				errs = append(errs, field.Invalid(ivPath.Child("name"), name, "reserved or duplicate volume name"))
			}
			seenNames[name] = true
		}
		mp := iv.GetMountPath()
		if mp != "" {
			if !strings.HasPrefix(mp, "/") || mp == "/" || path.Clean(mp) != mp || strings.Contains(mp, ":") {
				errs = append(errs, field.Invalid(ivPath.Child("mount_path"), mp, "must be a clean absolute path"))
			} else if seenPaths[mp] {
				errs = append(errs, field.Duplicate(ivPath.Child("mount_path"), mp))
			}
			seenPaths[mp] = true
		}
	}
	return errs
}

// ProfileNamesImage reports whether p names the container image to run, either
// directly or through an existing ActorTemplate. On a valid profile, it is
// true exactly when p is set.
func ProfileNamesImage(p *v1alpha1.Profile) bool {
	return p.GetImage() != "" || p.GetAteTemplate().GetName() != ""
}
