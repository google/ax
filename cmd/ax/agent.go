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
	"fmt"
	"io"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

func printAgentRow(w io.Writer, a *v1alpha1.Agent) {
	spec := a.GetSpec()
	gateway := spec.GetGateway().GetName()
	if gateway == "" {
		gateway = "<none>"
	}
	workspace := spec.GetWorkspace().GetName()
	if workspace == "" {
		workspace = "<none>"
	}
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
		a.GetMetadata().GetName(),
		a.GetMetadata().GetAtespace(),
		spec.GetDisplayName(),
		workspace,
		spec.GetModel().GetModel(),
		gateway,
	)
}

func describeAgent(out io.Writer, a *v1alpha1.Agent) {
	meta := a.GetMetadata()
	spec := a.GetSpec()

	fmt.Fprintf(out, "Name:         %s\n", meta.GetName())
	fmt.Fprintf(out, "Atespace:     %s\n", meta.GetAtespace())
	if uid := meta.GetUid(); uid != "" {
		fmt.Fprintf(out, "UID:          %s\n", uid)
	}
	if name := spec.GetDisplayName(); name != "" {
		fmt.Fprintf(out, "Display Name: %s\n", name)
	}
	if desc := spec.GetDescription(); desc != "" {
		fmt.Fprintf(out, "Description:  %s\n", desc)
	}
	if proto := spec.GetProtocol(); proto != "" {
		fmt.Fprintf(out, "Protocol:     %s\n", proto)
	}
	if ref := spec.GetWorkspace(); ref != nil {
		path := ref.GetPath()
		if path == "" {
			path = v1alpha1.DefaultWorkspacePath
		}
		fmt.Fprintf(out, "Workspace:    %s  path=%s\n", ref.GetName(), path)
	}
	if m := spec.GetModel(); m != nil {
		fmt.Fprintf(out, "Model:        %s/%s\n", m.GetProvider(), m.GetModel())
		if ref := m.GetSecretKey(); ref != nil {
			fmt.Fprintf(out, "Secret Key:   %s (key: %s)\n", ref.GetName(), ref.GetKey())
		}
	}
	if gw := spec.GetGateway().GetName(); gw != "" {
		fmt.Fprintf(out, "Gateway:      %s\n", gw)
	}
}
