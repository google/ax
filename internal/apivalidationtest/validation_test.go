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

package apivalidationtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

type formatCase struct {
	name  string
	value string
	valid bool
}

type formatTest struct {
	format string
	field  string
	set    func(*ChildWithoutTags, string)
	cases  []formatCase
}

// sweep returns a case for each rune in [lo, hi], embedded as wrap(r). Each
// rune is valid if allowed reports true.
func sweep(lo, hi rune, wrap func(string) string, allowed func(rune) bool) []formatCase {
	var cases []formatCase
	for r := lo; r <= hi; r++ {
		cases = append(cases, formatCase{
			name:  fmt.Sprintf("sweep U+%04X in %q", r, wrap("_")),
			value: wrap(string(r)),
			valid: allowed(r),
		})
	}
	return cases
}

func concat(lists ...[]formatCase) []formatCase {
	var all []formatCase
	for _, l := range lists {
		all = append(all, l...)
	}
	return all
}

func before(s string) func(string) string {
	return func(c string) string { return c + s }
}

func after(s string) func(string) string {
	return func(c string) string { return s + c }
}

func between(s string) func(string) string {
	return func(c string) string { return s + c + s }
}

func inSet(set string) func(rune) bool {
	return func(r rune) bool { return strings.ContainsRune(set, r) }
}

func notInSet(set string) func(rune) bool {
	return func(r rune) bool { return !strings.ContainsRune(set, r) }
}

const lowerAlnum = "abcdefghijklmnopqrstuvwxyz0123456789"

var formatTests = []formatTest{{
	format: "ax-absolute-path",
	field:  "absolutePath",
	set:    func(c *ChildWithoutTags, v string) { c.AbsolutePath = v },
	cases: concat([]formatCase{
		{"empty", "", true},
		{"root", "/", true},
		{"newline after the slash", "/a\nb", true},
		{"slash after the first character", "a/b", false},
	},
		// Only the first character counts.
		sweep(0, 0xff, before("a"), func(r rune) bool { return r == '/' }),
	),
}, {
	format: "ax-git-argument",
	field:  "gitArgument",
	set:    func(c *ChildWithoutTags, v string) { c.GitArgument = v },
	cases: concat([]formatCase{
		{"empty", "", true},
		{"one character", "a", true},
	},
		sweep(0, 0xff, before("a"), notInSet("- \t\r\n\x00")),
		sweep(0, 0xff, between("a"), notInSet(" \t\r\n\x00")),
	),
}, {
	format: "ax-budget-unit",
	field:  "budgetUnit",
	set:    func(c *ChildWithoutTags, v string) { c.BudgetUnit = v },
	cases: concat([]formatCase{
		{"empty", "", true},
		{"domain prefix", "acme.io/eval_runs", true},
	},
		// The first, a middle and the last character of the name.
		sweep(0, 0xff, before("a"), inSet(lowerAlnum)),
		sweep(0, 0xff, between("a"), inSet(lowerAlnum+"-._/")),
		sweep(0, 0xff, after("a"), inSet(lowerAlnum)),
		// The first, a middle and the last character of the prefix.
		sweep(0, 0xff, before("a/a"), inSet(lowerAlnum)),
		sweep(0, 0xff, func(c string) string { return "a" + c + "a/a" }, inSet(lowerAlnum+"-.")),
		sweep(0, 0xff, func(c string) string { return "a" + c + "/a" }, inSet(lowerAlnum)),
	),
}}

func TestFormats(t *testing.T) {
	ctx := context.Background()
	create := operation.Operation{Type: operation.Create}
	update := operation.Operation{Type: operation.Update}
	matcher := field.ErrorMatcher{}.ByType().ByField().ByValue().ByOrigin()

	for _, ft := range formatTests {
		for _, tc := range ft.cases {
			t.Run(ft.format+"/"+tc.name, func(t *testing.T) {
				var obj ChildWithoutTags
				ft.set(&obj, tc.value)

				want := func(p *field.Path) field.ErrorList {
					if tc.valid {
						return nil
					}
					return field.ErrorList{
						field.Invalid(p.Child(ft.field), tc.value, "").WithOrigin("format=" + ft.format),
					}
				}

				child := Child(obj)
				matcher.Test(t, want(nil), Validate_Child(ctx, create, nil, &child, nil))
				// Unchanged values are not revalidated.
				oldChild := child
				matcher.Test(t, nil, Validate_Child(ctx, update, nil, &child, &oldChild))

				parent := Parent{Child: obj}
				matcher.Test(t, want(field.NewPath("child")), Validate_Parent(ctx, create, nil, &parent, nil))
				oldParent := parent
				matcher.Test(t, nil, Validate_Parent(ctx, update, nil, &parent, &oldParent))
			})
		}
	}
}
