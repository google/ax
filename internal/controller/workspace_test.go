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

package controller_test

import (
	"math"
	"strings"
	"testing"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/substrate/substratetest"
	"k8s.io/apimachinery/pkg/api/validate/content"
)

func TestWorkspaceTagName(t *testing.T) {
	tpl1 := "ax-3f9c1a2b5d7e9f01"
	tpl2 := "ax-9999999999999999"

	uid1 := "11111111-1111-1111-1111-111111111111"
	uid2 := "22222222-2222-2222-2222-222222222222"

	short1 := controller.WorkspaceTagName(uid1, tpl1, 1)
	short2 := controller.WorkspaceTagName(uid1, tpl2, 1)
	refreshed := controller.WorkspaceTagName(uid1, tpl1, 12)
	if err := content.IsDNS1123Label(short1); len(err) > 0 {
		t.Fatalf("short tag %q invalid: %v", short1, err)
	}
	if !strings.HasSuffix(short1, "-r1") || !strings.HasSuffix(refreshed, "-r12") {
		t.Fatalf("unexpected revision suffixes: %q, %q", short1, refreshed)
	}
	prefix := controller.WorkspaceTagPrefix(uid1)
	if !strings.HasPrefix(short1, prefix) || !strings.HasPrefix(short2, prefix) || !strings.HasPrefix(refreshed, prefix) {
		t.Errorf("tags %q, %q, %q do not share WorkspaceTagPrefix %q", short1, short2, refreshed, prefix)
	}

	tag1 := controller.WorkspaceTagName(uid1, tpl1, 1)
	tag2 := controller.WorkspaceTagName(uid2, tpl1, math.MaxUint64)
	if err := content.IsDNS1123Label(tag1); len(err) > 0 {
		t.Fatalf("tag1 %q invalid: %v", tag1, err)
	}
	if err := content.IsDNS1123Label(tag2); len(err) > 0 {
		t.Fatalf("tag2 %q invalid at MaxUint64: %v", tag2, err)
	}
	if controller.WorkspaceTagPrefix(uid1) == controller.WorkspaceTagPrefix(uid2) {
		t.Errorf("distinct workspace UIDs collided on owner prefix: %q vs %q", tag1, tag2)
	}
}

func TestWorkspaceManager_PrewarmDisabled(t *testing.T) {
	sub := substratetest.NewServer(t)
	mgr := controller.NewWorkspaceManager(sub.Client(), controller.WorkspaceManagerOptions{
		SetupRunner: controller.NewHTTPSetupRunner("http://router.test"),
	})
	if mgr.PrewarmEnabled() {
		t.Fatal("PrewarmEnabled() = true, want false")
	}
}
