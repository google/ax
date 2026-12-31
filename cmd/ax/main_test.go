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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/server"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/internal/store/memory"
	"github.com/google/ax/internal/substrate/substratetest"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCreateAtespace(t *testing.T) {
	// Exercise flag parsing and dispatch as well as the resource RPCs.
	binary := filepath.Join(t.TempDir(), "ax")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building CLI: %v\n%s", err, output)
	}
	for _, kind := range []string{"Task", "Workspace", "Gateway", "Model"} {
		for _, tc := range []struct {
			name             string
			manifestAtespace string
			flags            []string
			wantAtespace     string
			wantErr          string
		}{
			{name: "default", wantAtespace: "default"},
			{name: "flag only", flags: []string{"-a", "team-a"}, wantAtespace: "team-a"},
			{name: "manifest only", manifestAtespace: "team-a", wantAtespace: "team-a"},
			{name: "matching", manifestAtespace: "team-a", flags: []string{"--atespace", "team-a"}, wantAtespace: "team-a"},
			{name: "conflicting", manifestAtespace: "team-a", flags: []string{"--atespace=team-b"}, wantErr: `metadata.atespace "team-a" does not match --atespace "team-b"`},
			{name: "explicit default", manifestAtespace: "team-a", flags: []string{"-a", "default"}, wantErr: `metadata.atespace "team-a" does not match --atespace "default"`},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				s := memory.NewStore()
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
				t.Cleanup(srv.Stop)
				go func() { _ = srv.Serve(listener) }()

				path := filepath.Join(t.TempDir(), "resource.yaml")
				manifest := fmt.Sprintf("apiVersion: ax.io/v1alpha1\nkind: %s\nmetadata:\n  name: example\n", kind)
				if tc.manifestAtespace != "" {
					manifest += fmt.Sprintf("  atespace: %q\n", tc.manifestAtespace)
				}
				if kind == "Task" {
					manifest += "spec:\n  profile:\n    image: alpine\n"
				} else {
					manifest += "spec: {}\n"
				}
				if err := os.WriteFile(path, []byte(manifest), 0600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				args := append([]string{"--server", listener.Addr().String(), "create", "-f", path}, tc.flags...)
				output, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
				if tc.wantErr != "" {
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(output), tc.wantErr) {
						t.Fatalf("expected exit 1 with %q, got %v\n%s", tc.wantErr, err, output)
					}
				} else {
					wantOutput := strings.ToLower(kind) + ".ax.io/example created\n"
					if err != nil || string(output) != wantOutput {
						t.Fatalf("expected %q, got %v\n%s", wantOutput, err, output)
					}
					// Resources are immutable, so creating one again fails.
					output, err = exec.CommandContext(ctx, binary, args...).CombinedOutput()
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(output), "already exists") {
						t.Fatalf("expected exit 1 with %q on the second create, got %v\n%s", "already exists", err, output)
					}
				}

				for _, atespace := range []string{"default", "team-a", "team-b"} {
					var meta *v1alpha1.ObjectMeta
					var getErr error
					switch kind {
					case "Task":
						resource, err := s.GetTask(ctx, atespace, "example")
						meta, getErr = resource.GetMetadata(), err
					case "Workspace":
						resource, err := s.GetWorkspace(ctx, atespace, "example")
						meta, getErr = resource.GetMetadata(), err
					case "Gateway":
						resource, err := s.GetGateway(ctx, atespace, "example")
						meta, getErr = resource.GetMetadata(), err
					case "Model":
						resource, err := s.GetModel(ctx, atespace, "example")
						meta, getErr = resource.GetMetadata(), err
					}
					if atespace == tc.wantAtespace {
						if getErr != nil || meta.GetAtespace() != atespace {
							t.Errorf("expected resource in %q, got metadata %v, error %v", atespace, meta, getErr)
						}
					} else if !errors.Is(getErr, store.ErrNotFound) {
						t.Errorf("expected no resource in %q, got metadata %v, error %v", atespace, meta, getErr)
					}
				}
			})
		}
	}
}

func TestRunCreateEmptyDocuments(t *testing.T) {
	const first = "apiVersion: ax.io/v1alpha1\nkind: Workspace\nmetadata:\n  name: first\nspec: {}\n"
	second := strings.Replace(first, "name: first", "name: second", 1)
	for _, tc := range []struct {
		name      string
		manifest  string
		wantNames []string
		wantErr   string
	}{
		{name: "empty file"},
		{name: "empty documents only", manifest: "---\n# empty\n---\n"},
		{name: "leading empty document", manifest: "---\n---\n" + first, wantNames: []string{"first"}},
		{name: "trailing separator", manifest: first + "---\n", wantNames: []string{"first"}},
		{name: "middle empty documents", manifest: first + "---\n# empty\n---\n---\n" + second, wantNames: []string{"first", "second"}},
		{name: "missing kind", manifest: first + "---\n---\n{}\n---\n" + second, wantNames: []string{"first"}, wantErr: "creating document 3: missing kind"},
		{name: "explicit null", manifest: "null\n", wantErr: "creating document 1: missing kind"},
		{name: "tagged null", manifest: "!!null\n", wantErr: "creating document 1: missing kind"},
		{name: "tagged quoted null", manifest: "!!null \"\"\n", wantErr: "creating document 1: missing kind"},
		{name: "empty string", manifest: "\"\"\n", wantErr: "creating document 1: reading kind"},
		{name: "invalid YAML", manifest: first + "---\n[\n", wantNames: []string{"first"}, wantErr: "decoding document 2:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := memory.NewStore()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
			t.Cleanup(srv.Stop)
			go func() { _ = srv.Serve(listener) }()

			path := filepath.Join(t.TempDir(), "manifest.yaml")
			if err := os.WriteFile(path, []byte(tc.manifest), 0600); err != nil {
				t.Fatal(err)
			}
			// runCreate writes to os.Stdout, so these subtests must remain sequential.
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			stdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() {
				os.Stdout = stdout
				_ = output.Close()
			})

			runErr := runCreate(listener.Addr().String(), nil, []string{"-f", path})
			if tc.wantErr == "" {
				if runErr != nil {
					t.Fatal(runErr)
				}
			} else if runErr == nil || !strings.Contains(runErr.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, runErr)
			}
			var wantOutput strings.Builder
			for _, name := range tc.wantNames {
				if _, err := s.GetWorkspace(context.Background(), "default", name); err != nil {
					t.Fatalf("expected workspace %q to be created: %v", name, err)
				}
				wantOutput.WriteString("workspace.ax.io/" + name + " created\n")
			}
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != wantOutput.String() {
				t.Fatalf("expected output %q, got %q", wantOutput.String(), data)
			}
		})
	}
}

func TestRunCreateURL(t *testing.T) {
	const first = "apiVersion: ax.io/v1alpha1\nkind: Workspace\nmetadata:\n  name: first\nspec: {}\n"
	second := strings.Replace(first, "name: first", "name: second", 1)

	if manifestHTTPClient.Timeout <= 0 {
		t.Fatalf("expected positive manifestHTTPClient.Timeout, got %v", manifestHTTPClient.Timeout)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ok.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(first + "---\n" + second))
	})
	mux.HandleFunc("/bad.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[\n"))
	})
	mux.HandleFunc("/nocontent.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/missing.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/error.yaml", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/exact-limit.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(first + "# " + strings.Repeat("a", maxManifestBytes-len(first)-2)))
	})
	mux.HandleFunc("/oversized.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(first + "# " + strings.Repeat("a", maxManifestBytes)))
	})
	mux.HandleFunc("/slow.yaml", func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	mux.HandleFunc("/loop.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop.yaml", http.StatusFound)
	})
	mux.HandleFunc("/downgrade-file.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	})
	var httpSrv, tlsSrv *httptest.Server
	mux.HandleFunc("/downgrade.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSrv.URL+"/ok.yaml", http.StatusFound)
	})
	mux.HandleFunc("/upgrade.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsSrv.URL+"/ok.yaml", http.StatusFound)
	})
	mux.HandleFunc("/upgrade-then-downgrade.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsSrv.URL+"/downgrade.yaml", http.StatusFound)
	})
	httpSrv = httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	tlsSrv = httptest.NewTLSServer(mux)
	t.Cleanup(tlsSrv.Close)
	// Inherit the production client's Timeout and CheckRedirect so tests exercise them directly.
	tlsClient := *manifestHTTPClient
	tlsClient.Transport = tlsSrv.Client().Transport
	shortTimeoutClient := *manifestHTTPClient
	shortTimeoutClient.Timeout = 50 * time.Millisecond

	for _, tc := range []struct {
		name      string
		flag      string
		url       string
		client    *http.Client
		wantNames []string
		wantErr   string
		forbidErr string
	}{
		{name: "http multi-doc", flag: "-f", url: httpSrv.URL + "/ok.yaml", wantNames: []string{"first", "second"}},
		{name: "uppercase scheme", flag: "-f", url: strings.Replace(httpSrv.URL, "http://", "HTTP://", 1) + "/ok.yaml", wantNames: []string{"first", "second"}},
		{name: "long file flag", flag: "--file", url: httpSrv.URL + "/ok.yaml", wantNames: []string{"first", "second"}},
		{name: "https", flag: "-f", url: tlsSrv.URL + "/ok.yaml", client: &tlsClient, wantNames: []string{"first", "second"}},
		{name: "http to https redirect", flag: "-f", url: httpSrv.URL + "/upgrade.yaml", client: &tlsClient, wantNames: []string{"first", "second"}},
		{name: "http to https to http redirect refused", flag: "-f", url: httpSrv.URL + "/upgrade-then-downgrade.yaml", client: &tlsClient, wantErr: `refusing redirect from https to "http"`},
		{name: "https to http redirect refused", flag: "-f", url: tlsSrv.URL + "/downgrade.yaml", client: &tlsClient, wantErr: `refusing redirect from https to "http"`},
		{name: "https to file redirect refused", flag: "-f", url: tlsSrv.URL + "/downgrade-file.yaml", client: &tlsClient, wantErr: `refusing redirect from https to "file"`},
		{name: "redirect loop", flag: "-f", url: httpSrv.URL + "/loop.yaml", wantErr: "stopped after 10 redirects"},
		{name: "no content", flag: "-f", url: httpSrv.URL + "/nocontent.yaml", wantErr: "unexpected HTTP status 204"},
		{name: "not found", flag: "-f", url: httpSrv.URL + "/missing.yaml", wantErr: "unexpected HTTP status 404"},
		{name: "credentials redacted on error", flag: "-f", url: strings.Replace(httpSrv.URL, "http://", "http://user:s3cret@", 1) + "/missing.yaml", wantErr: "unexpected HTTP status 404", forbidErr: "s3cret"},
		{name: "credentials redacted on invalid YAML", flag: "-f", url: strings.Replace(httpSrv.URL, "http://", "http://user:s3cret@", 1) + "/bad.yaml", wantErr: "decoding document 1:", forbidErr: "s3cret"},
		{name: "server error", flag: "-f", url: httpSrv.URL + "/error.yaml", wantErr: "unexpected HTTP status 500"},
		{name: "exact size limit", flag: "-f", url: httpSrv.URL + "/exact-limit.yaml", wantNames: []string{"first"}},
		{name: "exceeds size limit", flag: "-f", url: httpSrv.URL + "/oversized.yaml", wantErr: "manifest exceeds"},
		{name: "timeout", flag: "-f", url: httpSrv.URL + "/slow.yaml", client: &shortTimeoutClient, wantErr: "Client.Timeout"},
		{name: "non-http prefix falls back to file", flag: "-f", url: "httpx://example.com/a.yaml", wantErr: "no such file or directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.client != nil {
				prev := manifestHTTPClient
				manifestHTTPClient = tc.client
				t.Cleanup(func() { manifestHTTPClient = prev })
			}
			s := memory.NewStore()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
			t.Cleanup(srv.Stop)
			go func() { _ = srv.Serve(listener) }()

			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			stdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() {
				os.Stdout = stdout
				_ = output.Close()
			})

			runErr := runCreate(listener.Addr().String(), nil, []string{tc.flag, tc.url})
			if tc.wantErr == "" {
				if runErr != nil {
					t.Fatal(runErr)
				}
			} else if runErr == nil || !strings.Contains(runErr.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, runErr)
			}
			if tc.forbidErr != "" && runErr != nil && strings.Contains(runErr.Error(), tc.forbidErr) {
				t.Fatalf("expected error not to contain %q, got %v", tc.forbidErr, runErr)
			}
			var wantOutput strings.Builder
			for _, name := range tc.wantNames {
				if _, err := s.GetWorkspace(context.Background(), "default", name); err != nil {
					t.Fatalf("expected workspace %q to be created: %v", name, err)
				}
				wantOutput.WriteString("workspace.ax.io/" + name + " created\n")
			}
			if len(tc.wantNames) == 0 {
				if _, err := s.GetWorkspace(context.Background(), "default", "first"); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("expected no workspace created on fetch failure, got %v", err)
				}
			}
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != wantOutput.String() {
				t.Fatalf("expected output %q, got %q", wantOutput.String(), data)
			}
		})
	}
}

func TestRunCreateMultipleFiles(t *testing.T) {
	workspace := func(name string) string {
		return "apiVersion: ax.io/v1alpha1\nkind: Workspace\nmetadata:\n  name: " + name + "\nspec: {}\n"
	}
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a := writeFile("a.yaml", workspace("first"))
	b := writeFile("b.yaml", workspace("second"))
	invalid := writeFile("invalid.yaml", "{}\n")
	missing := filepath.Join(dir, "missing.yaml")

	for _, tc := range []struct {
		name      string
		args      []string
		wantNames []string
		wantErr   string
	}{
		{name: "two files", args: []string{"-f", a, "-f", b}, wantNames: []string{"first", "second"}},
		{name: "long and equals flags", args: []string{"--file=" + b, "-f=" + a}, wantNames: []string{"second", "first"}},
		{name: "missing second file", args: []string{"-f", a, "-f", missing}, wantErr: "reading " + missing},
		{name: "trailing flag", args: []string{"-f", a, "-f"}, wantErr: "-f requires a file path, URL, or - for stdin"},
		{name: "extra argument", args: []string{"-f", a, b}, wantErr: fmt.Sprintf("unexpected argument %q", b)},
		{name: "unknown flag", args: []string{"-f", a, "--dry-run"}, wantErr: `unknown flag "--dry-run"`},
		{name: "invalid second file", args: []string{"-f", a, "-f", invalid, "-f", b}, wantNames: []string{"first"}, wantErr: invalid + ": creating document 1: missing kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := memory.NewStore()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
			t.Cleanup(srv.Stop)
			go func() { _ = srv.Serve(listener) }()

			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			origStdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() {
				os.Stdout = origStdout
				_ = output.Close()
			})

			runErr := runCreate(listener.Addr().String(), nil, tc.args)
			if tc.wantErr == "" && runErr != nil {
				t.Fatal(runErr)
			}
			if tc.wantErr != "" && (runErr == nil || !strings.Contains(runErr.Error(), tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, runErr)
			}

			var wantOutput strings.Builder
			for _, name := range tc.wantNames {
				wantOutput.WriteString("workspace.ax.io/" + name + " created\n")
			}
			gotOut, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(gotOut) != wantOutput.String() {
				t.Fatalf("expected output %q, got %q", wantOutput.String(), gotOut)
			}
			workspaces, err := s.ListWorkspaces(context.Background(), "default", 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(workspaces) != len(tc.wantNames) {
				t.Fatalf("expected %d workspaces, got %d", len(tc.wantNames), len(workspaces))
			}
		})
	}
}

func TestParseGetArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    getFlags
		wantErr string
	}{
		{args: []string{"--output=yaml", "tasks"}, want: getFlags{args: []string{"tasks"}, output: "yaml"}},
		{args: []string{"task", "demo", "-o=table"}, want: getFlags{args: []string{"task", "demo"}, output: "table"}},
		{args: []string{"tasks", "-o"}, wantErr: "requires a value"},
		{args: []string{"tasks", "-o", "wide"}, wantErr: `unsupported output format "wide"`},
		{args: []string{"tasks", "-A"}, wantErr: `unknown flag "-A"`},
		{args: []string{"-o", "json"}, wantErr: "specify resource to get"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got, err := parseGetArgs(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseGetArgs(%q) error = %v, want one with %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGetArgs(%q) error = %v", tc.args, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseGetArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestRunGetResourceAliases(t *testing.T) {
	const atespace = "test-space"
	const clearScreen = "\x1b[2J"
	s := memory.NewStore()
	for _, name := range []string{"target", "other"} {
		meta := &v1alpha1.ObjectMeta{Name: name, Atespace: atespace}
		if err := s.SaveTask(context.Background(), &v1alpha1.Task{Metadata: meta, Spec: &v1alpha1.TaskSpec{Goal: &v1alpha1.Goal{Text: clearScreen}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveWorkspace(context.Background(), &v1alpha1.Workspace{Metadata: meta, Status: &v1alpha1.WorkspaceStatus{LastSetupError: clearScreen}}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveGateway(context.Background(), &v1alpha1.Gateway{Metadata: meta, Spec: &v1alpha1.GatewaySpec{Egress: []*ateapipb.EgressRule{{Https: &ateapipb.HttpsRule{Hostnames: []string{clearScreen}}}}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveModel(context.Background(), &v1alpha1.Model{Metadata: meta, Spec: &v1alpha1.ModelSpec{Provider: clearScreen}}); err != nil {
			t.Fatal(err)
		}
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
	t.Cleanup(srv.Stop)
	go func() { _ = srv.Serve(listener) }()

	for _, resource := range []string{"task", "workspace", "gateway", "model"} {
		for _, alias := range []string{resource, resource + "s"} {
			for _, tc := range []struct {
				name         string
				resourceName string
				output       string
			}{
				{name: "list"},
				{name: "list json", output: "json"},
				{name: "list yaml", output: "yaml"},
				{name: "get", resourceName: "target"},
				{name: "get json", resourceName: "target", output: "json"},
				{name: "get yaml", resourceName: "target", output: "yaml"},
				{name: "missing", resourceName: "missing"},
				{name: "describe", resourceName: "target"},
			} {
				t.Run(alias+"/"+tc.name, func(t *testing.T) {
					// runGet writes to os.Stdout, so these subtests must remain sequential.
					output, err := os.CreateTemp(t.TempDir(), "stdout")
					if err != nil {
						t.Fatal(err)
					}
					stdout := os.Stdout
					os.Stdout = output
					t.Cleanup(func() {
						os.Stdout = stdout
						_ = output.Close()
					})

					args := []string{alias}
					if tc.resourceName != "" {
						args = append(args, tc.resourceName)
					}
					if tc.output != "" {
						args = append(args, "-o", tc.output)
					}
					flags, err := parseGetArgs(args)
					if err != nil {
						t.Fatal(err)
					}
					var runErr error
					if tc.name == "describe" {
						runErr = runDescribe(listener.Addr().String(), atespace, args)
					} else {
						runErr = runGet(listener.Addr().String(), atespace, flags)
					}
					data, err := os.ReadFile(output.Name())
					if err != nil {
						t.Fatal(err)
					}
					if tc.name == "missing" {
						if status.Code(runErr) != codes.NotFound {
							t.Fatalf("expected NotFound, got %v; output: %s", runErr, data)
						}
						if len(data) != 0 {
							t.Fatalf("unexpected output for missing resource: %s", data)
						}
						return
					}
					if runErr != nil {
						t.Fatal(runErr)
					}
					if strings.Contains(string(data), clearScreen) {
						t.Fatalf("expected the escape code as text, got %q", data)
					}
					if tc.name == "describe" {
						return
					}
					if isJSON := strings.HasPrefix(string(data), "{\n  \""); isJSON != (tc.output == "json") {
						t.Fatalf("unexpected output format: %s", data)
					}
					type resourceMeta struct {
						Metadata struct {
							Name     string `yaml:"name"`
							Atespace string `yaml:"atespace"`
						} `yaml:"metadata"`
					}
					if tc.name == "list json" || tc.name == "list yaml" {
						// JSON is YAML too.
						var got map[string][]resourceMeta
						if err := yaml.Unmarshal(data, &got); err != nil {
							t.Fatalf("expected a list response, got %q: %v", data, err)
						}
						if len(got) != 1 || len(got[resource+"s"]) != 2 {
							t.Fatalf("expected two resources under %q, got %s", resource+"s", data)
						}
						return
					}
					if tc.name == "get json" || tc.name == "get yaml" {
						var got resourceMeta
						if err := yaml.Unmarshal(data, &got); err != nil {
							t.Fatalf("expected resource YAML, got %q: %v", data, err)
						}
						if got.Metadata.Name != tc.resourceName || got.Metadata.Atespace != atespace {
							t.Fatalf("unexpected resource metadata: %+v", got.Metadata)
						}
						return
					}
					rows := strings.Split(strings.TrimSpace(string(data)), "\n")
					if tc.name == "get" {
						if len(rows) != 2 || strings.Fields(rows[1])[0] != tc.resourceName {
							t.Fatalf("expected header and one resource, got %q", data)
						}
						return
					}
					if len(rows) != 3 {
						t.Fatalf("expected header and two resources, got %q", data)
					}
					seen := make(map[string]bool)
					for _, row := range rows[1:] {
						fields := strings.Fields(row)
						if len(fields) < 2 || fields[1] != atespace {
							t.Fatalf("unexpected resource row: %q", row)
						}
						seen[fields[0]] = true
					}
					if !seen["target"] || !seen["other"] {
						t.Fatalf("expected both resources, got %q", data)
					}
				})
			}
		}
	}
}

// TestRunGetListsEveryPage checks that `ax get <kind>` follows the next page
// token instead of stopping after the first page.
func TestRunGetListsEveryPage(t *testing.T) {
	// One resource more than a page of the default size.
	const atespace, count = "test-space", 51
	s := memory.NewStore()
	for i := range count {
		meta := &v1alpha1.ObjectMeta{Name: fmt.Sprintf("r%02d", i), Atespace: atespace}
		if err := s.SaveTask(context.Background(), &v1alpha1.Task{Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveWorkspace(context.Background(), &v1alpha1.Workspace{Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveGateway(context.Background(), &v1alpha1.Gateway{Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveModel(context.Background(), &v1alpha1.Model{Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewServer(s, newTestTaskManager(substratetest.NewServer(t))).GRPCServer()
	t.Cleanup(srv.Stop)
	go func() { _ = srv.Serve(listener) }()

	for _, resource := range []string{"tasks", "workspaces", "gateways", "models"} {
		t.Run(resource, func(t *testing.T) {
			// runGet writes to os.Stdout, so these subtests must remain sequential.
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			stdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() {
				os.Stdout = stdout
				_ = output.Close()
			})

			if err := runGet(listener.Addr().String(), atespace, getFlags{args: []string{resource}, output: "table"}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if rows := strings.Split(strings.TrimSpace(string(data)), "\n"); len(rows) != count+1 {
				t.Fatalf("expected header and %d resources, got %d rows", count, len(rows))
			}
		})
	}
}

// newTestTaskManager returns a TaskManager that runs tasks on sub.
func newTestTaskManager(sub *substratetest.Server) *controller.TaskManager {
	return controller.NewTaskManager(sub.Client())
}

func TestRunDeleteTask(t *testing.T) {
	s := memory.NewStore()
	meta := &v1alpha1.ObjectMeta{Name: "task-to-delete", Atespace: "default"}
	if err := s.SaveTask(context.Background(), &v1alpha1.Task{Metadata: meta}); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deleted := make(chan struct{})
	sub := substratetest.NewServer(t)
	sub.SetOnDeleteActor(func() {
		time.Sleep(100 * time.Millisecond)
		close(deleted)
	})
	srv := server.NewServer(s, newTestTaskManager(sub)).GRPCServer()
	t.Cleanup(srv.Stop)
	go func() { _ = srv.Serve(listener) }()

	output, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = output
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = output.Close()
	})

	runErr := runDelete(listener.Addr().String(), "default", []string{"task", "task-to-delete"})
	if runErr != nil {
		t.Fatalf("runDelete failed: %v", runErr)
	}

	// Verify actor deletion finished before runDelete returned
	select {
	case <-deleted:
	default:
		t.Fatal("expected actor deletion to complete before runDelete returned")
	}

	data, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	wantOutput := "task.ax.io/task-to-delete deleted\n"
	if string(data) != wantOutput {
		t.Fatalf("expected output %q, got %q", wantOutput, string(data))
	}

	// Verify task is deleted from store
	_, err = s.GetTask(context.Background(), "default", "task-to-delete")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected task to be NotFound after deletion, got %v", err)
	}
}

func TestParseGlobalArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want globalArgs
	}{
		{
			name: "flags before and after the command",
			args: []string{"-a", "team", "get", "tasks", "--namespace=ax"},
			want: globalArgs{cmd: "get", args: []string{"tasks"}, atespace: "team", atespaceExplicit: true, namespace: "ax"},
		},
		{
			name: "omitted atespace is not explicit",
			args: []string{"create", "-f", "resource.yaml"},
			want: globalArgs{cmd: "create", args: []string{"-f", "resource.yaml"}, atespace: "default", namespace: "ax-system"},
		},
		{
			name: "explicit default atespace",
			args: []string{"create", "-a", "default"},
			want: globalArgs{cmd: "create", atespace: "default", atespaceExplicit: true, namespace: "ax-system"},
		},
		{
			name: "long atespace flag",
			args: []string{"create", "--atespace", "team"},
			want: globalArgs{cmd: "create", atespace: "team", atespaceExplicit: true, namespace: "ax-system"},
		},
		{
			name: "atespace with equals",
			args: []string{"create", "--atespace=team"},
			want: globalArgs{cmd: "create", atespace: "team", atespaceExplicit: true, namespace: "ax-system"},
		},
		{
			name: "explicit default with equals",
			args: []string{"create", "--atespace=default"},
			want: globalArgs{cmd: "create", atespace: "default", atespaceExplicit: true, namespace: "ax-system"},
		},
		{
			name: "last atespace flag wins",
			args: []string{"-a", "team", "create", "--atespace=default"},
			want: globalArgs{cmd: "create", atespace: "default", atespaceExplicit: true, namespace: "ax-system"},
		},
		{
			name: "flags after -- belong to the remote command",
			args: []string{"ssh", "task123", "--", "cmd", "-n", "foo", "-a", "file", "--atespace", "remote", "--atespace=remote"},
			want: globalArgs{
				cmd:       "ssh",
				args:      []string{"task123", "--", "cmd", "-n", "foo", "-a", "file", "--atespace", "remote", "--atespace=remote"},
				atespace:  "default",
				namespace: "ax-system",
			},
		},
		{
			name: "global flags before -- still apply",
			args: []string{"ssh", "-a", "team", "task123", "--", "cmd", "--context=x", "--atespace=remote"},
			want: globalArgs{
				cmd:              "ssh",
				args:             []string{"task123", "--", "cmd", "--context=x", "--atespace=remote"},
				atespace:         "team",
				atespaceExplicit: true,
				namespace:        "ax-system",
			},
		},
		{
			name: "trace flag",
			args: []string{"--trace", "get", "tasks"},
			want: globalArgs{cmd: "get", args: []string{"tasks"}, atespace: "default", namespace: "ax-system", trace: true},
		},
		{
			name: "trace after -- belongs to the remote command",
			args: []string{"ssh", "task123", "--", "app", "--trace"},
			want: globalArgs{cmd: "ssh", args: []string{"task123", "--", "app", "--trace"}, atespace: "default", namespace: "ax-system"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseGlobalArgs(tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseGlobalArgs(%q) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

func TestParseSSHArgs(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantTask    string
		wantCommand []string
		wantHelp    bool
		wantErr     bool
	}{
		{name: "long help", args: []string{"--help"}, wantHelp: true},
		{name: "short help", args: []string{"-h"}, wantHelp: true},
		{name: "no args", args: nil, wantErr: true},
		{name: "no task before --", args: []string{"--", "ls"}, wantErr: true},
		{name: "unknown flag", args: []string{"--verbose", "task123"}, wantErr: true},
		{name: "default shell", args: []string{"task123"}, wantTask: "task123", wantCommand: []string{"/bin/sh"}},
		{
			name:        "command after --",
			args:        []string{"task123", "--", "ls", "-la", "/workspace"},
			wantTask:    "task123",
			wantCommand: []string{"ls", "-la", "/workspace"},
		},
		{
			name:        "command without --",
			args:        []string{"task123", "python3", "main.py"},
			wantTask:    "task123",
			wantCommand: []string{"python3", "main.py"},
		},
		{
			name:        "later -- is kept with leading --",
			args:        []string{"task123", "--", "git", "log", "--", "file"},
			wantTask:    "task123",
			wantCommand: []string{"git", "log", "--", "file"},
		},
		{
			name:        "later -- is kept without leading --",
			args:        []string{"task123", "git", "log", "--", "file"},
			wantTask:    "task123",
			wantCommand: []string{"git", "log", "--", "file"},
		},
		{
			name:        "help after the task name goes to the remote command",
			args:        []string{"task123", "--", "git", "--help"},
			wantTask:    "task123",
			wantCommand: []string{"git", "--help"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task, command, help, err := parseSSHArgs(tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSSHArgs(%q) error = %v, wantErr %v", tt.args, err, tt.wantErr)
			}
			if task != tt.wantTask || help != tt.wantHelp || !reflect.DeepEqual(command, tt.wantCommand) {
				t.Errorf("parseSSHArgs(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tt.args, task, command, help, tt.wantTask, tt.wantCommand, tt.wantHelp)
			}
		})
	}
}

func TestParseGlobalArgsNamespacePrecedence(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
		want string
	}{
		{
			name: "defaults to ax-system",
			args: []string{"ssh", "task123"},
			want: "ax-system",
		},
		{
			name: "falls back to AX_SYSTEM_NAMESPACE when -n omitted",
			env:  "env-ax-system",
			args: []string{"ssh", "task123"},
			want: "env-ax-system",
		},
		{
			name: "explicit -n overrides AX_SYSTEM_NAMESPACE",
			env:  "env-ax-system",
			args: []string{"-n", "flag-ax-system", "ssh", "task123"},
			want: "flag-ax-system",
		},
		{
			name: "explicit default --namespace=ax-system overrides AX_SYSTEM_NAMESPACE",
			env:  "env-ax-system",
			args: []string{"--namespace=ax-system", "ssh", "task123"},
			want: "ax-system",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AX_SYSTEM_NAMESPACE", tt.env)
			if got := parseGlobalArgs(tt.args).namespace; got != tt.want {
				t.Errorf("parseGlobalArgs(%q).namespace with env=%q = %q, want %q", tt.args, tt.env, got, tt.want)
			}
		})
	}
}

func TestRunDescribeShowsLiveActorUID(t *testing.T) {
	sub := substratetest.NewServer(t)
	srv := server.NewServer(memory.NewStore(), newTestTaskManager(sub))
	if _, err := srv.CreateTask(t.Context(), &v1alpha1.CreateTaskRequest{Task: &v1alpha1.Task{
		Metadata: &v1alpha1.ObjectMeta{Name: "identity"},
		Spec:     &v1alpha1.TaskSpec{Profile: &v1alpha1.Profile{Image: "alpine"}},
	}}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := srv.GRPCServer()
	t.Cleanup(grpcServer.Stop)
	go func() { _ = grpcServer.Serve(listener) }()
	for _, uid := range []string{"uid-original", "uid-recreated", ""} {
		t.Run("uid="+uid, func(t *testing.T) {
			actor, _ := sub.Actor("default", "identity")
			actor.Metadata.Uid = uid
			sub.SetActor(actor)
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = output.Close() })
			stdout := os.Stdout
			os.Stdout = output
			defer func() { os.Stdout = stdout }()
			if err := runDescribe(listener.Addr().String(), "default", []string{"task", "identity"}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			want := uid
			if want == "" {
				want = "<none>"
			}
			if !strings.Contains(string(data), "Actor UID:    "+want+"\n") {
				t.Errorf("describe output has no Actor UID %q:\n%s", want, data)
			}
		})
	}
}
