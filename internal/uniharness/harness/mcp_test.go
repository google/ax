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
	"os"
	"slices"
	"strings"
	"testing"
)

func TestValidateMCPServers(t *testing.T) {
	ok := map[string]MCPServer{
		"fs":     {Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-filesystem", "/w"}, Env: map[string]string{"DEBUG": "1"}},
		"remote": {URL: "https://mcp.example.com/mcp", Headers: map[string]string{"Authorization": "Bearer x"}},
	}
	got, err := ValidateMCPServers(ok, true)
	if err != nil {
		t.Fatal(err)
	}
	if got["fs"].Type != MCPStdio || got["remote"].Type != MCPHTTP {
		t.Fatalf("types not inferred: %+v", got)
	}
	if _, err := ValidateMCPServers(map[string]MCPServer{"fs": ok["fs"]}, false); err == nil {
		t.Fatal("stdio must be rejected when disallowed")
	}
	if _, err := ValidateMCPServers(map[string]MCPServer{"remote": ok["remote"]}, false); err != nil {
		t.Fatalf("http must be allowed without stdio: %v", err)
	}

	bad := []map[string]MCPServer{
		{"bad name": {URL: "https://x"}},
		{"x": {URL: "file:///etc/passwd"}},
		{"x": {URL: "https://x", Command: "sh"}},
		{"x": {}},
		{"x": {Type: "sse", URL: "https://x"}},
		{"x": {URL: "https://x", Headers: map[string]string{"X": "a\r\nInjected: 1"}}},
		{"x": {URL: "https://x", Headers: map[string]string{"Bad Header": "v"}}},
		{"x": {Command: "node", Env: map[string]string{"1BAD": "v"}}},
	}
	for _, b := range bad {
		if _, err := ValidateMCPServers(b, true); err == nil {
			t.Errorf("ValidateMCPServers(%+v) succeeded, want error", b)
		}
	}
}

func TestCodexMCPOverrides(t *testing.T) {
	servers, _ := ValidateMCPServers(map[string]MCPServer{
		"fs":     {Command: "npx", Args: []string{"-y", `pkg"q`}, Env: map[string]string{"K": "v"}},
		"remote": {URL: "https://mcp.example.com/mcp", Headers: map[string]string{"Authorization": "Bearer x"}},
	}, true)
	got := strings.Join(codexMCPOverrides(servers), " ")
	want := `-c mcp_servers.fs.command="npx" -c mcp_servers.fs.args=["-y", "pkg\"q"] -c mcp_servers.fs.env={"K" = "v"} ` +
		`-c mcp_servers.remote.url="https://mcp.example.com/mcp" -c mcp_servers.remote.http_headers={"Authorization" = "Bearer x"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	// Overrides must precede "resume" so they bind to `codex exec`.
	args := (&Codex{}).args(Request{Prompt: "p", NativeSessionID: "sid", MCPServers: servers})
	if slices.Index(args, "-c") > slices.Index(args, "resume") {
		t.Fatalf("-c after resume: %v", args)
	}
}

func TestACPMCPServers(t *testing.T) {
	if got, _ := json.Marshal(acpMCPServers(nil)); string(got) != "[]" {
		t.Fatalf("no servers = %s, want []", got)
	}
	servers, _ := ValidateMCPServers(map[string]MCPServer{
		"fs":     {Command: "npx", Env: map[string]string{"K": "v"}},
		"remote": {URL: "https://mcp.example.com/mcp", Headers: map[string]string{"Authorization": "Bearer x"}},
	}, true)
	got, _ := json.Marshal(acpMCPServers(servers))
	want := `[{"args":[],"command":"npx","env":[{"name":"K","value":"v"}],"name":"fs"},` +
		`{"headers":[{"name":"Authorization","value":"Bearer x"}],"name":"remote","type":"http","url":"https://mcp.example.com/mcp"}]`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestClaudeMCPTempFile(t *testing.T) {
	servers, _ := ValidateMCPServers(map[string]MCPServer{"remote": {URL: "https://x.example/mcp"}}, false)
	path, cleanup, err := writeTempJSON(servers)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	var cfg struct {
		MCPServers map[string]MCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil || cfg.MCPServers["remote"].URL != "https://x.example/mcp" || cfg.MCPServers["remote"].Type != "http" {
		t.Fatalf("config = %s (%v)", data, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("temp file not removed")
	}
}
