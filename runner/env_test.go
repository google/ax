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

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkGitAskpass_FallbackWhenPrimaryUnwritable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := linkGitAskpass(filepath.Join(blocker, "ax"))
	if link == "" {
		t.Fatal("linkGitAskpass returned empty string, want fallback symlink in temp dir")
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(link)) })

	if filepath.Base(link) != gitAskpass {
		t.Errorf("link basename = %q, want %q", filepath.Base(link), gitAskpass)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("Lstat(%q): %v", link, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("%q is not a symlink", link)
	}
}
