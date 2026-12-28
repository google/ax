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
	"path/filepath"
	"strings"

	"github.com/google/ax/internal/workspace"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func ValidateCreateWorkspaceRequest(ctx context.Context, req *v1alpha1.CreateWorkspaceRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_CreateWorkspaceRequest(ctx, op, nil, req, nil)
}

func ValidateListWorkspacesRequest(ctx context.Context, req *v1alpha1.ListWorkspacesRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_ListWorkspacesRequest(ctx, op, nil, req, nil)
}

// ValidateCustom_CreateWorkspaceRequest_Workspace holds the rules that span
// more than one field of a workspace. Setup steps run in a sandbox started
// from the workspace's profile when the Workspace is pre-warmed, so a
// Workspace with any step must set a profile.
func ValidateCustom_CreateWorkspaceRequest_Workspace(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *v1alpha1.Workspace) field.ErrorList {
	spec := value.GetSpec()
	setup := spec.GetSetup()
	if (len(setup.GetGit()) > 0 || len(setup.GetFiles()) > 0 || setup.GetSkills() != nil || len(setup.GetCommands()) > 0) && !ProfileNamesImage(spec.GetProfile()) {
		return field.ErrorList{field.Required(fldPath.Child("spec", "profile"), "must set image or ate_template.name when spec.setup has steps")}
	}
	return nil
}

// ValidateCustom_WorkspaceSetup_Git rejects repositories that share a checkout
// directory: each one would replace the one before it.
func ValidateCustom_WorkspaceSetup_Git(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ []*v1alpha1.GitRepo) field.ErrorList {
	var errs field.ErrorList
	seen := map[string]bool{}
	for i, repo := range value {
		dir, err := workspace.CloneDestination(repo, ".")
		if err != nil {
			continue // an invalid path gets its own error
		}
		if seen[dir] {
			errs = append(errs, field.Duplicate(fldPath.Index(i).Child("dir"), dir))
		}
		seen[dir] = true
	}
	return errs
}

// This is needed because a format's pattern can express neither rule: blank
// means strings.TrimSpace, and Go regular expressions have no negative
// lookahead to exclude a prefix.
func ValidateCustom_GitRepo_Repo(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if strings.TrimSpace(*value) == "" {
		return field.ErrorList{field.Invalid(fldPath, *value, "must not be blank")}
	}
	if lower := strings.ToLower(*value); strings.HasPrefix(lower, "git@") || strings.HasPrefix(lower, "ssh://") {
		return field.ErrorList{field.Invalid(fldPath, *value, "SSH git URLs are not supported; use HTTPS")}
	}
	return nil
}

func ValidateCustom_GitRepo_Name(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if errs := validateRelativePath(fldPath, *value); len(errs) > 0 {
		return errs
	}
	if filepath.Clean(*value) == "." {
		return field.ErrorList{field.Invalid(fldPath, *value, `set dir: "." to clone into the workspace root`)}
	}
	return nil
}

func ValidateCustom_GitRepo_Dir(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	return validateRelativePath(fldPath, *value)
}

func ValidateCustom_File_Path(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if strings.TrimSpace(*value) == "" {
		return field.ErrorList{field.Invalid(fldPath, *value, "must not be blank")}
	}
	if errs := validateRelativePath(fldPath, *value); len(errs) > 0 {
		return errs
	}
	if strings.HasSuffix(*value, "/") || filepath.Clean(*value) == "." {
		return field.ErrorList{field.Invalid(fldPath, *value, "must name a file, not a directory")}
	}
	return nil
}

// An absolute path is allowed, and never counts as escaping.
func ValidateCustom_SkillsConfig_Path(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ *string) field.ErrorList {
	if escapesWorkspaceRoot(*value) {
		return field.ErrorList{field.Invalid(fldPath, *value, "must not escape the workspace root")}
	}
	return nil
}

// validateRelativePath checks that p is a relative path that stays within the
// workspace root. These paths need filepath.Clean, which a regular expression
// cannot do.
func validateRelativePath(fldPath *field.Path, p string) field.ErrorList {
	if filepath.IsAbs(p) {
		return field.ErrorList{field.Invalid(fldPath, p, "must be relative to the workspace root")}
	}
	if escapesWorkspaceRoot(p) {
		return field.ErrorList{field.Invalid(fldPath, p, "must not escape the workspace root")}
	}
	return nil
}

func escapesWorkspaceRoot(relPath string) bool {
	clean := filepath.ToSlash(filepath.Clean(relPath))
	return clean == ".." || strings.HasPrefix(clean, "../")
}
