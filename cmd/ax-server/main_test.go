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
	"strings"
	"testing"
)

func TestValidateRunnerVolumeImage(t *testing.T) {
	for _, tt := range []struct {
		image   string
		wantErr bool
	}{
		{image: "", wantErr: true},
		{image: "ghcr.io/google/ax/ax-runner-volume@sha256:" + strings.Repeat("a", 64)},
		{image: "ghcr.io/google/ax/ax-runner-volume:latest", wantErr: true},
		{image: "ghcr.io/google/ax/ax-runner-volume", wantErr: true},
	} {
		if err := validateRunnerVolumeImage(tt.image); (err != nil) != tt.wantErr {
			t.Errorf("validateRunnerVolumeImage(%q) = %v, want error: %v", tt.image, err, tt.wantErr)
		}
	}
}

func TestValidateRouterURL(t *testing.T) {
	for _, tt := range []struct {
		routerURL string
		wantErr   bool
	}{
		{routerURL: "https://atenet-router.ate-system.svc.cluster.local:443"},
		{routerURL: "http://127.0.0.1:8080"},
		{routerURL: "", wantErr: true},
		{routerURL: "atenet-router.ate-system.svc.cluster.local:443", wantErr: true},
	} {
		if err := validateRouterURL(tt.routerURL); (err != nil) != tt.wantErr {
			t.Errorf("validateRouterURL(%q) = %v, want error: %v", tt.routerURL, err, tt.wantErr)
		}
	}
}

func TestDescribeStore(t *testing.T) {
	tests := []struct {
		name string
		conn string
		want string
	}{
		{
			name: "password in userinfo",
			conn: "postgres://ax:secret@db:5432/ax?sslmode=disable",
			want: "ax@db:5432/ax",
		},
		{
			name: "password in query",
			conn: "postgres://ax@db:5432/ax?sslmode=disable&password=secret",
			want: "ax@db:5432/ax",
		},
		{
			name: "keyword DSN",
			conn: "host=db port=5432 user=ax password=secret dbname=ax sslmode=disable",
			want: "ax@db:5432/ax",
		},
		{
			name: "unparseable",
			conn: "postgres://ax:secret@db:notaport/ax",
			want: "<unparseable>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describeStore(tt.conn)
			if strings.Contains(got, "secret") {
				t.Fatalf("describeStore(%q) = %q, leaks the password", tt.conn, got)
			}
			if got != tt.want {
				t.Errorf("describeStore(%q) = %q, want %q", tt.conn, got, tt.want)
			}
		})
	}
}
