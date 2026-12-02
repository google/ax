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

package apivalidation

import (
	"context"
	"net/netip"
	"strings"

	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func ValidateCreateGatewayRequest(ctx context.Context, req *v1alpha1.CreateGatewayRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_CreateGatewayRequest(ctx, op, nil, req, nil)
}

func ValidateListGatewaysRequest(ctx context.Context, req *v1alpha1.ListGatewaysRequest) field.ErrorList {
	// Call the generated validation.
	op := operation.Operation{Type: operation.Create}
	return Validate_ListGatewaysRequest(ctx, op, nil, req, nil)
}

func ValidateUpdateGatewayRequest(ctx context.Context, req *v1alpha1.UpdateGatewayRequest) field.ErrorList {
	// Call the generated validation.
	// We model this as a create rather than an update because updates assume
	// the existence of a "current" value, which we do not have. This is
	// validating the request itself.
	op := operation.Operation{Type: operation.Create}
	return Validate_UpdateGatewayRequest(ctx, op, nil, req, nil)
}

// ValidateCustom_GatewaySpec_Egress rejects the egress rules that AX does not
// allow. Agent Substrate checks the rest of each rule later, when a task that
// binds the gateway is created.
//
// TODO: Validate everything that Substrate validates.
func ValidateCustom_GatewaySpec_Egress(_ context.Context, _ operation.Operation, fldPath *field.Path, value, _ []*ateapipb.EgressRule) field.ErrorList {
	var errs field.ErrorList
	for i, rule := range value {
		kind, hostnames, effects, ports := egressRuleFields(rule)
		// A rule kind added by a newer Substrate would skip the checks below.
		if kind == "" {
			errs = append(errs, field.Invalid(fldPath.Index(i), field.OmitValueType{}, "must specify exactly one of: http, https, tls_passthrough"))
			continue
		}
		rulePath := fldPath.Index(i).Child(kind)
		credential := len(effects.GetReplaceHeaders()) > 0
		if credential && kind == "http" {
			errs = append(errs, field.Forbidden(rulePath.Child("effects", "replace_headers"), "may not be set on an http rule: the credential would be sent in cleartext"))
		}
		for j, name := range hostnames {
			if reason := deniedEgressHostname(name); reason != "" {
				errs = append(errs, field.Invalid(rulePath.Child("hostnames").Index(j), name, reason))
			}
		}
		// Unlike http and https, passthrough has no default port.
		if kind == "tls_passthrough" && ports.GetAll() == nil && len(ports.GetNumbers()) == 0 {
			errs = append(errs, field.Required(rulePath.Child("ports"), "set numbers or all"))
		}
	}
	return errs
}

// egressRuleFields returns the kind of rule that is set, named as its field,
// and the fields the checks read. kind is empty unless the rule sets exactly
// one kind.
func egressRuleFields(rule *ateapipb.EgressRule) (kind string, hostnames []string, effects *ateapipb.HttpRuleEffects, ports *ateapipb.Ports) {
	http, https, passthrough := rule.GetHttp(), rule.GetHttps(), rule.GetTlsPassthrough()
	switch {
	case http != nil && https == nil && passthrough == nil:
		return "http", http.GetHostnames(), http.GetEffects(), http.GetPorts()
	case https != nil && http == nil && passthrough == nil:
		return "https", https.GetHostnames(), https.GetEffects(), https.GetPorts()
	case passthrough != nil && http == nil && https == nil:
		return "tls_passthrough", passthrough.GetHostnames(), nil, passthrough.GetPorts()
	}
	return "", nil, nil, nil
}

// deniedEgressHostname returns why a hostname is not allowed, or "" if it is.
func deniedEgressHostname(name string) string {
	switch {
	case name == "*":
		return "it matches every host, including hosts inside the cluster"
	case isIPAddress(name):
		return "IP addresses cannot be used, name the host instead"
	case name == "localhost" || strings.HasSuffix(name, ".localhost"):
		return "it would be the egress gateway's localhost; a task reaches its own without a rule"
	}
	return ""
}

// isIPAddress reports whether name is an IP address. As in Agent Substrate, a
// name whose last label is a number counts as one.
func isIPAddress(name string) bool {
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	last := name[strings.LastIndexByte(name, '.')+1:]
	return last != "" && strings.Trim(last, "0123456789") == ""
}
