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

package main

import (
	"context"
	"testing"

	"github.com/google/ax/internal/uniharness/harness"
)

type stubHarness struct{ name string }

func (s stubHarness) Name() string            { return s.name }
func (s stubHarness) DisplayName() string     { return s.name }
func (s stubHarness) Binary() (string, error) { return "/usr/bin/" + s.name, nil }
func (s stubHarness) Run(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}
func (s stubHarness) Compact(context.Context, harness.Request, func(harness.Event)) (harness.Result, error) {
	return harness.Result{}, nil
}

func TestSelectAgent(t *testing.T) {
	all := []harness.Harness{
		stubHarness{name: "agy"},
		stubHarness{name: "claude"},
		stubHarness{name: "codex"},
	}
	for _, tc := range []struct {
		name string
		want string // "" means error
	}{
		{"", ""},
		{" ", ""},
		{"agy", "agy"},
		{"claude", "claude"},
		{"codex", "codex"},
		{"gpt", ""},
		{"Claude", ""},
	} {
		got, err := selectAgent(tc.name, all...)
		if (err != nil) != (tc.want == "") || (err == nil && got.Name() != tc.want) {
			t.Errorf("selectAgent(%q) = %v, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}
