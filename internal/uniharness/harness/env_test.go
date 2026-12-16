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

package harness

import (
	"slices"
	"strings"
	"testing"
)

func TestValidateEnv(t *testing.T) {
	if got, err := ValidateEnv(map[string]string{"ANTHROPIC_API_KEY": "sk-1", "MY_FLAG": ""}); err != nil || len(got) != 2 {
		t.Fatalf("valid env: %v %v", got, err)
	}
	for _, bad := range []map[string]string{
		{"1BAD": "x"},
		{"A-B": "x"},
		{"LD_PRELOAD": "/tmp/x.so"},
		{"DYLD_INSERT_LIBRARIES": "/tmp/x.dylib"},
		{"NODE_OPTIONS": "--require /tmp/x.js"},
		{"BASH_ENV": "/tmp/x.sh"},
		{"OK": "nul\x00byte"},
	} {
		if _, err := ValidateEnv(bad); err == nil {
			t.Errorf("ValidateEnv(%q) succeeded", bad)
		}
	}
	many := map[string]string{}
	for i := 0; i <= MaxEnvVars; i++ {
		many["V"+strings.Repeat("X", i)] = "1"
	}
	if _, err := ValidateEnv(many); err == nil {
		t.Error("too many env variables accepted")
	}
}

func TestEnviron(t *testing.T) {
	got := environ([]string{"HOME=/home/u", "TOKEN=server", "PATH=/bin"}, map[string]string{"TOKEN": "session", "EXTRA": "1"})
	want := []string{"HOME=/home/u", "PATH=/bin", "EXTRA=1", "TOKEN=session"}
	if !slices.Equal(got, want) {
		t.Fatalf("environ = %v, want %v", got, want)
	}
}
