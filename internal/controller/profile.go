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

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/google/ax/internal/resources"
	"github.com/google/ax/internal/substrate"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
)

// EffectiveProfile selects the compute Profile for a Task as a whole unit,
// without field-level merging, without mutating either input, and without
// filling server defaults.
//
// Workspace.spec.profile exists to pre-warm a default workspace snapshot for
// fast warm task startup; it does not constrain or bleed fields into an
// explicit Task.spec.profile:
//   - When taskProfile is non-empty (sets image, ateTemplate.name, or any
//     CPU/memory limit), EffectiveProfile returns a copy of taskProfile as-is
//     and ignores workspaceProfile completely. Omitted fields within
//     taskProfile fall back to server/Substrate defaults, never to
//     workspaceProfile. If the resulting profile differs from workspaceProfile,
//     the task simply misses the pre-warmed snapshot and cold-boots workspace
//     setup in its own sandbox profile.
//   - When taskProfile is nil or empty, EffectiveProfile falls back to a copy
//     of workspaceProfile (if non-empty) so the task runs on the Workspace's
//     pre-warmed profile, or returns an empty Profile when both are empty.
func EffectiveProfile(workspaceProfile, taskProfile *v1alpha1.Profile) *v1alpha1.Profile {
	if !isProfileEmpty(taskProfile) {
		return proto.Clone(taskProfile).(*v1alpha1.Profile)
	}
	if !isProfileEmpty(workspaceProfile) {
		return proto.Clone(workspaceProfile).(*v1alpha1.Profile)
	}
	return &v1alpha1.Profile{}
}

func isProfileEmpty(p *v1alpha1.Profile) bool {
	return p.GetAteTemplate().GetName() == "" &&
		p.GetImage() == "" &&
		p.GetResources().GetLimits().GetCpu() == "" &&
		p.GetResources().GetLimits().GetMemory() == "" &&
		p.GetSecurity() == nil &&
		len(p.GetImageVolumes()) == 0
}

// DefaultProfileSnapshotFidelity is the Substrate snapshot fidelity configured
// on AX-managed Profile ActorTemplates so rootfs package installs from
// workspace setup commands survive snapshots.
const DefaultProfileSnapshotFidelity = ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS

type profile struct {
	image         string
	cpuMillicores int64
	memoryBytes   int64
	// Defaults to DefaultProfileSnapshotFidelity (SNAPSHOT_FIDELITY_ROOTFS).
	snapshotFidelity ateapipb.SnapshotFidelity
	capabilitiesMode string
	imageVolumes     []*v1alpha1.ImageVolume
}

func (p profile) templateName(runnerImage string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\x00%s",
		p.image,
		runnerImage,
		p.cpuMillicores,
		p.memoryBytes,
		p.snapshotFidelity.String(),
	)
	if p.capabilitiesMode != "" && p.capabilitiesMode != "default" {
		_, _ = fmt.Fprintf(h, "\x00%s", p.capabilitiesMode)
	}
	if len(p.imageVolumes) > 0 {
		vols := slices.Clone(p.imageVolumes)
		slices.SortFunc(vols, func(a, b *v1alpha1.ImageVolume) int {
			return cmp.Compare(a.GetName(), b.GetName())
		})
		for _, iv := range vols {
			_, _ = fmt.Fprintf(h, "\x00iv:%s=%s@%s", iv.GetName(), iv.GetImage(), iv.GetMountPath())
		}
	}
	sum := h.Sum(nil)
	return "ax-" + hex.EncodeToString(sum[:8])
}

// ResolveProfileTemplate resolves p into a deterministic Substrate
// ActorTemplate name and specification. p must set image or ateTemplate.name.
//
// The returned atespace is where the template lives: ateTemplate.atespace when set,
// otherwise atespace (the task's own, defaulting to DefaultAtespace).
//
// When p sets ateTemplate.name, ResolveProfileTemplate returns that template
// name with a nil *ateapipb.ActorTemplate so the caller looks up the existing
// user-managed template on Substrate (surfacing NotFound if it is missing)
// rather than creating an AX-managed template.
//
// Otherwise, omitted resource limits fall back to Substrate's default CPU/memory
// limits, SnapshotConfig.PreferredFidelity defaults to SNAPSHOT_FIDELITY_ROOTFS,
// and the content-addressed template ("ax-<16-char-sha256>", hashed over the
// profile and runner volume image) is returned ready for EnsureActorTemplate.
// runnerImage is mounted read-only into the template's container, which runs
// the runner from it (see substrate.BuildActorTemplate).
func ResolveProfileTemplate(atespace string, p *v1alpha1.Profile, runnerImage string) (string, string, *ateapipb.ActorTemplate, error) {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	if tpl := p.GetAteTemplate().GetName(); tpl != "" {
		return ProfileTemplateAtespace(atespace, p), tpl, nil, nil
	}

	image := p.GetImage()
	if image == "" {
		return "", "", nil, errors.New("profile must set image or ateTemplate.name")
	}

	cpuMillicores := substrate.DefaultCPUMillicores
	if cpu := p.GetResources().GetLimits().GetCpu(); cpu != "" {
		parsed, err := resources.ParseCPUMillicores(cpu)
		if err != nil {
			return "", "", nil, fmt.Errorf("profile cpu limit: %w", err)
		}
		cpuMillicores = parsed
	}

	memoryBytes := substrate.DefaultMemoryBytes
	if mem := p.GetResources().GetLimits().GetMemory(); mem != "" {
		parsed, err := resources.ParseMemoryBytes(mem)
		if err != nil {
			return "", "", nil, fmt.Errorf("profile memory limit: %w", err)
		}
		memoryBytes = parsed
	}

	capsMode := substrate.ActiveCapabilitiesMode()
	if p.GetSecurity().GetDropAllCapabilities() {
		capsMode = substrate.CapabilitiesModeDropAll
	}
	resolved := profile{
		image:            image,
		cpuMillicores:    cpuMillicores,
		memoryBytes:      memoryBytes,
		snapshotFidelity: DefaultProfileSnapshotFidelity,
		capabilitiesMode: capsMode,
		imageVolumes:     p.GetImageVolumes(),
	}
	name := resolved.templateName(runnerImage)

	tmpl := substrate.BuildActorTemplateWithOptions(atespace, name, image, runnerImage, nil, "", &ateapipb.ResourceRequirements{
		Limits: &ateapipb.Resources{
			CpuMillicores: cpuMillicores,
			MemoryBytes:   memoryBytes,
		},
	}, substrate.ActorTemplateOptions{
		CapabilitiesMode: capsMode,
		ImageVolumes:     p.GetImageVolumes(),
	})
	tmpl.SnapshotConfig.PreferredFidelity = resolved.snapshotFidelity
	return atespace, name, tmpl, nil
}

// ProfileTemplateAtespace returns the atespace of the ActorTemplate referenced
// by p.ate: ateTemplate.atespace when set, otherwise taskAtespace (the resource's own
// atespace, defaulting to DefaultAtespace).
func ProfileTemplateAtespace(taskAtespace string, p *v1alpha1.Profile) string {
	if atespace := p.GetAteTemplate().GetAtespace(); atespace != "" {
		return atespace
	}
	if taskAtespace == "" {
		return v1alpha1.DefaultAtespace
	}
	return taskAtespace
}

// ensureProfileTemplate resolves p into a Substrate ActorTemplate atespace and
// name and ensures it exists on Substrate: verifying user-supplied ateTemplate
// references via GetActorTemplate without mutating them, or provisioning
// AX-managed templates via EnsureActorTemplate.
func ensureProfileTemplate(ctx context.Context, client *substrate.Client, atespace string, p *v1alpha1.Profile, runnerImage string) (string, string, error) {
	tplAtespace, tplName, tplSpec, err := ResolveProfileTemplate(atespace, p, runnerImage)
	if err != nil {
		return "", "", err
	}
	if tplSpec == nil {
		if _, err := client.GetActorTemplate(ctx, tplAtespace, tplName); err != nil {
			return "", "", fmt.Errorf("getting actor template %s/%s: %w", tplAtespace, tplName, err)
		}
		return tplAtespace, tplName, nil
	}
	if _, err := client.EnsureActorTemplate(ctx, tplSpec); err != nil {
		return "", "", err
	}
	return tplAtespace, tplName, nil
}
