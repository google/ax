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
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// toolSummaryKeys are the argument names, in priority order, that best
// describe what a tool call does (the shell command, the file, the URL...).
var toolSummaryKeys = []string{
	"command", "CommandLine", "cmd",
	"file_path", "AbsolutePath", "TargetFile", "path", "Path",
	"url", "Url", "pattern", "Pattern", "query", "Query",
	"description", "prompt",
}

const maxToolSummary = 2000

// toolSummary returns a short, human-readable description of a tool call's
// arguments, or "" if none can be found.
func toolSummary(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	for _, k := range toolSummaryKeys {
		var s string
		switch v := m[k].(type) {
		case string:
			s = v
		case []any: // e.g. codex-style ["bash", "-lc", "ls"]
			parts := make([]string, 0, len(v))
			for _, p := range v {
				if ps, ok := p.(string); ok {
					parts = append(parts, ps)
				}
			}
			s = strings.Join(parts, " ")
		}
		if s = strings.TrimSpace(s); s != "" {
			if len(s) > maxToolSummary {
				// Cut on a character boundary: the summary is sent in
				// protobuf string fields, which reject invalid UTF-8.
				n := maxToolSummary
				for n > 0 && !utf8.RuneStart(s[n]) {
					n--
				}
				s = s[:n] + "…"
			}
			return s
		}
	}
	return ""
}
