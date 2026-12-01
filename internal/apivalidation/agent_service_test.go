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

func TestValidateAgentServiceRequests(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}
	step := &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{}}}
	tests := []struct {
		name string
		errs field.ErrorList
		want field.ErrorList
	}{
		{
			name: "create valid",
			errs: apivalidation.Validate_CreateExecutionRequest(ctx, op, nil, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "review-bot"}, Steps: []*v1alpha1.Step{step}}, nil),
		},
		{
			name: "create for the default agent",
			errs: apivalidation.Validate_CreateExecutionRequest(ctx, op, nil, &v1alpha1.CreateExecutionRequest{Steps: []*v1alpha1.Step{step}}, nil),
		},
		{
			name: "create missing steps",
			errs: apivalidation.Validate_CreateExecutionRequest(ctx, op, nil, &v1alpha1.CreateExecutionRequest{Agent: &v1alpha1.AgentRef{Name: "review-bot"}}, nil),
			want: field.ErrorList{field.Required(field.NewPath("steps"), "")},
		},
		{
			name: "stream missing id",
			errs: apivalidation.Validate_StreamExecutionRequest(ctx, op, nil, &v1alpha1.StreamExecutionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("id"), "")},
		},
		{
			name: "delete missing id",
			errs: apivalidation.Validate_DeleteExecutionRequest(ctx, op, nil, &v1alpha1.DeleteExecutionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("id"), "")},
		},
		{
			name: "cancel missing id",
			errs: apivalidation.Validate_CancelExecutionRequest(ctx, op, nil, &v1alpha1.CancelExecutionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("id"), "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, tt.errs, tt.want)
		})
	}
}
