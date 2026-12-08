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
	"slices"
	"testing"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/substrate"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

func TestResolveProfileTemplate_CapabilitiesModes(t *testing.T) {
	const runner = "ghcr.io/google/ax/ax-runner-volume@sha256:r1"
	p := &v1alpha1.Profile{Image: "ghcr.io/agent@sha256:a"}

	t.Setenv(substrate.CapabilitiesModeEnv, "")
	_, nameDefault, tmplDefault, err := controller.ResolveProfileTemplate("default", p, runner)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(substrate.CapabilitiesModeEnv, substrate.CapabilitiesModeDropAll)
	_, nameDropAll, tmplDropAll, err := controller.ResolveProfileTemplate("default", p, runner)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(substrate.CapabilitiesModeEnv, substrate.CapabilitiesModeDropAllNetBind)
	_, nameDropAllNetBind, tmplDropAllNetBind, err := controller.ResolveProfileTemplate("default", p, runner)
	if err != nil {
		t.Fatal(err)
	}

	if nameDefault == nameDropAll || nameDefault == nameDropAllNetBind || nameDropAll == nameDropAllNetBind {
		t.Fatalf("expected distinct template hashes per capabilities mode, got default=%q drop-all=%q drop-all-net-bind=%q",
			nameDefault, nameDropAll, nameDropAllNetBind)
	}
	if caps := tmplDefault.GetContainers()[0].GetSecurityContext().GetCapabilities(); len(caps.GetDrop()) != 0 || !slices.Equal(caps.GetAdd(), []string{"SETUID", "SETGID", "CHOWN"}) {
		t.Errorf("default caps = %+v", caps)
	}
	if caps := tmplDropAll.GetContainers()[0].GetSecurityContext().GetCapabilities(); !slices.Equal(caps.GetDrop(), []string{"ALL"}) || len(caps.GetAdd()) != 0 {
		t.Errorf("drop-all caps = %+v", caps)
	}
	if caps := tmplDropAllNetBind.GetContainers()[0].GetSecurityContext().GetCapabilities(); !slices.Equal(caps.GetDrop(), []string{"ALL"}) || !slices.Equal(caps.GetAdd(), []string{"NET_BIND_SERVICE"}) {
		t.Errorf("drop-all-net-bind caps = %+v", caps)
	}
}

func TestResolveProfileTemplate_ProfileSecurityAndImageVolumes(t *testing.T) {
	const runner = "localhost:5001/ax-runner-volume@sha256:r1"
	const personaImg = "localhost:5001/persona@sha256:p1"

	t.Setenv(substrate.CapabilitiesModeEnv, "")
	pBase := &v1alpha1.Profile{Image: "localhost:5001/my-agent@sha256:a1"}
	pWithVols := &v1alpha1.Profile{
		Image:    "localhost:5001/my-agent@sha256:a1",
		Security: &v1alpha1.SecuritySpec{DropAllCapabilities: true, RunAsNonRoot: true},
		ImageVolumes: []*v1alpha1.ImageVolume{{
			Name:      "persona",
			Image:     personaImg,
			MountPath: "/etc/kube-agents/persona",
		}},
	}

	_, nameBase, _, err := controller.ResolveProfileTemplate("default", pBase, runner)
	if err != nil {
		t.Fatal(err)
	}
	_, nameVols, tmplVols, err := controller.ResolveProfileTemplate("default", pWithVols, runner)
	if err != nil {
		t.Fatal(err)
	}
	if nameBase == nameVols {
		t.Fatalf("expected distinct template hash when security/image_volumes set, both=%q", nameBase)
	}
	if caps := tmplVols.GetContainers()[0].GetSecurityContext().GetCapabilities(); !slices.Equal(caps.GetDrop(), []string{"ALL"}) || len(caps.GetAdd()) != 0 {
		t.Errorf("per-profile dropAllCapabilities caps = %+v, want drop=[ALL]", caps)
	}
	if !hasImageVolume(tmplVols.GetVolumes(), personaImg) {
		t.Errorf("volumes missing persona image volume %q: %+v", personaImg, tmplVols.GetVolumes())
	}
	var foundMount bool
	for _, vm := range tmplVols.GetContainers()[0].GetVolumeMounts() {
		if vm.GetName() == "persona" && vm.GetMountPath() == "/etc/kube-agents/persona" {
			foundMount = true
		}
	}
	if !foundMount {
		t.Errorf("container volume mounts missing persona mount: %+v", tmplVols.GetContainers()[0].GetVolumeMounts())
	}
}
