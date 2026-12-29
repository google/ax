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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/ax/internal/workspace"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

type chownCall struct {
	root     string
	uid, gid int
}

func hookChownTree(t *testing.T) *[]chownCall {
	t.Helper()
	var calls []chownCall
	orig := chownTreeFn
	chownTreeFn = func(root string, uid, gid int) error {
		calls = append(calls, chownCall{root: root, uid: uid, gid: gid})
		return nil
	}
	t.Cleanup(func() { chownTreeFn = orig })
	return &calls
}

func setupTestEnv(t *testing.T) (wsPath, axDir string) {
	t.Helper()
	dir := t.TempDir()
	axDir = filepath.Join(dir, "ax-state")
	origAXDir := workspace.AXDir
	workspace.AXDir = axDir
	t.Cleanup(func() { workspace.AXDir = origAXDir })
	t.Setenv(WorkspaceEnv, "")
	return filepath.Join(dir, "workspace"), axDir
}

func TestSetupWorkspace_ChownBehavior(t *testing.T) {
	curUID, curGID := os.Geteuid(), os.Getegid()

	t.Run("maiden_run_drops_privileges", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)

		// Pre-create wsPath owned by the target UID/GID to verify a maiden run
		// still chowns newly materialized files under it.
		if err := os.MkdirAll(wsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		ws := &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "maiden-ws"},
			Spec: &v1alpha1.WorkspaceSpec{
				Setup: &v1alpha1.WorkspaceSetup{
					Files: []*v1alpha1.File{{Path: "hello.txt", Content: "hi"}},
				},
			},
		}
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID); err != nil {
			t.Fatalf("setupWorkspaceForUser() error = %v", err)
		}
		want := chownCall{root: wsPath, uid: curUID, gid: curGID}
		if len(*calls) != 1 || (*calls)[0] != want {
			t.Fatalf("chown calls = %+v, want [%+v]", *calls, want)
		}

		// Verify setupWorkspace targets unprivilegedUID/unprivilegedGID.
		defaultPath := filepath.Join(t.TempDir(), "default-ws")
		if err := setupWorkspace(t.Context(), nil, defaultPath, true); err != nil {
			t.Fatalf("setupWorkspace() error = %v", err)
		}
		wantDefault := chownCall{root: defaultPath, uid: unprivilegedUID, gid: unprivilegedGID}
		if len(*calls) != 2 || (*calls)[1] != wantDefault {
			t.Fatalf("chown calls = %+v, want second call %+v", *calls, wantDefault)
		}
	})

	t.Run("warm_initialized_workspace_skips_chown", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)
		ws := &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "warm-ws"}}

		// First call initializes the workspace (maiden run).
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID); err != nil {
			t.Fatalf("first setupWorkspaceForUser() error = %v", err)
		}
		if len(*calls) != 1 {
			t.Fatalf("maiden run chown calls = %d, want 1", len(*calls))
		}

		// Second call sees the marker and matching owner, so it must skip chownTree.
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID); err != nil {
			t.Fatalf("second setupWorkspaceForUser() error = %v", err)
		}
		if len(*calls) != 1 {
			t.Fatalf("warm run triggered redundant chown: calls = %+v, want 1 total", *calls)
		}
	})

	t.Run("warm_git_marker_workspace_skips_chown", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)

		gitMarker := filepath.Join(wsPath, ".git", ".ax", workspace.InitializedMarkerFilename)
		if err := os.MkdirAll(filepath.Dir(gitMarker), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(gitMarker, []byte("workspace: git-ws\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ws := &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "git-ws"}}
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID); err != nil {
			t.Fatalf("setupWorkspaceForUser() error = %v", err)
		}
		if len(*calls) != 0 {
			t.Fatalf("warm git workspace triggered chown: calls = %+v, want none", *calls)
		}
	})

	t.Run("already_initialized_wrong_owner_runs_chown", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)
		ws := &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "prebaked-ws"}}

		if _, err := workspace.SetupWorkspace(t.Context(), ws, wsPath); err != nil {
			t.Fatalf("workspace.SetupWorkspace() error = %v", err)
		}

		// UID mismatch triggers chownTree.
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID+1, curGID); err != nil {
			t.Fatalf("setupWorkspaceForUser(uid mismatch) error = %v", err)
		}
		wantUID := chownCall{root: wsPath, uid: curUID + 1, gid: curGID}
		if len(*calls) != 1 || (*calls)[0] != wantUID {
			t.Fatalf("chown calls after uid mismatch = %+v, want [%+v]", *calls, wantUID)
		}

		// GID mismatch also triggers chownTree.
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID+1); err != nil {
			t.Fatalf("setupWorkspaceForUser(gid mismatch) error = %v", err)
		}
		wantGID := chownCall{root: wsPath, uid: curUID, gid: curGID + 1}
		if len(*calls) != 2 || (*calls)[1] != wantGID {
			t.Fatalf("chown calls after gid mismatch = %+v, want second call %+v", *calls, wantGID)
		}
	})

	t.Run("legacy_marker_migration_wrong_owner_runs_chown", func(t *testing.T) {
		wsPath, axDir := setupTestEnv(t)
		calls := hookChownTree(t)

		if err := os.MkdirAll(axDir, 0o755); err != nil {
			t.Fatal(err)
		}
		legacyMarker := filepath.Join(axDir, workspace.MarkerName(wsPath))
		if err := os.WriteFile(legacyMarker, []byte("workspace: legacy-ws\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ws := &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "legacy-ws"},
			Spec: &v1alpha1.WorkspaceSpec{
				Setup: &v1alpha1.WorkspaceSetup{
					Files: []*v1alpha1.File{{Path: "should-not-exist.txt", Content: "x"}},
				},
			},
		}
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID+1, curGID); err != nil {
			t.Fatalf("setupWorkspaceForUser() error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(wsPath, ".ax", workspace.InitializedMarkerFilename)); err != nil {
			t.Errorf("migrated marker missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(wsPath, "should-not-exist.txt")); !os.IsNotExist(err) {
			t.Errorf("setup reran despite legacy marker")
		}
		want := chownCall{root: wsPath, uid: curUID + 1, gid: curGID}
		if len(*calls) != 1 || (*calls)[0] != want {
			t.Fatalf("chown calls = %+v, want [%+v]", *calls, want)
		}
	})

	t.Run("drop_false_never_chowns", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)
		ws := &v1alpha1.Workspace{Metadata: &v1alpha1.ObjectMeta{Name: "no-drop-ws"}}

		// Maiden run with drop=false.
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, false, curUID+1, curGID+1); err != nil {
			t.Fatalf("maiden setupWorkspaceForUser(drop=false) error = %v", err)
		}
		// Warm run with drop=false and mismatched owner.
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, false, curUID+1, curGID+1); err != nil {
			t.Fatalf("warm setupWorkspaceForUser(drop=false) error = %v", err)
		}
		if len(*calls) != 0 {
			t.Fatalf("drop=false triggered chown: calls = %+v, want none", *calls)
		}
	})

	t.Run("setup_error_skips_chown", func(t *testing.T) {
		wsPath, _ := setupTestEnv(t)
		calls := hookChownTree(t)
		ws := &v1alpha1.Workspace{
			Metadata: &v1alpha1.ObjectMeta{Name: "fail-ws"},
			Spec: &v1alpha1.WorkspaceSpec{
				Setup: &v1alpha1.WorkspaceSetup{
					Commands: []string{"exit 1"},
				},
			},
		}
		if err := setupWorkspaceForUser(t.Context(), ws, wsPath, true, curUID, curGID); err == nil {
			t.Fatal("setupWorkspaceForUser() = nil, want error")
		}
		if len(*calls) != 0 {
			t.Fatalf("failed setup triggered chown: calls = %+v, want none", *calls)
		}
	})
}

func TestOwnedBy(t *testing.T) {
	dir := t.TempDir()
	uid, gid := os.Geteuid(), os.Getegid()

	if !ownedBy(dir, uid, gid) {
		t.Errorf("ownedBy(%q, %d, %d) = false, want true", dir, uid, gid)
	}
	if ownedBy(dir, uid+1, gid) {
		t.Errorf("ownedBy(%q, %d, %d) = true, want false for uid mismatch", dir, uid+1, gid)
	}
	if ownedBy(dir, uid, gid+1) {
		t.Errorf("ownedBy(%q, %d, %d) = true, want false for gid mismatch", dir, uid, gid+1)
	}
	if ownedBy(dir, -1, gid) || ownedBy(dir, uid, -1) {
		t.Errorf("ownedBy(%q, negative) = true, want false", dir)
	}
	if ownedBy(filepath.Join(dir, "missing"), uid, gid) {
		t.Errorf("ownedBy(missing) = true, want false")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if ownedBy(link, uid, gid) {
		t.Errorf("ownedBy(symlink) = true, want false")
	}
}

func hookChown(t *testing.T, fn func(path string, uid, gid int) error) {
	t.Helper()
	orig := chownFn
	chownFn = fn
	t.Cleanup(func() { chownFn = orig })
}

func TestChownTree(t *testing.T) {
	t.Run("chowns_files_then_dirs_bottom_up_with_root_last", func(t *testing.T) {
		root := t.TempDir()
		deepDir := filepath.Join(root, "a", "b")
		if err := os.MkdirAll(deepDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rootFile := filepath.Join(root, "root.txt")
		deepFile := filepath.Join(deepDir, "deep.txt")
		if err := os.WriteFile(rootFile, []byte("r"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(deepFile, []byte("d"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(deepFile, filepath.Join(root, "sym")); err != nil {
			t.Fatal(err)
		}

		var got []string
		hookChown(t, func(path string, uid, gid int) error {
			if uid != 1000 || gid != 1000 {
				t.Errorf("chown(%q) got (%d, %d), want (1000, 1000)", path, uid, gid)
			}
			got = append(got, path)
			return nil
		})

		if err := chownTree(root, 1000, 1000); err != nil {
			t.Fatalf("chownTree() error = %v", err)
		}
		want := []string{
			deepFile,
			rootFile,
			deepDir,
			filepath.Join(root, "a"),
			root,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("chown order = %v, want %v", got, want)
		}
	})

	t.Run("mid_walk_failure_leaves_root_unchowned", func(t *testing.T) {
		root := t.TempDir()
		subDir := filepath.Join(root, "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		badFile := filepath.Join(subDir, "bad.txt")
		if err := os.WriteFile(badFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		var got []string
		wantErr := errors.New("injected chown failure")
		hookChown(t, func(path string, _, _ int) error {
			got = append(got, path)
			if path == badFile {
				return wantErr
			}
			return nil
		})

		if err := chownTree(root, 1000, 1000); !errors.Is(err, wantErr) {
			t.Fatalf("chownTree() error = %v, want %v", err, wantErr)
		}
		if slices.Contains(got, root) || slices.Contains(got, subDir) {
			t.Fatalf("directories chowned despite file failure: %v", got)
		}
	})

	t.Run("subdir_chown_failure_leaves_root_unchowned", func(t *testing.T) {
		root := t.TempDir()
		subDir := filepath.Join(root, "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}

		var got []string
		wantErr := errors.New("injected dir chown failure")
		hookChown(t, func(path string, _, _ int) error {
			got = append(got, path)
			if path == subDir {
				return wantErr
			}
			return nil
		})

		if err := chownTree(root, 1000, 1000); !errors.Is(err, wantErr) {
			t.Fatalf("chownTree() error = %v, want %v", err, wantErr)
		}
		if slices.Contains(got, root) {
			t.Fatalf("root chowned despite subdir failure: %v", got)
		}
	})

	t.Run("symlink_root_is_skipped", func(t *testing.T) {
		target := t.TempDir()
		if err := os.WriteFile(filepath.Join(target, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "ws-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		var got []string
		hookChown(t, func(path string, _, _ int) error {
			got = append(got, path)
			return nil
		})

		if err := chownTree(link, 1000, 1000); err != nil {
			t.Fatalf("chownTree(symlink) error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("symlink root triggered chown: %v", got)
		}
	})
}

func TestEnsureWritableForUser_DoesNotChownWorkspaceRoot(t *testing.T) {
	wsPath := t.TempDir()
	axDir := filepath.Join(wsPath, ".ax")
	if err := os.MkdirAll(axDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(axDir, "output")
	if err := os.WriteFile(marker, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []string
	hookChown(t, func(path string, _, _ int) error {
		got = append(got, path)
		return nil
	})

	ensureWritableForUser(wsPath, 1000, 1000)

	if slices.Contains(got, wsPath) {
		t.Fatalf("ensureWritableForUser chowned wsPath %q: calls = %v", wsPath, got)
	}
	want := []string{marker, axDir}
	if !slices.Equal(got, want) {
		t.Fatalf("ensureWritableForUser chown calls = %v, want %v", got, want)
	}
}
