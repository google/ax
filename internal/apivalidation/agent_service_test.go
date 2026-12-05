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
	tests := []struct {
		name string
		errs field.ErrorList
		want field.ErrorList
	}{
		{
			name: "send valid",
			errs: apivalidation.Validate_SendRequest(ctx, op, nil, &v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "review-bot"}, SessionId: "s1", Input: &v1alpha1.InputEvent{Text: "Hi."}}, nil),
		},
		{
			name: "send to the default agent",
			errs: apivalidation.Validate_SendRequest(ctx, op, nil, &v1alpha1.SendRequest{Input: &v1alpha1.InputEvent{Text: "Hi."}}, nil),
		},
		{
			name: "send missing input",
			errs: apivalidation.Validate_SendRequest(ctx, op, nil, &v1alpha1.SendRequest{Agent: &v1alpha1.AgentRef{Name: "review-bot"}}, nil),
			want: field.ErrorList{field.Required(field.NewPath("input"), "")},
		},
		{
			name: "get missing session_id",
			errs: apivalidation.Validate_GetSessionRequest(ctx, op, nil, &v1alpha1.GetSessionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
		{
			name: "stream missing session_id",
			errs: apivalidation.Validate_StreamEventsRequest(ctx, op, nil, &v1alpha1.StreamEventsRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
		{
			name: "cancel missing session_id",
			errs: apivalidation.Validate_CancelRequest(ctx, op, nil, &v1alpha1.CancelRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
		{
			name: "answer permission missing id",
			errs: apivalidation.Validate_AnswerPermissionRequest(ctx, op, nil, &v1alpha1.AnswerPermissionRequest{SessionId: "s1"}, nil),
			want: field.ErrorList{field.Required(field.NewPath("id"), "")},
		},
		{
			name: "compact missing session_id",
			errs: apivalidation.Validate_CompactSessionRequest(ctx, op, nil, &v1alpha1.CompactSessionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
		{
			name: "delete missing session_id",
			errs: apivalidation.Validate_DeleteSessionRequest(ctx, op, nil, &v1alpha1.DeleteSessionRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, tt.errs, tt.want)
		})
	}
}
