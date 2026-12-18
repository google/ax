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

package axdeploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/ax/deploy"
	"github.com/google/ax/internal/install/executil"
	"github.com/google/ax/internal/tunnel"
	"github.com/google/ax/internal/version"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"go.yaml.in/yaml/v4"
)

// DefaultServerImage returns the ax-server container image used when
// --server-image and $AX_SERVER_IMAGE are unset. Official release binaries
// (version.IsRelease) default to the matching ghcr.io/google/ax/ax-server:<tag>
// image, pinned with @<version.ServerImageDigest> when stamped at release time
// (otherwise resolved to @sha256 by EnsureDigestPinned). Unversioned dev builds
// return "" so they fail fast unless --server-image or $AX_SERVER_IMAGE is set.
func DefaultServerImage() string {
	return defaultImage("ax-server", version.ServerImageDigest)
}

// DefaultRunnerVolumeImage returns the runner volume image
// (Dockerfile.runner-volume) used when --runner-volume-image and
// $AX_RUNNER_VOLUME_IMAGE are unset: the ax-runner-volume image of the
// binary's release, by the rules of DefaultServerImage. ax-server mounts it
// read-only into task containers and runs the runner from it, so task images
// need no runner baked in.
func DefaultRunnerVolumeImage() string {
	return defaultImage("ax-runner-volume", version.RunnerVolumeImageDigest)
}

// defaultImage returns the reference of release image name that matches the
// binary, pinned by digest when one was stamped, or "" on a dev build.
func defaultImage(name, digest string) string {
	if !version.IsRelease() {
		return ""
	}
	ref := version.Image(name)
	if d := strings.TrimSpace(digest); d != "" {
		return ref + "@" + d
	}
	return ref
}

// InstallOptions configures `ax install`.
type InstallOptions struct {
	KubeContext string
	Namespace   string
	ServerImage string
	// RunnerVolumeImage is the runner volume image; see
	// DefaultRunnerVolumeImage.
	RunnerVolumeImage string
	// UniharnessImage is the optional uniharness image (Dockerfile.uniharness).
	UniharnessImage string
	RolloutTimeout  time.Duration
	Runner          executil.Runner
	ToolURLs        executil.ToolURLs
	HTTPClient      *http.Client
	Out             io.Writer
}

// PostgresOptions configures StartPostgres.
type PostgresOptions struct {
	KubeContext string
	Namespace   string
	Runner      executil.Runner
	ToolURLs    executil.ToolURLs
	Out         io.Writer
}

// StartPostgres ensures the target namespace and ax-postgres Secret exist and
// applies the ax-postgres manifest without waiting for the StatefulSet rollout.
// Callers such as `ax local start` can invoke it before bootstrapping Agent
// Substrate so PVC provisioning, image pull, and database initialization
// overlap with Substrate startup.
func StartPostgres(ctx context.Context, opts PostgresOptions) error {
	r := opts.Runner
	if r == nil {
		r = executil.OSRunner{}
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	ns := opts.Namespace
	if ns == "" {
		ns = v1alpha1.DefaultSystemNamespace
	}
	if err := deploy.ValidateNamespace(ns); err != nil {
		return err
	}

	kubectlBin, err := executil.EnsureKubectl(ctx, r, opts.ToolURLs, out)
	if err != nil {
		return err
	}
	k := &kubectlClient{runner: r, kubectl: kubectlBin, context: opts.KubeContext, out: out}
	if err := ensureLabeledNamespace(ctx, k, ns); err != nil {
		return err
	}
	fmt.Fprintf(out, "==> Starting ax-postgres in namespace %q...\n", ns)
	return applyPostgres(ctx, k, ns)
}

// UninstallOptions configures `ax uninstall`.
type UninstallOptions struct {
	KubeContext    string
	Namespace      string
	RolloutTimeout time.Duration
	Runner         executil.Runner
	ToolURLs       executil.ToolURLs
	Out            io.Writer
}

// Install authorizes ax-server in Agent Substrate, resolves or builds AX
// container images (digest-pinning the server and runner volume images), and deploys ax-postgres and ax-server into Namespace.
func Install(ctx context.Context, opts InstallOptions) error {
	r := opts.Runner
	if r == nil {
		r = executil.OSRunner{}
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	ns := opts.Namespace
	if ns == "" {
		ns = v1alpha1.DefaultSystemNamespace
	}
	if err := deploy.ValidateNamespace(ns); err != nil {
		return err
	}
	if _, _, err := ResolveImageInputs(opts.ServerImage, opts.RunnerVolumeImage); err != nil {
		return err
	}
	timeout := opts.RolloutTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}

	srvImg, runnerImg, err := resolveImages(ctx, opts)
	if err != nil {
		return err
	}
	var uniharnessImg string
	if raw := firstNonEmpty(opts.UniharnessImage, os.Getenv("AX_UNIHARNESS_IMAGE")); raw != "" {
		uniharnessImg, err = EnsureDigestPinned(ctx, raw, opts.HTTPClient)
		if err != nil {
			return err
		}
	}

	kubectlBin, err := executil.EnsureKubectl(ctx, r, opts.ToolURLs, out)
	if err != nil {
		return err
	}
	k := &kubectlClient{runner: r, kubectl: kubectlBin, context: opts.KubeContext, out: out}

	fmt.Fprintf(out, "==> Configuring Agent Substrate permissions for %s/ax-server...\n", ns)
	if err := GrantSubstrateAccess(ctx, k, ns, timeout, out); err != nil {
		return err
	}

	fmt.Fprintf(out, "==> Deploying ax-postgres in namespace %q...\n", ns)
	if err := applyPostgres(ctx, k, ns); err != nil {
		return err
	}
	if err := k.rolloutStatus(ctx, ns, "statefulset/ax-postgres", timeout); err != nil {
		return err
	}

	srvManifest, err := deploy.RenderServer(deploy.ServerConfig{
		Namespace:         ns,
		ServerImage:       srvImg,
		RunnerVolumeImage: runnerImg,
		UniharnessImage:   uniharnessImg,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "==> Deploying ax-server (%s)...\n", srvImg)
	fmt.Fprintf(out, "    runner volume image: %s\n", runnerImg)
	if uniharnessImg != "" {
		fmt.Fprintf(out, "    uniharness image: %s\n", uniharnessImg)
	}
	if _, err := k.run(ctx, bytes.NewReader(srvManifest), "apply", "-f", "-"); err != nil {
		return fmt.Errorf("applying ax-server: %w", err)
	}
	if err := k.rolloutStatus(ctx, ns, "deployment/ax-server", timeout); err != nil {
		return err
	}

	// Stop any stale port-forward tunnel so the next CLI call reconnects cleanly
	// to the newly rolled pod.
	stopTunnel(opts.KubeContext, ns)

	fmt.Fprintf(out, "==> AX is ready in namespace %q.\n", ns)
	return nil
}

// stopTunnel stops the CLI's tunnel to AX in namespace ns of the kube context.
// The context's tunnels to AX in other namespaces stay.
func stopTunnel(kubeContext, ns string) {
	ctxName, err := tunnel.CurrentContext(kubeContext)
	if err != nil || ctxName == "" {
		return
	}
	if t, err := tunnel.GetTunnel(ctxName, ns); err == nil {
		_ = tunnel.StopTunnel(t)
	}
}

// Uninstall removes AX workloads from Namespace (preserving
// ax-postgres PVCs and password Secret by default) and revokes ax-server's
// caller permissions in Agent Substrate.
func Uninstall(ctx context.Context, opts UninstallOptions) error {
	r := opts.Runner
	if r == nil {
		r = executil.OSRunner{}
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	ns := opts.Namespace
	if ns == "" {
		ns = v1alpha1.DefaultSystemNamespace
	}
	if err := deploy.ValidateNamespace(ns); err != nil {
		return err
	}
	timeout := opts.RolloutTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}

	stopTunnel(opts.KubeContext, ns)

	kubectlBin, err := executil.EnsureKubectl(ctx, r, opts.ToolURLs, out)
	if err != nil {
		return err
	}
	k := &kubectlClient{runner: r, kubectl: kubectlBin, context: opts.KubeContext, out: out}

	fmt.Fprintf(out, "==> Removing AX workloads from namespace %q (preserving PostgreSQL PVC data)...\n", ns)
	for _, target := range [][]string{
		{"-n", ns, "delete", "deployment", "ax-server", "--ignore-not-found"},
		{"-n", ns, "delete", "service", "ax-server", "--ignore-not-found"},
		{"-n", ns, "delete", "configmap", "ax-otel-config", "--ignore-not-found"},
		{"-n", ns, "delete", "networkpolicy", "ax-server", "--ignore-not-found"},
		{"-n", ns, "delete", "serviceaccount", "ax-server", "--ignore-not-found"},
		{"-n", ns, "delete", "statefulset", "ax-postgres", "--ignore-not-found"},
		{"-n", ns, "delete", "service", "ax-postgres", "--ignore-not-found"},
		{"-n", ns, "delete", "networkpolicy", "ax-postgres", "--ignore-not-found"},
	} {
		if _, err := k.run(ctx, nil, target...); err != nil {
			return fmt.Errorf("deleting %s: %w", strings.Join(target, " "), err)
		}
	}

	fmt.Fprintf(out, "==> Revoking %s/ax-server permissions in Agent Substrate...\n", ns)
	if err := RevokeSubstrateAccess(ctx, k, ns, timeout, out); err != nil {
		return err
	}

	fmt.Fprintf(out, "==> Uninstalled AX from namespace %q.\n", ns)
	return nil
}

// ResolveImageInputs resolves the server image and the runner volume image.
// Each comes from its explicit flag, else its environment override
// ($AX_SERVER_IMAGE / $AX_RUNNER_VOLUME_IMAGE), else its package default
// (DefaultServerImage / DefaultRunnerVolumeImage). It fails when either is
// unset.
func ResolveImageInputs(serverImage, runnerVolumeImage string) (srvImg, runnerImg string, err error) {
	srvImg = firstNonEmpty(serverImage, os.Getenv("AX_SERVER_IMAGE"), DefaultServerImage())
	if srvImg == "" {
		return "", "", fmt.Errorf("--server-image (or $AX_SERVER_IMAGE) is required on development builds (release builds default to their own version)")
	}
	runnerImg = firstNonEmpty(runnerVolumeImage, os.Getenv("AX_RUNNER_VOLUME_IMAGE"), DefaultRunnerVolumeImage())
	if runnerImg == "" {
		return "", "", fmt.Errorf("--runner-volume-image (or $AX_RUNNER_VOLUME_IMAGE) is required on development builds (release builds default to their own version)")
	}
	return srvImg, runnerImg, nil
}

// firstNonEmpty returns the first value that is not blank, trimmed.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// resolveImages resolves the image inputs and pins each one by digest.
func resolveImages(ctx context.Context, opts InstallOptions) (srvImg, runnerImg string, err error) {
	srvImg, runnerImg, err = ResolveImageInputs(opts.ServerImage, opts.RunnerVolumeImage)
	if err != nil {
		return "", "", err
	}
	for _, img := range []*string{&srvImg, &runnerImg} {
		if *img, err = EnsureDigestPinned(ctx, *img, opts.HTTPClient); err != nil {
			return "", "", err
		}
	}
	return srvImg, runnerImg, nil
}

func generateRandomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type kubectlClient struct {
	runner  executil.Runner
	kubectl string
	context string
	// out receives the pod status while rolloutStatus waits; nil prints nothing.
	out io.Writer
}

func (k *kubectlClient) run(ctx context.Context, stdin io.Reader, args ...string) (executil.Result, error) {
	var full []string
	if k.context != "" {
		full = append(full, "--context", k.context)
	}
	full = append(full, args...)
	return k.runner.Run(ctx, executil.Spec{
		Name:  k.kubectl,
		Args:  full,
		Stdin: stdin,
	})
}

func (k *kubectlClient) exists(ctx context.Context, namespace, kind, name string) bool {
	var args []string
	if namespace != "" {
		args = append(args, "-n", namespace)
	}
	args = append(args, "get", kind, name, "-o", "name")
	_, err := k.run(ctx, nil, args...)
	return err == nil
}

// rolloutStatus waits for target to roll out. While it waits it prints what
// the pods of target are waiting for, and a timeout error quotes it
// (executil.WaitRollout).
func (k *kubectlClient) rolloutStatus(ctx context.Context, namespace, target string, timeout time.Duration) error {
	return executil.WaitRollout(ctx, k.runner, executil.RolloutOptions{
		Kubectl:     k.kubectl,
		KubeContext: k.context,
		Namespace:   namespace,
		Target:      target,
		Timeout:     timeout,
		Out:         k.out,
	})
}

func applyPostgres(ctx context.Context, k *kubectlClient, ns string) error {
	// Ensure ax-postgres Secret exists once (never overwrite on upgrades, and
	// intentionally omit ax.io/credential="true" so egress injection refuses it).
	if err := ensurePostgresSecret(ctx, k, ns); err != nil {
		return err
	}

	pgManifest, err := deploy.RenderPostgres(ns)
	if err != nil {
		return err
	}
	if _, err := k.run(ctx, bytes.NewReader(pgManifest), "apply", "-f", "-"); err != nil {
		return fmt.Errorf("applying ax-postgres: %w", err)
	}
	return nil
}

func ensurePostgresSecret(ctx context.Context, k *kubectlClient, namespace string) error {
	res, err := k.run(ctx, nil, "-n", namespace, "get", "secret", "ax-postgres", "-o", "name")
	if err == nil {
		return nil
	}
	lowerErr := strings.ToLower(res.Stderr + " " + err.Error())
	if !strings.Contains(lowerErr, "notfound") && !strings.Contains(lowerErr, "not found") {
		return fmt.Errorf("checking existing secret/ax-postgres in namespace %q: %w", namespace, err)
	}

	pw, err := generateRandomPassword()
	if err != nil {
		return err
	}
	return k.createPostgresSecret(ctx, namespace, pw)
}

func (k *kubectlClient) createPostgresSecret(ctx context.Context, namespace, password string) error {
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata": map[string]any{
			"name":      "ax-postgres",
			"namespace": namespace,
		},
		"data": map[string]string{
			"password": base64.StdEncoding.EncodeToString([]byte(password)),
		},
	}
	raw, err := yaml.Marshal(obj)
	if err != nil {
		return err
	}
	// Use `create` rather than `apply` so Kubernetes enforces create-only
	// semantics at the API server level and never overwrites an existing password.
	res, err := k.run(ctx, bytes.NewReader(raw), "create", "-f", "-")
	if err != nil {
		lowerErr := strings.ToLower(res.Stderr + " " + err.Error())
		if strings.Contains(lowerErr, "alreadyexists") || strings.Contains(lowerErr, "already exists") {
			return nil
		}
		return fmt.Errorf("creating secret/ax-postgres in namespace %q: %w", namespace, err)
	}
	return nil
}
