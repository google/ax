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

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
)

// Resource is a stored AX protobuf resource.
type Resource interface {
	proto.Message
	GetMetadata() *v1alpha1.ObjectMeta
}

// Index defines a secondary index on a single string field of a resource kind.
type Index[T Resource] struct {
	// Name uniquely identifies the index within its resource kind. It must
	// start with a lowercase ASCII letter and contain only lowercase ASCII
	// letters, digits, and underscores (at most 48 characters).
	Name string
	// FieldPath is the protojson path to the indexed string field, for example
	// []string{"spec", "workspace", "name"}.
	FieldPath []string
	// Key extracts the indexed string value from a resource. An empty string
	// means the resource is omitted from the index.
	Key func(T) string
}

// IndexSpec is the type-erased form of Index passed to Store backends.
type IndexSpec struct {
	Kind      string
	Name      string
	FieldPath []string
	Key       func(proto.Message) string
}

// Built-in secondary indexes registered by default on Store implementations.
var (
	// TaskByWorkspaceIndex indexes tasks by spec.workspace.name.
	TaskByWorkspaceIndex = Index[*v1alpha1.Task]{
		Name:      "workspace",
		FieldPath: []string{"spec", "workspace", "name"},
		Key:       func(t *v1alpha1.Task) string { return t.GetSpec().GetWorkspace().GetName() },
	}

	// TaskByGatewayIndex indexes tasks by spec.gateway.name.
	TaskByGatewayIndex = Index[*v1alpha1.Task]{
		Name:      "gateway",
		FieldPath: []string{"spec", "gateway", "name"},
		Key:       func(t *v1alpha1.Task) string { return t.GetSpec().GetGateway().GetName() },
	}
)

// AddIndex registers a secondary index on s. Registering an index with the same
// kind, name, and field path is idempotent; registering the same kind and name
// with a different field path returns an error.
func AddIndex[T Resource](ctx context.Context, s Store, idx Index[T]) error {
	kind, err := resourceKind[T]()
	if err != nil {
		return err
	}
	spec := IndexSpec{
		Kind:      kind,
		Name:      idx.Name,
		FieldPath: slices.Clone(idx.FieldPath),
	}
	if idx.Key != nil {
		spec.Key = func(m proto.Message) string {
			v, ok := m.(T)
			if !ok {
				return ""
			}
			return idx.Key(v)
		}
	}
	if err := ValidateIndexSpec(spec); err != nil {
		return err
	}
	return s.AddIndex(ctx, spec)
}

// ListByIndex returns resources in atespace whose indexed value equals value,
// ordered the same way as List for that resource kind. When atespace is "" or
// "*", resources across all atespaces are returned. A limit <= 0 returns all
// matching resources.
func ListByIndex[T Resource](ctx context.Context, s Store, idx Index[T], atespace, value string, limit int64) ([]T, error) {
	kind, err := resourceKind[T]()
	if err != nil {
		return nil, err
	}
	msgs, err := s.ListByIndex(ctx, kind, idx.Name, atespace, value, limit)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(msgs))
	for _, m := range msgs {
		v, ok := m.(T)
		if !ok {
			return nil, fmt.Errorf("index %s/%s returned unexpected type %T", kind, idx.Name, m)
		}
		out = append(out, v)
	}
	return out, nil
}

// ValidateIndexSpec validates an IndexSpec before registration.
func ValidateIndexSpec(spec IndexSpec) error {
	switch spec.Kind {
	case v1alpha1.KindTask, v1alpha1.KindWorkspace, v1alpha1.KindGateway, v1alpha1.KindModel:
	default:
		return fmt.Errorf("unsupported index kind %q", spec.Kind)
	}
	if !isValidIndexName(spec.Name) {
		return fmt.Errorf("invalid index name %q: must match [a-z][a-z0-9_]{0,47}", spec.Name)
	}
	if len(spec.FieldPath) == 0 {
		return errors.New("index field path must not be empty")
	}
	for _, seg := range spec.FieldPath {
		if !isValidPathSegment(seg) {
			return fmt.Errorf("invalid index field path segment %q", seg)
		}
	}
	if spec.Key == nil {
		return errors.New("index key function is required")
	}
	return nil
}

// resourceKind maps a concrete Resource type parameter to its v1alpha1 Kind name.
func resourceKind[T Resource]() (string, error) {
	var zero T
	switch any(zero).(type) {
	case *v1alpha1.Task:
		return v1alpha1.KindTask, nil
	case *v1alpha1.Workspace:
		return v1alpha1.KindWorkspace, nil
	case *v1alpha1.Gateway:
		return v1alpha1.KindGateway, nil
	case *v1alpha1.Model:
		return v1alpha1.KindModel, nil
	default:
		return "", fmt.Errorf("unsupported resource type %T", zero)
	}
}

// isValidIndexName reports whether s is a safe, lowercase SQL index suffix
// matching [a-z][a-z0-9_]{0,47}.
func isValidIndexName(s string) bool {
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLower {
			return false
		}
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

// isValidPathSegment reports whether s is a safe protojson field path segment
// containing only ASCII letters, digits, and underscores.
func isValidPathSegment(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' {
			return false
		}
	}
	return true
}
