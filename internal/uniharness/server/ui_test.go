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

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/google/ax/internal/uniharness/harness"
	"github.com/google/ax/internal/uniharness/session"
)

func TestUI(t *testing.T) {
	ts := newTestServer(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.Get(ts.URL + "/ui")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/ui/" {
		t.Fatalf("/ui = %d %q, want redirect to /ui/", resp.StatusCode, resp.Header.Get("Location"))
	}

	for path, ctype := range map[string]string{
		"/ui/":            "text/html",
		"/ui/app.js":      "javascript",
		"/ui/markdown.js": "javascript",
		"/ui/style.css":   "text/css",
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), ctype) || len(body) == 0 {
			t.Fatalf("%s = %d %q (%d bytes)", path, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("%s CSP = %q", path, csp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s missing nosniff", path)
		}
	}

	if resp, _ := http.Get(ts.URL + "/ui/missing.js"); resp.StatusCode != 404 {
		t.Fatalf("missing file = %d", resp.StatusCode)
	}
	// The private UI bridge keeps its own, stricter CSP.
	if resp, _ := http.Get(ts.URL + "/ui/api/meta"); !strings.HasPrefix(resp.Header.Get("Content-Security-Policy"), "default-src 'none'; frame-ancestors") {
		t.Fatalf("bridge CSP = %q", resp.Header.Get("Content-Security-Policy"))
	}
}

// The UI must never insert HTML from data, and must not need inline code.
func TestUISourceIsSafe(t *testing.T) {
	app, _ := uiFiles.ReadFile("ui/app.js")
	md, _ := uiFiles.ReadFile("ui/markdown.js")
	js := append(append([]byte{}, app...), md...)
	html, _ := uiFiles.ReadFile("ui/index.html")
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "alert(", "confirm(", "prompt("} {
		if strings.Contains(string(js), bad) {
			t.Errorf("app.js uses %s", bad)
		}
	}
	if regexp.MustCompile(`<script>|<style>|\son[a-z]+=|style="`).Match(html) {
		t.Error("index.html contains inline script, style or event handler")
	}
}

// TestMarkdownRenderer runs the UI's Markdown renderer tests in Node, when
// Node is installed.
func TestMarkdownRenderer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	out, err := exec.Command(node, "testdata/markdown_test.js", "ui/markdown.js").CombinedOutput()
	if err != nil {
		t.Fatalf("markdown tests failed: %v\n%s", err, out)
	}
}

func TestDisallowUI(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := session.NewManager(session.Config{WorkDir: t.TempDir(), Logger: log}, harness.NewRegistry(echoHarness{}))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(mgr, Config{Agent: "echo", DisallowUI: true, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(func() { ts.Close(); mgr.Shutdown() })
	for _, path := range []string{"/ui", "/ui/", "/ui/app.js", "/ui/api/meta"} {
		r, m := do(t, ts, "GET", path, "")
		if r.StatusCode != 404 {
			t.Errorf("GET %s = %d %v, want 404", path, r.StatusCode, m)
		}
	}
}
