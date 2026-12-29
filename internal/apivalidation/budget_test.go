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
	"strings"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateBudgetRequests(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}
	create := func(budget *v1alpha1.Budget) field.ErrorList {
		return apivalidation.Validate_CreateBudgetRequest(ctx, op, nil, &v1alpha1.CreateBudgetRequest{Budget: budget}, nil)
	}
	limits := func(limits map[string]int64) field.ErrorList {
		return create(&v1alpha1.Budget{Metadata: &v1alpha1.ObjectMeta{Name: "cap"}, Spec: &v1alpha1.BudgetSpec{Limits: limits}})
	}
	budget := field.NewPath("budget")
	limitsPath := budget.Child("spec", "limits")
	tests := []struct {
		name string
		errs field.ErrorList
		want field.ErrorList
	}{
		{name: "create valid", errs: limits(map[string]int64{"tokens": 0, "acme.io/eval_runs": 25, "x": 1, strings.Repeat("x", 253): 1})},
		{name: "create missing budget", errs: create(nil), want: field.ErrorList{field.Required(budget, "")}},
		{name: "create empty budget", errs: create(&v1alpha1.Budget{}), want: field.ErrorList{field.Required(budget.Child("metadata"), ""), field.Required(budget.Child("spec"), "")}},
		{name: "no limits", errs: limits(nil), want: field.ErrorList{field.Required(limitsPath, "")}},
		{name: "negative limit", errs: limits(map[string]int64{"tokens": -1}), want: field.ErrorList{field.Invalid(limitsPath.Key("tokens"), nil, "").WithOrigin("minimum")}},
		{name: "empty unit", errs: limits(map[string]int64{"": 1}), want: field.ErrorList{field.TooShort(limitsPath, "", 1).WithOrigin("minLength")}},
		{name: "unit too long", errs: limits(map[string]int64{strings.Repeat("x", 254): 1}), want: field.ErrorList{field.TooLong(limitsPath, nil, 253).WithOrigin("maxLength")}},
		{name: "invalid unit", errs: limits(map[string]int64{"Tokens": 1}), want: field.ErrorList{field.Invalid(limitsPath, nil, "").WithOrigin("format=ax-budget-unit")}},
		{
			name: "list negative page_size",
			errs: apivalidation.Validate_ListBudgetsRequest(ctx, op, nil, &v1alpha1.ListBudgetsRequest{PageSize: -1}, nil),
			want: field.ErrorList{field.Invalid(field.NewPath("page_size"), nil, "").WithOrigin("minimum")},
		},
		{
			name: "bind empty request",
			errs: apivalidation.Validate_BindSessionBudgetRequest(ctx, op, nil, &v1alpha1.BindSessionBudgetRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), ""), field.Required(budget, "")},
		},
		{
			name: "bind invalid budget.name",
			errs: apivalidation.Validate_BindSessionBudgetRequest(ctx, op, nil, &v1alpha1.BindSessionBudgetRequest{SessionId: "s1", Budget: &v1alpha1.BudgetRef{Name: "My_Cap"}}, nil),
			want: field.ErrorList{field.Invalid(budget.Child("name"), nil, "").WithOrigin("format=k8s-short-name")},
		},
		{
			name: "get session budget missing session_id",
			errs: apivalidation.Validate_GetSessionBudgetRequest(ctx, op, nil, &v1alpha1.GetSessionBudgetRequest{}, nil),
			want: field.ErrorList{field.Required(field.NewPath("session_id"), "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, tt.errs, tt.want)
		})
	}
}
