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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func buildTestTarGz(t *testing.T, name, content string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestInstallShAXVersion(t *testing.T) {
	for _, tool := range []string{"sh", "curl", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available in PATH", tool)
		}
	}
	installScript, err := filepath.Abs(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	archive, archiveSHA := buildTestTarGz(t, "ax", "#!/bin/sh\necho v0.9.0\n")
	asset := fmt.Sprintf("ax_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	for _, tc := range []struct {
		name      string
		imagesEnv string
	}{
		{
			name:      "current",
			imagesEnv: "AX_SERVER_IMAGE=ghcr.io/google/ax/ax-server@sha256:s\nAX_RUNNER_VOLUME_REF=ghcr.io/google/ax/ax-runner-volume@sha256:v\n",
		},
		{
			name:      "legacy_images_env_ignores_removed_key",
			imagesEnv: "AX_SERVER_IMAGE=ghcr.io/google/ax/ax-server@sha256:s\nAX_RUNNER_IMAGE=ghcr.io/google/ax/ax-runner@sha256:r\nAX_RUNNER_VOLUME_REF=ghcr.io/google/ax/ax-runner-volume@sha256:v\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// github.com/google/ax is redirected to a server holding release v0.9.0.
			var fetchedScript atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/releases/download/v0.9.0/" + asset:
					_, _ = w.Write(archive)
				case "/releases/download/v0.9.0/checksums.txt":
					_, _ = fmt.Fprintf(w, "%s  %s\n", archiveSHA, asset)
				case "/releases/download/v0.9.0/images.env":
					_, _ = fmt.Fprint(w, tc.imagesEnv)
				case "/releases/download/v0.9.0/install.sh":
					fetchedScript.Store(true)
					http.NotFound(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			tmp := t.TempDir()
			shimDir := filepath.Join(tmp, "shim")
			if err := os.MkdirAll(shimDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rewriteCurl := fmt.Sprintf("#!/bin/sh\nargs=\"\"\nfor a in \"$@\"; do\n  a=$(printf '%%s' \"$a\" | sed 's|https://github.com/google/ax|%s|g')\n  args=\"$args '$a'\"\ndone\neval exec '%s' $args\n", srv.URL, realCurl)
			if err := os.WriteFile(filepath.Join(shimDir, "curl"), []byte(rewriteCurl), 0o755); err != nil {
				t.Fatal(err)
			}
			installDir := filepath.Join(tmp, "bin")
			cmd := exec.Command("sh", installScript)
			cmd.Env = append(os.Environ(),
				"AX_VERSION=v0.9.0",
				"AX_INSTALL_DIR="+installDir,
				"AX_GITHUB_REPO=",
				"AX_RELEASE_BASE_URL=",
				"AX_INSTALL_LOCAL_BIN=",
				"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			)
			b, err := cmd.CombinedOutput()
			out := string(b)
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(installDir, "ax")); err != nil {
				t.Fatalf("expected ax installed: %v\n%s", err, out)
			}
			if fetchedScript.Load() {
				t.Error("expected install.sh to install AX_VERSION itself, not fetch that release's install.sh")
			}
			for _, want := range []string{
				"ax-server         ghcr.io/google/ax/ax-server@sha256:s",
				"ax-runner-volume  ghcr.io/google/ax/ax-runner-volume@sha256:v",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("expected install.sh output to contain %q, got:\n%s", want, out)
				}
			}
			if strings.Contains(out, "ax-runner ") {
				t.Errorf("expected install.sh output not to print removed ax-runner image, got:\n%s", out)
			}
		})
	}
}
