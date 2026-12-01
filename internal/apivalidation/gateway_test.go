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

package apivalidation_test

import (
	"context"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateCreateGatewayRequest(t *testing.T) {
	gateway := func(rule *ateapipb.EgressRule) *v1alpha1.CreateGatewayRequest {
		return &v1alpha1.CreateGatewayRequest{Gateway: &v1alpha1.Gateway{
			Metadata: &v1alpha1.ObjectMeta{Name: "gw"},
			Spec:     &v1alpha1.GatewaySpec{Egress: []*ateapipb.EgressRule{rule}},
		}}
	}
	http := func(effects *ateapipb.HttpRuleEffects, hostnames ...string) *v1alpha1.CreateGatewayRequest {
		return gateway(&ateapipb.EgressRule{Http: &ateapipb.HttpRule{Hostnames: hostnames, Effects: effects}})
	}
	https := func(effects *ateapipb.HttpRuleEffects, hostnames ...string) *v1alpha1.CreateGatewayRequest {
		return gateway(&ateapipb.EgressRule{Https: &ateapipb.HttpsRule{Hostnames: hostnames, Effects: effects}})
	}
	passthrough := func(ports *ateapipb.Ports, hostnames ...string) *v1alpha1.CreateGatewayRequest {
		return gateway(&ateapipb.EgressRule{TlsPassthrough: &ateapipb.TlsPassthroughRule{Hostnames: hostnames, Ports: ports}})
	}
	credential := &ateapipb.HttpRuleEffects{ReplaceHeaders: []*ateapipb.CredentialHeader{{
		Header:        "Authorization",
		CredentialUri: "ate-secret://k8s.io/default/default/token/value",
	}}}
	port443 := &ateapipb.Ports{Numbers: []int32{443}}
	rule := field.NewPath("gateway", "spec", "egress").Index(0)
	hostname := func(kind string, i int) field.ErrorList {
		return field.ErrorList{field.Invalid(rule.Child(kind, "hostnames").Index(i), nil, "")}
	}
	tests := []struct {
		name string
		req  *v1alpha1.CreateGatewayRequest
		want field.ErrorList
	}{
		{name: "valid", req: &v1alpha1.CreateGatewayRequest{Gateway: &v1alpha1.Gateway{Metadata: &v1alpha1.ObjectMeta{Name: "gw"}}}},
		{name: "missing gateway", req: &v1alpha1.CreateGatewayRequest{}, want: field.ErrorList{field.Required(field.NewPath("gateway"), "")}},
		{name: "missing gateway.metadata", req: &v1alpha1.CreateGatewayRequest{Gateway: &v1alpha1.Gateway{}}, want: field.ErrorList{field.Required(field.NewPath("gateway", "metadata"), "")}},
		{name: "host with a credential", req: https(credential, "api.example.com")},
		{name: "subdomain wildcard", req: https(nil, "*.example.com")},
		{name: "subdomain wildcard with a credential", req: https(credential, "*.example.com")},
		{name: "passthrough with port numbers", req: passthrough(port443, "db.example.com")},
		{name: "passthrough with every port", req: passthrough(&ateapipb.Ports{All: &ateapipb.AllPorts{}}, "db.example.com")},
		{name: "names that resemble denied ones", req: https(nil, "notlocalhost", "1.example.com")},
		{name: "every host", req: https(nil, "*"), want: hostname("https", 0)},
		{name: "credential over http", req: http(credential, "api.example.com"), want: field.ErrorList{field.Forbidden(rule.Child("http", "effects", "replace_headers"), "")}},
		{name: "rule without a kind", req: gateway(&ateapipb.EgressRule{}), want: field.ErrorList{field.Invalid(rule, nil, "")}},
		{
			name: "rule with two kinds",
			req:  gateway(&ateapipb.EgressRule{Http: &ateapipb.HttpRule{Hostnames: []string{"example.com"}}, Https: &ateapipb.HttpsRule{Hostnames: []string{"example.com"}}}),
			want: field.ErrorList{field.Invalid(rule, nil, "")},
		},
		{name: "passthrough without ports", req: passthrough(nil, "db.example.com"), want: field.ErrorList{field.Required(rule.Child("tls_passthrough", "ports"), "")}},
		{name: "passthrough to localhost", req: passthrough(port443, "example.com", "localhost"), want: hostname("tls_passthrough", 1)},
		{name: "name under localhost", req: http(nil, "app.localhost"), want: hostname("http", 0)},
		{name: "ipv6 address", req: https(nil, "fd00::1"), want: hostname("https", 0)},
		{name: "ip address in short form", req: https(nil, "127.1"), want: hostname("https", 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateCreateGatewayRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateListGatewaysRequest(t *testing.T) {
	tests := []struct {
		name string
		req  *v1alpha1.ListGatewaysRequest
		want field.ErrorList
	}{
		{name: "zero page size", req: &v1alpha1.ListGatewaysRequest{}},
		{name: "negative page size", req: &v1alpha1.ListGatewaysRequest{PageSize: -1}, want: field.ErrorList{field.Invalid(field.NewPath("page_size"), nil, "").WithOrigin("minimum")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateListGatewaysRequest(context.Background(), tt.req), tt.want)
		})
	}
}

func TestValidateUpdateGatewayRequest(t *testing.T) {
	tests := []struct {
		name string
		req  *v1alpha1.UpdateGatewayRequest
		want field.ErrorList
	}{
		{name: "valid", req: &v1alpha1.UpdateGatewayRequest{Gateway: &v1alpha1.Gateway{Metadata: &v1alpha1.ObjectMeta{Name: "gw"}}}},
		{name: "missing gateway", req: &v1alpha1.UpdateGatewayRequest{}, want: field.ErrorList{field.Required(field.NewPath("gateway"), "")}},
		{
			name: "rule for every host",
			req: &v1alpha1.UpdateGatewayRequest{Gateway: &v1alpha1.Gateway{
				Metadata: &v1alpha1.ObjectMeta{Name: "gw"},
				Spec:     &v1alpha1.GatewaySpec{Egress: []*ateapipb.EgressRule{{Https: &ateapipb.HttpsRule{Hostnames: []string{"*"}}}}},
			}},
			want: field.ErrorList{field.Invalid(field.NewPath("gateway", "spec", "egress").Index(0).Child("https", "hostnames").Index(0), nil, "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertValidateErr(t, apivalidation.ValidateUpdateGatewayRequest(context.Background(), tt.req), tt.want)
		})
	}
}
