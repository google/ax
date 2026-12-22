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
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseAndBuildForkArgs(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "cfg.json")
	if err := os.WriteFile(cfgFile, []byte(`{"mode":"strict"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	flags, err := parseForkArgs([]string{
		"task", "src-task",
		"--name", "fork-1",
		"--gateway", "gw-verify",
		"--config", "@" + cfgFile,
		"--", "go", "test", "-v", "./...",
	})
	if err != nil {
		t.Fatalf("parseForkArgs: %v", err)
	}
	req, err := buildForkRequest("dev", flags)
	if err != nil {
		t.Fatalf("buildForkRequest: %v", err)
	}
	if req.Atespace != "dev" || req.SourceTask != "src-task" || req.Name != "fork-1" {
		t.Fatalf("unexpected request metadata: %+v", req)
	}
	ov := req.Overrides
	if ov.GetGateway().GetName() != "gw-verify" || ov.Debug != nil {
		t.Fatalf("unexpected overrides: %+v", ov)
	}
	if got := ov.GetConfig().AsMap()["mode"]; got != "strict" {
		t.Fatalf("config.mode = %v, want strict", got)
	}
	if !slices.Equal(ov.Commands, []string{"go", "test", "-v", "./..."}) {
		t.Fatalf("commands = %v", ov.Commands)
	}

	noGWFlags, err := parseForkArgs([]string{"task", "src-task", "--name", "fork-2", "--no-gateway", "--debug=false", "--", "go", "test"})
	if err != nil {
		t.Fatalf("parseForkArgs(--no-gateway): %v", err)
	}
	noGWReq, err := buildForkRequest("dev", noGWFlags)
	if err != nil {
		t.Fatalf("buildForkRequest(--no-gateway): %v", err)
	}
	if !noGWReq.Overrides.NoGateway || noGWReq.Overrides.Gateway != nil {
		t.Fatalf("unexpected no-gateway overrides: %+v", noGWReq.Overrides)
	}
	if noGWReq.Overrides.Debug == nil || noGWReq.Overrides.GetDebug() {
		t.Fatalf("debug = %v, want *false", noGWReq.Overrides.Debug)
	}

	dbgFlags, err := parseForkArgs([]string{"task", "src-task", "--name", "fork-3", "--debug"})
	if err != nil {
		t.Fatalf("parseForkArgs(--debug): %v", err)
	}
	dbgReq, err := buildForkRequest("dev", dbgFlags)
	if err != nil {
		t.Fatalf("buildForkRequest(--debug): %v", err)
	}
	if dbgReq.Overrides.Debug == nil || !dbgReq.Overrides.GetDebug() {
		t.Fatalf("debug = %v, want *true", dbgReq.Overrides.Debug)
	}
}

func TestParseForkArgs_Errors(t *testing.T) {
	cases := [][]string{
		{},
		{"task"},
		{"task", "src"},
		{"task", "src", "--name", "f1", "--gateway", "gw", "--no-gateway", "--", "true"},
	}
	for _, args := range cases {
		if _, err := parseForkArgs(args); err == nil {
			t.Errorf("parseForkArgs(%v): expected error, got nil", args)
		}
	}

	flags, err := parseForkArgs([]string{"--help"})
	if err != nil || !flags.help {
		t.Fatalf("parseForkArgs(--help) = %+v, %v; want help=true", flags, err)
	}

	flags, err = parseForkArgs([]string{"task", "src", "--name", "f1", "--config", "[1,2]", "--", "true"})
	if err != nil {
		t.Fatalf("parseForkArgs: %v", err)
	}
	if _, err := buildForkRequest("default", flags); err == nil {
		t.Fatalf("expected error for non-object JSON config")
	}
}
