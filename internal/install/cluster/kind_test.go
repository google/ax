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

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/ax/internal/install/executil"
	"go.yaml.in/yaml/v4"
)

type recordedRunner struct {
	calls []executil.Spec
	runFn func(executil.Spec) (executil.Result, error)
	// podman puts podman, as well as docker, on PATH.
	podman bool
}

func (r *recordedRunner) LookPath(name string) (string, error) {
	switch {
	case name == "docker", name == "kind", name == "kubectl", name == "podman" && r.podman:
		return "/usr/bin/" + name, nil
	default:
		return "", fmt.Errorf("not found: %s", name)
	}
}

func (r *recordedRunner) Run(_ context.Context, spec executil.Spec) (executil.Result, error) {
	r.calls = append(r.calls, spec)
	if r.runFn != nil {
		return r.runFn(spec)
	}
	return executil.Result{}, nil
}

func TestBuildKindConfig(t *testing.T) {
	cfg := BuildKindConfig()
	for _, want := range []string{
		"ClusterTrustBundle: true",
		"ClusterTrustBundleProjection: true",
		"PodCertificateRequest: true",
		`"certificates.k8s.io/v1beta1": "true"`,
		"serializeImagePulls: false",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("missing %q in BuildKindConfig():\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "/dev/kvm") {
		t.Fatalf("unexpected /dev/kvm in BuildKindConfig():\n%s", cfg)
	}
}

func TestKindProviderUpCreatesCluster(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.HasSuffix(cmd, "kind get clusters"):
				return executil.Result{Stdout: ""}, nil
			case strings.Contains(cmd, "kind get nodes"):
				return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	info, err := p.Up(context.Background(), UpOptions{})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if info.KubeContext != "ax-local" {
		t.Fatalf("KubeContext = %q, want %q", info.KubeContext, "ax-local")
	}

	var sawProxyARP, sawSetContext bool
	for _, c := range rr.calls {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.Contains(joined, "/dev/kvm") {
			t.Fatalf("unexpected /dev/kvm command: %q", joined)
		}
		if strings.Contains(joined, "net.ipv4.conf.all.proxy_arp=1") {
			sawProxyARP = true
		}
		if strings.Contains(joined, "config set-context ax-local --cluster=kind-ax-local --user=kind-ax-local") {
			sawSetContext = true
		}
	}
	if !sawProxyARP || !sawSetContext {
		t.Fatalf("missing expected calls (proxyARP=%v, setContext=%v)", sawProxyARP, sawSetContext)
	}
}

// A node that was just started (`ax local start` after `ax local stop`)
// refuses the first request: its API server has not loaded RBAC yet.
func TestKindProviderWaitNodesReadyRetries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		retry     time.Duration
		wantErr   bool
		wantCalls int
		wantFirst string // --timeout of the first kubectl wait
	}{
		// The retry is long enough for the time left to drop by a second.
		{name: "refused once", timeout: 2 * time.Minute, retry: 600 * time.Millisecond, wantCalls: 2, wantFirst: "--timeout=120s"},
		// kubectl wait takes a negative --timeout to mean "wait for a week".
		{name: "no time left", timeout: 0, wantErr: true, wantCalls: 1, wantFirst: "--timeout=1s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRunner{}
			rr.runFn = func(executil.Spec) (executil.Result, error) {
				if len(rr.calls) == 1 {
					return executil.Result{}, errors.New(`nodes is forbidden: User "kubernetes-admin" cannot list resource "nodes"`)
				}
				return executil.Result{}, nil
			}

			p := NewKindProvider(rr, &bytes.Buffer{})
			err := p.waitNodesReady(context.Background(), "kubectl", "ax-local", tc.timeout, tc.retry)
			if (err != nil) != tc.wantErr {
				t.Fatalf("waitNodesReady: %v, wantErr %v", err, tc.wantErr)
			}
			var got []string
			for _, c := range rr.calls {
				got = append(got, c.Args[len(c.Args)-1])
			}
			if len(got) != tc.wantCalls || got[0] != tc.wantFirst {
				t.Fatalf("kubectl wait ran with %q, want %d runs, the first with %q", got, tc.wantCalls, tc.wantFirst)
			}
			if len(got) == 2 && got[1] == got[0] {
				t.Fatalf("the second kubectl wait got %q again, want the time that is left", got[1])
			}
		})
	}
}

func TestKindProviderProtectsForeignKubeContext(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	foreignKubeconfig := `apiVersion: v1
kind: Config
contexts:
- name: ax-local
  context:
    cluster: minikube
    user: minikube
`
	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.Contains(cmd, "config view -o yaml"):
				return executil.Result{Stdout: foreignKubeconfig}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	if _, err := p.Up(context.Background(), UpOptions{}); err == nil || !strings.Contains(err.Error(), "minikube") {
		t.Fatalf("expected Up to refuse overwriting foreign ax-local context, got: %v", err)
	}
	for _, c := range rr.calls {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.Contains(joined, "create cluster") || strings.Contains(joined, "set-context") {
			t.Fatalf("unexpected mutating call when foreign context collided: %q", joined)
		}
	}

	rr.calls = nil
	if err := p.Delete(context.Background(), ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for _, c := range rr.calls {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.Contains(joined, "delete-context ax-local") {
			t.Fatalf("expected Delete not to remove foreign ax-local context, saw: %q", joined)
		}
	}
}

func TestKindProviderDeletesOwnedKubeContext(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	ownedKubeconfig := `apiVersion: v1
kind: Config
current-context: ax-local
contexts:
- name: ax-local
  context:
    cluster: kind-ax-local
    user: kind-ax-local
`
	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.Contains(cmd, "config view -o yaml"):
				return executil.Result{Stdout: ownedKubeconfig}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	if err := p.Delete(context.Background(), ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	sawDeleteCtx := false
	sawUnsetCurrent := false
	for _, c := range rr.calls {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.Contains(joined, "config delete-context ax-local") {
			sawDeleteCtx = true
		}
		if strings.Contains(joined, "config unset current-context") {
			sawUnsetCurrent = true
		}
	}
	if !sawDeleteCtx {
		t.Fatal("expected Delete to remove owned ax-local context")
	}
	if !sawUnsetCurrent {
		t.Fatal("expected Delete to unset current-context when active context was deleted")
	}
}

func TestKindProviderStatusSysctlWarning(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.Contains(cmd, "kind get nodes"):
				return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
			case strings.Contains(cmd, "inspect -f {{.State.Running}} ax-local-control-plane"):
				return executil.Result{Stdout: "true\n"}, nil
			case strings.Contains(cmd, "get deployment ate-api-server"):
				return executil.Result{Stdout: "/1"}, nil
			case strings.Contains(cmd, "sysctl -n net.ipv4.conf.all.proxy_arp"):
				return executil.Result{Stdout: "0\n"}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	st, err := p.Status(context.Background(), "ax-local")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Name != "ax-local" || st.KubeContext != "ax-local" {
		t.Fatalf("expected Name=ax-local and KubeContext=ax-local when running, got %+v", st)
	}
	if want := "degraded: ate-api-server (0/1 available); node sysctls reset after restart; run 'ax local start' to restore"; st.SubstrateStatus != want {
		t.Fatalf("SubstrateStatus = %q, want %q", st.SubstrateStatus, want)
	}
}

func TestKindProviderStatusSubstrateWorkloads(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	for _, tc := range []struct {
		name          string
		clusterName   string
		node          string
		workloadsJSON string
		proxyARP      string
		want          string
	}{
		{
			name:        "all workloads healthy",
			clusterName: "ax-local",
			node:        "ax-local-control-plane",
			proxyARP:    "1\n",
			workloadsJSON: `{"items":[
				{"kind":"StatefulSet","metadata":{"namespace":"ate-system","name":"postgres"},"spec":{"replicas":1},"status":{"availableReplicas":1}},
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-router"},"spec":{"replicas":1},"status":{"availableReplicas":1}},
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-egress"},"spec":{"replicas":1},"status":{"availableReplicas":1}},
				{"kind":"DaemonSet","metadata":{"namespace":"ate-system","name":"atelet"},"status":{"desiredNumberScheduled":1,"numberAvailable":1}},
				{"kind":"Deployment","metadata":{"namespace":"ate-workers","name":"ax-workers"},"spec":{"replicas":1},"status":{"availableReplicas":1}}
			]}`,
			want: "ate-api-server (1/1 available)",
		},
		{
			name:        "atenet-router unready (#754)",
			clusterName: "ax-local",
			node:        "ax-local-control-plane",
			proxyARP:    "1\n",
			workloadsJSON: `{"items":[
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-router"},"spec":{"replicas":1},"status":{"availableReplicas":0}},
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-egress"},"spec":{"replicas":1},"status":{"availableReplicas":1}}
			]}`,
			want: "degraded: atenet-router (0/1 available)",
		},
		{
			name:        "both envoy gateways unready",
			clusterName: "ax-local",
			node:        "ax-local-control-plane",
			proxyARP:    "1\n",
			workloadsJSON: `{"items":[
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-router"},"spec":{"replicas":1},"status":{"availableReplicas":0}},
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-egress"},"spec":{"replicas":1},"status":{"availableReplicas":0}}
			]}`,
			want: "degraded: atenet-router (0/1 available), " +
				"atenet-egress (0/1 available)",
		},
		{
			name:        "statefulset, daemonset and workers on a custom cluster name",
			clusterName: "dev",
			node:        "dev-control-plane",
			proxyARP:    "1\n",
			workloadsJSON: `{"items":[
				{"kind":"StatefulSet","metadata":{"namespace":"ate-system","name":"postgres"},"spec":{"replicas":1},"status":{"availableReplicas":0}},
				{"kind":"DaemonSet","metadata":{"namespace":"ate-system","name":"atelet"},"status":{"desiredNumberScheduled":1,"numberAvailable":0}},
				{"kind":"Deployment","metadata":{"namespace":"ate-workers","name":"ax-workers"},"spec":{"replicas":1},"status":{"availableReplicas":0}}
			]}`,
			want: "degraded: postgres (0/1 available), " +
				"atelet (0/1 available), ax-workers (0/1 available)",
		},
		{
			name:        "scaled to zero or absent is not degraded",
			clusterName: "ax-local",
			node:        "ax-local-control-plane",
			proxyARP:    "1\n",
			workloadsJSON: `{"items":[
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"rustfs"},"spec":{"replicas":0},"status":{}},
				{"kind":"Deployment","metadata":{"namespace":"other","name":"atenet-router"},"spec":{"replicas":1},"status":{}}
			]}`,
			want: "ate-api-server (1/1 available)",
		},
		{
			name:        "atenet-router unready and sysctls reset",
			clusterName: "ax-local",
			node:        "ax-local-control-plane",
			proxyARP:    "0\n",
			workloadsJSON: `{"items":[
				{"kind":"Deployment","metadata":{"namespace":"ate-system","name":"atenet-router"},"spec":{"replicas":1},"status":{"availableReplicas":0}}
			]}`,
			want: "degraded: atenet-router (0/1 available); " +
				"node sysctls reset after restart; run 'ax local start' to restore",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRunner{
				runFn: func(spec executil.Spec) (executil.Result, error) {
					cmd := spec.Name + " " + strings.Join(spec.Args, " ")
					switch {
					case strings.HasSuffix(cmd, "kind version"):
						return executil.Result{Stdout: "kind v0.32.0\n"}, nil
					case strings.Contains(cmd, "kind get nodes"):
						return executil.Result{Stdout: tc.node + "\n"}, nil
					case strings.Contains(cmd, "inspect -f {{.State.Running}} "+tc.node):
						return executil.Result{Stdout: "true\n"}, nil
					case strings.Contains(cmd, "get deployment ate-api-server"):
						return executil.Result{Stdout: "1/1"}, nil
					case strings.Contains(cmd, "get deployments,statefulsets,daemonsets -A -o json"):
						return executil.Result{Stdout: tc.workloadsJSON}, nil
					case strings.Contains(cmd, "sysctl -n net.ipv4.conf.all.proxy_arp"):
						return executil.Result{Stdout: tc.proxyARP}, nil
					default:
						return executil.Result{}, nil
					}
				},
			}

			p := NewKindProvider(rr, &bytes.Buffer{})
			st, err := p.Status(context.Background(), tc.clusterName)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.SubstrateStatus != tc.want {
				t.Fatalf("SubstrateStatus =\n  %q\nwant\n  %q", st.SubstrateStatus, tc.want)
			}
		})
	}
}

// substrateWorkloads must name the workloads of the Agent Substrate manifests
// that `ax local start` applies, so that `ax local status` reports each of
// them. The manifests change when Substrate is bumped
// (hack/sync-substrate-manifests.sh); this test fails until the list follows.
func TestSubstrateWorkloadsMatchManifests(t *testing.T) {
	files, err := filepath.Glob("../substrate/manifests/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Substrate manifests found: %v", err)
	}
	var want []string
	sawWorkerPool := false
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var doc struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name      string `yaml:"name"`
					Namespace string `yaml:"namespace"`
				} `yaml:"metadata"`
			}
			if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("decoding %s: %v", file, err)
			}
			ns, name := doc.Metadata.Namespace, doc.Metadata.Name
			switch doc.Kind {
			case "Deployment", "StatefulSet", "DaemonSet":
				// Status prints ate-api-server itself, and Substrate runs
				// without the telemetry stack in otel-system.
				if ns == "otel-system" || (ns == "ate-system" && name == "ate-api-server") {
					continue
				}
				want = append(want, ns+"/"+strings.ToLower(doc.Kind)+"/"+name)
			case "WorkerPool":
				// ate-controller creates a Deployment with the name of the
				// WorkerPool; the manifests do not contain it.
				sawWorkerPool = true
				want = append(want, ns+"/deployment/"+name)
			}
		}
	}
	if !sawWorkerPool {
		t.Error("the manifests have no WorkerPool; has the worker pool moved?")
	}

	var got []string
	for _, w := range substrateWorkloads {
		got = append(got, w.namespace+"/"+w.kind+"/"+w.name)
	}
	slices.Sort(want)
	slices.Sort(got)
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("the Substrate manifests have %s, which substrateWorkloads (kind.go) does not list: `ax local status` would not report it", w)
		}
	}
	for _, g := range got {
		if !slices.Contains(want, g) {
			t.Errorf("substrateWorkloads (kind.go) lists %s, which the Substrate manifests no longer have", g)
		}
	}
}

func TestKindProviderStatusNotFound(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			if strings.HasSuffix(cmd, "kind version") {
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			}
			return executil.Result{}, nil
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	st, err := p.Status(context.Background(), "")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != StateAbsent || st.Name != "N/A" || st.KubeContext != "N/A" {
		t.Fatalf("expected State=NotFound, Name=N/A, KubeContext=N/A when absent, got %+v", st)
	}
}

// With docker and podman both running, Status finds a cluster that podman runs
// although docker is the preferred engine (#767).
func TestKindProviderStatusFindsClusterOfOtherEngine(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := &recordedRunner{
		podman: true,
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			podman := slices.Contains(spec.Env, "KIND_EXPERIMENTAL_PROVIDER=podman")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.Contains(cmd, "kind get nodes") && podman:
				return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
			case cmd == "/usr/bin/podman inspect -f {{.State.Running}} ax-local-control-plane":
				return executil.Result{Stdout: "true\n"}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	st, err := p.Status(context.Background(), "ax-local")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != StateRunning || st.Name != "ax-local" || !st.Runtime.IsPodman {
		t.Fatalf("Status = %+v, want a running ax-local on podman", st)
	}
}

// A failing `kind get nodes` is an error, not a cluster that does not exist.
func TestKindProviderStatusListNodesFails(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			if strings.HasSuffix(cmd, "kind version") {
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			}
			if strings.Contains(cmd, "get nodes") {
				return executil.Result{}, errors.New("exit status 1")
			}
			return executil.Result{}, nil
		},
	}

	p := NewKindProvider(rr, &bytes.Buffer{})
	if _, err := p.Status(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "listing the nodes") {
		t.Fatalf("Status error = %v, want one about listing the nodes", err)
	}
}

// A host whose containers have no outbound network (the friction log's
// workstation): Up still returns the cluster, and says why pulls will fail.
func TestKindProviderUpWarnsWithoutEgress(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	for _, tc := range []struct {
		name         string
		curl         executil.Result
		curlFails    bool
		forwarding   string
		wantWarnings []string
	}{
		{
			name:       "forwarding off",
			curl:       executil.Result{ExitCode: 28, Stderr: "curl: (28) Connection timed out after 5001 milliseconds\n"},
			curlFails:  true,
			forwarding: "false\n",
			wantWarnings: []string{
				"Warning: Kind node ax-local-control-plane cannot reach https://ghcr.io/v2/",
				"curl: (28) Connection timed out",
				"IPv4 forwarding off",
			},
		},
		{
			name:         "other cause",
			curl:         executil.Result{ExitCode: 6, Stderr: "curl: (6) Could not resolve host: ghcr.io\n"},
			curlFails:    true,
			forwarding:   "true\n",
			wantWarnings: []string{"Could not resolve host", "proxy that containers do not use"},
		},
		{name: "reachable", forwarding: "true\n"},
		{name: "no curl in the node image", curl: executil.Result{ExitCode: 127}, curlFails: true, forwarding: "false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRunner{
				runFn: func(spec executil.Spec) (executil.Result, error) {
					cmd := spec.Name + " " + strings.Join(spec.Args, " ")
					switch {
					case strings.HasSuffix(cmd, "kind version"):
						return executil.Result{Stdout: "kind v0.32.0\n"}, nil
					case strings.Contains(cmd, "kind get nodes"):
						return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
					case strings.Contains(cmd, "exec ax-local-control-plane curl"):
						if tc.curlFails {
							return tc.curl, fmt.Errorf("exit status %d", tc.curl.ExitCode)
						}
						return executil.Result{}, nil
					case strings.Contains(cmd, "{{.IPv4Forwarding}}"):
						return executil.Result{Stdout: tc.forwarding}, nil
					}
					return executil.Result{}, nil
				},
			}
			var out bytes.Buffer
			p := NewKindProvider(rr, &out)
			p.hostInotifyInstances = func() int { return recommendedInotifyInstances }
			if _, err := p.Up(context.Background(), UpOptions{}); err != nil {
				t.Fatalf("Up: %v", err)
			}
			if len(tc.wantWarnings) == 0 && strings.Contains(out.String(), "Warning") {
				t.Fatalf("unexpected warning:\n%s", out.String())
			}
			for _, want := range tc.wantWarnings {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output does not contain %q:\n%s", want, out.String())
				}
			}
		})
	}
}

func TestKindProviderUpWarnsWhenNodeImageUnused(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	for _, tc := range []struct {
		name      string
		nodeImage string
		// localID is the ID of nodeImage on the host; empty when it is not there.
		localID  string
		wantWarn bool
	}{
		{name: "no node image asked for"},
		{name: "same name, not on the host", nodeImage: "ax-local-node:v1"},
		{name: "same name, same image", nodeImage: "ax-local-node:v1", localID: "sha256:aaa"},
		{name: "same name, rebuilt", nodeImage: "ax-local-node:v1", localID: "sha256:bbb", wantWarn: true},
		{name: "other name, same image", nodeImage: "ax-local-node:latest", localID: "sha256:aaa"},
		{name: "other name, not on the host", nodeImage: "ax-local-node:v2", wantWarn: true},
		{name: "other image", nodeImage: "ax-local-node:v2", localID: "sha256:bbb", wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRunner{
				runFn: func(spec executil.Spec) (executil.Result, error) {
					cmd := spec.Name + " " + strings.Join(spec.Args, " ")
					switch {
					case strings.HasSuffix(cmd, "kind version"):
						return executil.Result{Stdout: "kind v0.32.0\n"}, nil
					case strings.Contains(cmd, "kind get clusters"):
						return executil.Result{Stdout: "ax-local\n"}, nil
					case strings.Contains(cmd, "kind get nodes"):
						return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
					case strings.Contains(cmd, "{{.State.Running}}"):
						return executil.Result{Stdout: "true\n"}, nil
					case strings.Contains(cmd, "{{.Config.Image}} {{.Image}}"):
						return executil.Result{Stdout: "ax-local-node:v1 sha256:aaa\n"}, nil
					case strings.Contains(cmd, "image inspect"):
						if tc.localID == "" {
							return executil.Result{ExitCode: 1}, fmt.Errorf("exit status 1")
						}
						return executil.Result{Stdout: tc.localID + "\n"}, nil
					case strings.Contains(cmd, "{{.IPv4Forwarding}}"):
						return executil.Result{Stdout: "true\n"}, nil
					}
					return executil.Result{}, nil
				},
			}
			var out bytes.Buffer
			p := NewKindProvider(rr, &out)
			if _, err := p.Up(context.Background(), UpOptions{NodeImage: tc.nodeImage}); err != nil {
				t.Fatalf("Up: %v", err)
			}
			warned := strings.Contains(out.String(), "is not used")
			if warned != tc.wantWarn {
				t.Fatalf("warned = %v, want %v:\n%s", warned, tc.wantWarn, out.String())
			}
			if tc.wantWarn && !strings.Contains(out.String(), "runs node image ax-local-node:v1, so node image "+tc.nodeImage) {
				t.Errorf("warning does not name both images:\n%s", out.String())
			}
		})
	}
}

func TestLoopbackRegistries(t *testing.T) {
	got := loopbackRegistries([]string{
		"localhost:5001/ax-server@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"localhost:5001/ax-runner:latest",
		"127.0.0.1:5002/ax-runner-volume",
		"[::1]:5003/ax-server",
		"localhost/ax-server",
		"ghcr.io/google/ax/ax-server:v1.0.0",
		"registry.example.com:5000/ax-server",
		"busybox",
		"",
	})
	want := []string{"127.0.0.1:5002", "[::1]:5003", "localhost", "localhost:5001"}
	if !slices.Equal(got, want) {
		t.Fatalf("loopbackRegistries() = %q, want %q", got, want)
	}
}

// localRegistryRunner answers as a host with a container my-registry that is
// not yet on the network of the cluster.
func localRegistryRunner(registryRunning bool) *recordedRunner {
	return &recordedRunner{
		runFn: func(spec executil.Spec) (executil.Result, error) {
			cmd := spec.Name + " " + strings.Join(spec.Args, " ")
			switch {
			case strings.HasSuffix(cmd, "kind version"):
				return executil.Result{Stdout: "kind v0.32.0\n"}, nil
			case strings.Contains(cmd, "kind get nodes"):
				return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
			case strings.HasSuffix(cmd, "{{.State.Running}} my-registry"):
				if !registryRunning {
					return executil.Result{}, fmt.Errorf("no such container")
				}
				return executil.Result{Stdout: "true\n"}, nil
			case strings.Contains(cmd, ".NetworkSettings.Networks") && strings.HasSuffix(cmd, "ax-local-control-plane"):
				return executil.Result{Stdout: "kind\n"}, nil
			case strings.Contains(cmd, ".NetworkSettings.Networks") && strings.HasSuffix(cmd, "my-registry"):
				return executil.Result{Stdout: "bridge\n"}, nil
			default:
				return executil.Result{}, nil
			}
		},
	}
}

func TestKindProviderUpServesLoopbackRegistry(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	rr := localRegistryRunner(true)
	p := NewKindProvider(rr, &bytes.Buffer{})
	if _, err := p.Up(context.Background(), UpOptions{
		Images: []string{
			"localhost:5001/ax-server@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			"ghcr.io/google/ax/ax-runner:v1.0.0",
		},
		LocalRegistry: "my-registry:5050",
	}); err != nil {
		t.Fatalf("Up: %v", err)
	}

	var connected bool
	var hosts string
	for _, c := range rr.calls {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.HasSuffix(joined, "network connect kind my-registry") {
			connected = true
		}
		if strings.Contains(joined, "exec -i ax-local-control-plane") && strings.HasSuffix(joined, "/etc/containerd/certs.d/localhost:5001") {
			raw, err := io.ReadAll(c.Stdin)
			if err != nil {
				t.Fatalf("reading hosts.toml: %v", err)
			}
			hosts = string(raw)
		}
		if strings.Contains(joined, "certs.d/ghcr.io") {
			t.Fatalf("unexpected registry configuration for a remote registry: %q", joined)
		}
	}
	if !connected {
		t.Errorf("expected my-registry to be connected to the network of the nodes, calls: %v", rr.calls)
	}
	if want := "[host.\"http://my-registry:5050\"]\n"; hosts != want {
		t.Errorf("hosts.toml for localhost:5001 = %q, want %q", hosts, want)
	}
}

func TestKindProviderUpNeedsLocalRegistry(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	for _, tc := range []struct {
		name          string
		localRegistry string
		wantErr       []string
	}{
		{
			name:          "registry container not running",
			localRegistry: "my-registry:5050",
			wantErr:       []string{`"my-registry"`, "-p 127.0.0.1:5001:5050 --name my-registry"},
		},
		{name: "no registry for localhost images", wantErr: []string{"localhost:5001", "no registry serves"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := localRegistryRunner(false)
			p := NewKindProvider(rr, &bytes.Buffer{})
			_, err := p.Up(context.Background(), UpOptions{
				Images:        []string{"localhost:5001/ax-server:latest"},
				LocalRegistry: tc.localRegistry,
			})
			for _, want := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("Up error = %v, want it to contain %q", err, want)
				}
			}
			for _, c := range rr.calls {
				if joined := c.Name + " " + strings.Join(c.Args, " "); strings.Contains(joined, "create cluster") {
					t.Fatalf("expected no cluster to be created, saw: %q", joined)
				}
			}
		})
	}
}

func TestKindProviderUpInotifyPreflight(t *testing.T) {
	t.Setenv("AX_HOME", t.TempDir())
	t.Setenv("CONTAINER_CLI", "")

	for _, tc := range []struct {
		name        string
		limit       int
		createErr   error
		wantWarning bool
		wantHint    bool
	}{
		{
			name:        "low limit warns when create succeeds",
			limit:       256,
			wantWarning: true,
		},
		{
			name:        "low limit warns and hints when create fails",
			limit:       256,
			createErr:   errors.New("kubeadm init failed: connection refused"),
			wantWarning: true,
			wantHint:    true,
		},
		{
			name:      "sufficient limit adds no warning or hint on failure",
			limit:     1024,
			createErr: errors.New("kubeadm init failed: connection refused"),
		},
		{
			name:      "unknown limit adds no warning or hint on failure",
			limit:     0,
			createErr: errors.New("kubeadm init failed: connection refused"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRunner{
				runFn: func(spec executil.Spec) (executil.Result, error) {
					cmd := spec.Name + " " + strings.Join(spec.Args, " ")
					switch {
					case strings.HasSuffix(cmd, "kind version"):
						return executil.Result{Stdout: "kind v0.32.0\n"}, nil
					case strings.HasSuffix(cmd, "kind get clusters"):
						return executil.Result{Stdout: ""}, nil
					case strings.Contains(cmd, "create cluster"):
						return executil.Result{}, tc.createErr
					case strings.Contains(cmd, "kind get nodes"):
						return executil.Result{Stdout: "ax-local-control-plane\n"}, nil
					default:
						return executil.Result{}, nil
					}
				},
			}

			var out bytes.Buffer
			p := NewKindProvider(rr, &out)
			p.hostInotifyInstances = func() int { return tc.limit }

			_, err := p.Up(context.Background(), UpOptions{})
			if (err != nil) != (tc.createErr != nil) {
				t.Fatalf("Up error = %v, wantErr=%v", err, tc.createErr != nil)
			}
			gotWarning := strings.Contains(out.String(), "fs.inotify.max_user_instances")
			if gotWarning != tc.wantWarning {
				t.Errorf("warning in output = %v, want %v\noutput:\n%s", gotWarning, tc.wantWarning, out.String())
			}
			gotHint := err != nil && strings.Contains(err.Error(), "sudo sysctl fs.inotify.max_user_instances=1024")
			if gotHint != tc.wantHint {
				t.Errorf("inotify hint in error = %v, want %v\nerr: %v", gotHint, tc.wantHint, err)
			}
		})
	}
}
