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

package apivalidation_test

import (
	"context"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateInteractionRequests(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}
	tests := []struct {
		name string
		errs field.ErrorList
		want field.ErrorList
	}{
		{
			name: "create valid",
			errs: apivalidation.Validate_CreateInteractionRequest(ctx, op, nil, &v1alpha1.CreateInteractionRequest{Agent: "review-bot"}, nil),
		},
		{
			name: "create missing agent",
			errs: apivalidation.Validate_CreateInteractionRequest(ctx, op, nil, &v1alpha1.CreateInteractionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("agent"), "")},
		},
		{
			name: "stream missing request",
			errs: apivalidation.Validate_StreamInteractionRequest(ctx, op, nil, &v1alpha1.StreamInteractionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("request"), "")},
		},
		{
			name: "stream missing agent",
			errs: apivalidation.Validate_StreamInteractionRequest(ctx, op, nil, &v1alpha1.StreamInteractionRequest{Request: &v1alpha1.CreateInteractionRequest{}}, nil),
			want: field.ErrorList{field.Required(field.NewPath("request", "agent"), "")},
		},
		{
			name: "get missing agent and id",
			errs: apivalidation.Validate_GetInteractionRequest(ctx, op, nil, &v1alpha1.GetInteractionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("agent"), ""), field.Required(field.NewPath("id"), "")},
		},
		{
			name: "watch missing id",
			errs: apivalidation.Validate_WatchInteractionRequest(ctx, op, nil, &v1alpha1.WatchInteractionRequest{Agent: "review-bot"}, nil),
			want: field.ErrorList{field.Required(field.NewPath("id"), "")},
		},
		{
			name: "cancel missing agent",
			errs: apivalidation.Validate_CancelInteractionRequest(ctx, op, nil, &v1alpha1.CancelInteractionRequest{Id: "i1"}, nil),
			want: field.ErrorList{field.Required(field.NewPath("agent"), "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, tt.errs, tt.want)
		})
	}
}
