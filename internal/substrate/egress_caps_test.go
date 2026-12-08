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

package substrate

import (
	"slices"
	"testing"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

func TestBuildActorTemplate_CapabilitiesModesAndImageVolumes(t *testing.T) {
	tests := []struct {
		mode     string
		wantDrop []string
		wantAdd  []string
	}{
		{mode: "", wantAdd: []string{"SETUID", "SETGID", "CHOWN"}},
		{mode: "default", wantAdd: []string{"SETUID", "SETGID", "CHOWN"}},
		{mode: CapabilitiesModeDropAll, wantDrop: []string{"ALL"}},
		{mode: CapabilitiesModeDropAllNetBind, wantDrop: []string{"ALL"}, wantAdd: []string{"NET_BIND_SERVICE"}},
	}
	for _, tc := range tests {
		t.Run("mode="+tc.mode, func(t *testing.T) {
			t.Setenv(CapabilitiesModeEnv, tc.mode)
			if err := ValidateCapabilitiesMode(tc.mode); err != nil {
				t.Fatalf("ValidateCapabilitiesMode(%q): %v", tc.mode, err)
			}
			tmpl := BuildActorTemplate("default", "t", "ghcr.io/agent@sha256:abc", "ghcr.io/runner@sha256:r", nil, "", nil)
			caps := tmpl.GetContainers()[0].GetSecurityContext().GetCapabilities()
			if !slices.Equal(caps.GetDrop(), tc.wantDrop) || !slices.Equal(caps.GetAdd(), tc.wantAdd) {
				t.Errorf("caps = (drop=%v, add=%v), want (drop=%v, add=%v)", caps.GetDrop(), caps.GetAdd(), tc.wantDrop, tc.wantAdd)
			}
		})
	}
	if err := ValidateCapabilitiesMode("bogus"); err == nil {
		t.Error("ValidateCapabilitiesMode(bogus) = nil, want error")
	}

	tmpl := BuildActorTemplateWithOptions("default", "t", "ghcr.io/agent@sha256:abc", "ghcr.io/runner@sha256:r", nil, "", nil, ActorTemplateOptions{
		CapabilitiesMode: CapabilitiesModeDropAll,
		ImageVolumes: []*v1alpha1.ImageVolume{{
			Name:      "skills",
			Image:     "localhost:5001/skills@sha256:s1",
			MountPath: "/etc/skills",
		}},
	})
	if caps := tmpl.GetContainers()[0].GetSecurityContext().GetCapabilities(); !slices.Equal(caps.GetDrop(), []string{"ALL"}) {
		t.Errorf("override caps = %+v, want drop=[ALL]", caps)
	}
	var foundVol, foundMount bool
	for _, v := range tmpl.GetVolumes() {
		if v.GetName() == "skills" && v.GetImage().GetReference() == "localhost:5001/skills@sha256:s1" {
			foundVol = true
		}
	}
	for _, vm := range tmpl.GetContainers()[0].GetVolumeMounts() {
		if vm.GetName() == "skills" && vm.GetMountPath() == "/etc/skills" {
			foundMount = true
		}
	}
	if !foundVol || !foundMount {
		t.Errorf("image volume wiring missing: foundVol=%v foundMount=%v", foundVol, foundMount)
	}
}
