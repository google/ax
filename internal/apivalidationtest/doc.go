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

// Package apivalidationtest tests the formats in .validation-extensions.yaml.
// Child applies each format as a field tag, and Parent applies each as a
// subfield tag on ChildWithoutTags.
//
// Kubernetes codegen tools require this to be in doc.go, no other name will
// work.
//
// +k8s:validation-gen=*
// +k8s:validation-gen-scheme-registry=nil
package apivalidationtest

type Child struct {
	// +k8s:optional
	// +k8s:format=ax-absolute-path
	AbsolutePath string `json:"absolutePath"`

	// +k8s:optional
	// +k8s:format=ax-git-argument
	GitArgument string `json:"gitArgument"`

	// +k8s:optional
	// +k8s:format=ax-budget-unit
	BudgetUnit string `json:"budgetUnit"`
}

type ChildWithoutTags struct {
	AbsolutePath string `json:"absolutePath"`
	GitArgument  string `json:"gitArgument"`
	BudgetUnit   string `json:"budgetUnit"`
}

type Parent struct {
	// +k8s:subfield(absolutePath)=+k8s:format=ax-absolute-path
	// +k8s:subfield(gitArgument)=+k8s:format=ax-git-argument
	// +k8s:subfield(budgetUnit)=+k8s:format=ax-budget-unit
	Child ChildWithoutTags `json:"child"`
}
