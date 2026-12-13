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
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// MCPServer configures one Model Context Protocol server for a session. It
// follows the widely used "mcpServers" JSON shape: either a local stdio
// server (Command/Args/Env) or a remote Streamable HTTP server (URL/Headers).
type MCPServer struct {
	Type    string            `json:"type,omitempty"` // "stdio" or "http"; inferred when empty
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// MCP transport types.
const (
	MCPStdio = "stdio"
	MCPHTTP  = "http"
)

// MaxMCPServers bounds the number of MCP servers per session.
const MaxMCPServers = 32

var (
	mcpNameRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	envKeyRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	headerKeyRE = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")
)

// ValidateMCPServers checks user-supplied MCP configuration and fills in
// inferred transport types. allowStdio controls whether servers that spawn
// local commands are permitted.
func ValidateMCPServers(servers map[string]MCPServer, allowStdio bool) (map[string]MCPServer, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	if len(servers) > MaxMCPServers {
		return nil, fmt.Errorf("at most %d mcp_servers are allowed", MaxMCPServers)
	}
	out := make(map[string]MCPServer, len(servers))
	for name, s := range servers {
		if !mcpNameRE.MatchString(name) {
			return nil, fmt.Errorf("mcp server name %q must match %s", name, mcpNameRE)
		}
		if s.Type == "" {
			if s.URL != "" {
				s.Type = MCPHTTP
			} else {
				s.Type = MCPStdio
			}
		}
		switch s.Type {
		case MCPStdio:
			if !allowStdio {
				return nil, fmt.Errorf("mcp server %q: stdio servers are disabled on this server (start uniharness with -allow-mcp-stdio)", name)
			}
			if s.Command == "" || s.URL != "" || len(s.Headers) > 0 {
				return nil, fmt.Errorf("mcp server %q: stdio servers need command and must not set url/headers", name)
			}
			if err := checkStrings(append([]string{s.Command}, s.Args...)...); err != nil {
				return nil, fmt.Errorf("mcp server %q: %v", name, err)
			}
			for k, v := range s.Env {
				if !envKeyRE.MatchString(k) {
					return nil, fmt.Errorf("mcp server %q: invalid env name %q", name, k)
				}
				if err := checkStrings(v); err != nil {
					return nil, fmt.Errorf("mcp server %q: env %s: %v", name, k, err)
				}
			}
		case MCPHTTP:
			if s.Command != "" || len(s.Args) > 0 || len(s.Env) > 0 {
				return nil, fmt.Errorf("mcp server %q: http servers must not set command/args/env", name)
			}
			u, err := url.Parse(s.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, fmt.Errorf("mcp server %q: url must be an absolute http(s) URL", name)
			}
			for k, v := range s.Headers {
				if !headerKeyRE.MatchString(k) {
					return nil, fmt.Errorf("mcp server %q: invalid header name %q", name, k)
				}
				if strings.ContainsAny(v, "\r\n\x00") || len(v) > 8192 {
					return nil, fmt.Errorf("mcp server %q: invalid value for header %s", name, k)
				}
			}
		default:
			return nil, fmt.Errorf("mcp server %q: type must be %q or %q", name, MCPStdio, MCPHTTP)
		}
		out[name] = s
	}
	return out, nil
}

func checkStrings(ss ...string) error {
	for _, s := range ss {
		if len(s) > 8192 {
			return errors.New("value too long")
		}
		if strings.ContainsRune(s, 0) {
			return errors.New("value contains NUL byte")
		}
	}
	return nil
}

// mcpConfigJSON renders servers in the {"mcpServers": {...}} format used by
// Claude Code (and Antigravity's mcp_config.json).
func mcpConfigJSON(servers map[string]MCPServer) ([]byte, error) {
	return json.Marshal(map[string]any{"mcpServers": servers})
}

// acpMCPServers renders servers as the "mcpServers" list of the ACP session
// setup calls, sorted by name. ACP wants env and headers as lists of
// name/value pairs, and always present.
func acpMCPServers(servers map[string]MCPServer) []any {
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	pairs := func(m map[string]string) []any {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]any, len(keys))
		for i, k := range keys {
			out[i] = map[string]string{"name": k, "value": m[k]}
		}
		return out
	}
	out := make([]any, 0, len(names))
	for _, n := range names {
		s := servers[n]
		if s.Type == MCPHTTP {
			out = append(out, map[string]any{"type": "http", "name": n, "url": s.URL, "headers": pairs(s.Headers)})
			continue
		}
		args := s.Args
		if args == nil {
			args = []string{}
		}
		out = append(out, map[string]any{"name": n, "command": s.Command, "args": args, "env": pairs(s.Env)})
	}
	return out
}

// codexMCPOverrides renders servers as Codex `-c key=value` overrides. Values
// are TOML; JSON-encoded strings are valid TOML basic strings.
func codexMCPOverrides(servers map[string]MCPServer) []string {
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var args []string
	set := func(name, key, tomlValue string) {
		args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.%s=%s", name, key, tomlValue))
	}
	for _, n := range names {
		s := servers[n]
		switch s.Type {
		case MCPHTTP:
			set(n, "url", tomlString(s.URL))
			if len(s.Headers) > 0 {
				set(n, "http_headers", tomlTable(s.Headers))
			}
		default:
			set(n, "command", tomlString(s.Command))
			if len(s.Args) > 0 {
				set(n, "args", tomlArray(s.Args))
			}
			if len(s.Env) > 0 {
				set(n, "env", tomlTable(s.Env))
			}
		}
	}
	return args
}

func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func tomlArray(ss []string) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = tomlString(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func tomlTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = tomlString(k) + " = " + tomlString(m[k])
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
