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

package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

var portForwardRegex = regexp.MustCompile(`Forwarding from .*:(\d+)\s+->`)

// ErrKubectlNotFound is returned by InstalledKubectl when kubectl is neither
// on PATH nor in ~/.ax/bin.
var ErrKubectlNotFound = errors.New("kubectl not found on PATH or in ~/.ax/bin")

// ErrNoContext reports that no kubeconfig context is selected or configured.
var ErrNoContext = errors.New("no active kubeconfig context")

type TunnelInfo struct {
	Context   string    `json:"context"`
	Namespace string    `json:"namespace"`
	Service   string    `json:"service"`
	Port      int       `json:"port"`
	PID       int       `json:"pid"`
	CreatedAt time.Time `json:"created_at"`
}

type Options struct {
	ServerURL string
	Context   string
	Namespace string // default: ax-system
	Service   string // default: ax-server
	Target    string // e.g. "pod/name" or "svc/name" (overrides Service if set)
	Port      int    // remote port, default: 8080
	// FromEnv reads AX_SERVER (when Context is empty) and AX_SYSTEM_NAMESPACE
	// (when Namespace is empty).
	FromEnv bool
	// FallbackURL is returned when no kubeconfig context is configured; when
	// empty, EnsureServerURL returns ErrNoContext instead.
	FallbackURL string
	// Kubectl finds the kubectl binary when a tunnel has to be started. Nil
	// means InstalledKubectl.
	Kubectl KubectlResolver
}

func SanitizeContext(name string) string {
	var sb strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('_')
		}
	}
	s := sb.String()
	if s == "" {
		return "default"
	}
	return s
}

func TunnelDir() (string, error) {
	if dir := os.Getenv("AX_HOME"); dir != "" {
		p := filepath.Join(dir, "tunnels")
		return p, os.MkdirAll(p, 0755)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(home, ".ax", "tunnels")
	return p, os.MkdirAll(p, 0755)
}

// tunnelKey names the state and log files of the tunnel to namespace in a
// context, so that a context can have a tunnel to each AX installation in it.
// The default namespace keeps the name that every tunnel had before the
// namespace was part of it.
func tunnelKey(ctxName, namespace string) string {
	key := SanitizeContext(ctxName)
	if namespace != "" && namespace != v1alpha1.DefaultSystemNamespace {
		key += "." + SanitizeContext(namespace)
	}
	return key
}

func GetTunnel(ctxName, namespace string) (*TunnelInfo, error) {
	dir, err := TunnelDir()
	if err != nil {
		return nil, err
	}
	statePath := filepath.Join(dir, tunnelKey(ctxName, namespace)+".json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil, err
	}
	var info TunnelInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func SaveTunnel(info *TunnelInfo) error {
	dir, err := TunnelDir()
	if err != nil {
		return err
	}
	statePath := filepath.Join(dir, tunnelKey(info.Context, info.Namespace)+".json")
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath, data, 0644)
}

func StopTunnel(info *TunnelInfo) error {
	if info == nil {
		return nil
	}
	if info.PID > 0 {
		// Attempt to terminate process group and single process
		_ = syscall.Kill(-info.PID, syscall.SIGTERM)
		_ = syscall.Kill(info.PID, syscall.SIGTERM)
	}

	dir, err := TunnelDir()
	if err == nil {
		_ = os.Remove(filepath.Join(dir, tunnelKey(info.Context, info.Namespace)+".json"))
	}
	return nil
}

// StopTunnelByContext stops the context's tunnels, in every namespace.
func StopTunnelByContext(ctxName string) error {
	tunnels, err := ListTunnels()
	if err != nil {
		return err
	}
	err = os.ErrNotExist
	for _, info := range tunnels {
		if info.Context == ctxName {
			err = StopTunnel(info)
		}
	}
	return err
}

func ListTunnels() ([]*TunnelInfo, error) {
	dir, err := TunnelDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var results []*TunnelInfo
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var info TunnelInfo
		if err := json.Unmarshal(data, &info); err != nil {
			continue
		}
		results = append(results, &info)
	}
	return results, nil
}

func IsTunnelHealthy(port int) bool {
	if port <= 0 {
		return false
	}
	client := http.Client{Timeout: 400 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// stillWorks reports whether a recorded tunnel works. Other commands may be
// using it, and replacing it cuts them off. A busy machine can take longer than
// one health check allows, so only a refused connection fails at once.
func stillWorks(port int) bool {
	for range 5 {
		if IsTunnelHealthy(port) {
			return true
		}
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if errors.Is(err, syscall.ECONNREFUSED) {
			return false
		}
		if err == nil {
			_ = conn.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// lockTunnel waits for the lock on the file at path, which all processes share,
// and returns a function that releases it. The lock also ends with the process.
func lockTunnel(ctx context.Context, path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("opening tunnel lock: %w", err)
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("locking tunnel: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// killGroup kills a port-forward that leads its own process group, with the
// processes it started: kubectl on PATH may be a wrapper that runs the real one.
func killGroup(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// EnsureServerURL resolves the AX server URL.
// If ServerURL is set (or FromEnv is set, Context is empty, and AX_SERVER is
// set), it returns that. Otherwise, it resolves the Kubernetes context and
// establishes or reuses a background port-forward tunnel to svc/ax-server.
//
// Cancelling ctx stops the wait for a new tunnel and kills the port-forward
// that was being started. A tunnel that EnsureServerURL returned keeps running
// after ctx is cancelled, so that later calls can reuse it.
func EnsureServerURL(ctx context.Context, opts Options) (string, error) {
	if opts.ServerURL != "" {
		return opts.ServerURL, nil
	}
	if opts.FromEnv && opts.Context == "" {
		if env := os.Getenv("AX_SERVER"); env != "" {
			return env, nil
		}
	}

	ctxName, err := CurrentContext(opts.Context)
	if err != nil || ctxName == "" {
		if opts.FallbackURL != "" {
			return opts.FallbackURL, nil
		}
		return "", ErrNoContext
	}

	if opts.Namespace == "" {
		if opts.FromEnv {
			opts.Namespace = os.Getenv("AX_SYSTEM_NAMESPACE")
		}
		if opts.Namespace == "" {
			opts.Namespace = v1alpha1.DefaultSystemNamespace
		}
	}
	if opts.Service == "" {
		opts.Service = "ax-server"
	}
	if opts.Port == 0 {
		opts.Port = 8080
	}

	dir, err := TunnelDir()
	if err != nil {
		return "", fmt.Errorf("creating tunnel directory: %w", err)
	}
	key := tunnelKey(ctxName, opts.Namespace)

	// One caller at a time looks for a tunnel and starts it when there is none.
	// Otherwise callers that start together would each start a port-forward, and
	// all but the one recorded last would keep running unknown to everyone.
	unlock, err := lockTunnel(ctx, filepath.Join(dir, key+".lock"))
	if err != nil {
		return "", err
	}
	defer unlock()

	// Check for existing active tunnel
	if existing, err := GetTunnel(ctxName, opts.Namespace); err == nil && existing != nil {
		// Empty Namespace/Service means the tunnel was recorded before these fields
		// existed; treat it as matching for backward compatibility.
		sameTarget := (existing.Namespace == "" || existing.Namespace == opts.Namespace) &&
			(existing.Service == "" || existing.Service == opts.Service)
		if sameTarget && stillWorks(existing.Port) {
			return fmt.Sprintf("http://127.0.0.1:%d", existing.Port), nil
		}
		// Existing tunnel is unhealthy or stale, clean it up
		_ = StopTunnel(existing)
	}

	// Start new background port-forward for this context
	logPath := filepath.Join(dir, key+".log")

	var kArgs []string
	if ctxName != "" {
		kArgs = append(kArgs, "--context", ctxName)
	}
	targetRes := fmt.Sprintf("svc/%s", opts.Service)
	if opts.Target != "" {
		targetRes = opts.Target
	}
	kArgs = append(kArgs, "port-forward", "-n", opts.Namespace, targetRes, fmt.Sprintf(":%d", opts.Port))

	kubectlBin, err := resolveKubectl(ctx, opts.Kubectl)
	if err != nil {
		return "", err
	}

	var (
		cmd       *exec.Cmd
		localPort int
		lastErr   error
	)
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			return "", fmt.Errorf("opening tunnel log: %w", err)
		}

		cmd = exec.Command(kubectlBin, kArgs...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdout = logFile
		cmd.Stderr = logFile

		startErr := cmd.Start()
		_ = logFile.Close()
		if startErr != nil {
			return "", fmt.Errorf("spawning kubectl port-forward for context %q: %w", ctxName, startErr)
		}

		exited := make(chan struct{})
		go func(c *exec.Cmd) {
			_ = c.Wait()
			close(exited)
		}(cmd)

		localPort = 0
		earlyExit := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)

			logData, _ := os.ReadFile(logPath)
			if match := portForwardRegex.FindStringSubmatch(string(logData)); len(match) > 1 {
				if p, err := strconv.Atoi(match[1]); err == nil && p > 0 {
					localPort = p
					break
				}
			}

			select {
			case <-exited:
				logData, _ = os.ReadFile(logPath)
				lastErr = fmt.Errorf("kubectl port-forward exited for context %q: %s", ctxName, strings.TrimSpace(string(logData)))
				earlyExit = true
			default:
			}
			if earlyExit {
				break
			}
		}

		if err := ctx.Err(); err != nil {
			killGroup(cmd)
			<-exited
			return "", err
		}

		if localPort == 0 && !earlyExit {
			killGroup(cmd)
			<-exited
			logData, _ := os.ReadFile(logPath)
			lastErr = fmt.Errorf("timeout waiting for kubectl port-forward on context %q: %s", ctxName, strings.TrimSpace(string(logData)))
		}

		if localPort > 0 {
			healthy := false
			healthDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(healthDeadline) && ctx.Err() == nil {
				if IsTunnelHealthy(localPort) {
					healthy = true
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if healthy {
				lastErr = nil
				break
			}
			killGroup(cmd)
			<-exited
			lastErr = fmt.Errorf("tunnel started on port %d but health check failed for context %q", localPort, ctxName)
		}

		if lastErr != nil && !isTransientPortForwardErr(lastErr.Error()) {
			return "", lastErr
		}
	}
	if lastErr != nil {
		return "", lastErr
	}

	info := &TunnelInfo{
		Context:   ctxName,
		Namespace: opts.Namespace,
		Service:   opts.Service,
		Port:      localPort,
		PID:       cmd.Process.Pid,
		CreatedAt: time.Now(),
	}
	_ = SaveTunnel(info)

	return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
}

func isTransientPortForwardErr(msg string) bool {
	lower := strings.ToLower(msg)
	for _, sub := range []string{
		"pod not found",
		"unable to upgrade connection",
		"pod is not running",
		"container not running",
		"connection refused",
		"no endpoints available",
		"health check failed",
	} {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// PortForward starts an ephemeral port-forward to a Kubernetes resource (e.g. pod/name or svc/name)
// and returns the local assigned port and a cleanup function. A nil kubectl
// means InstalledKubectl.
func PortForward(ctx context.Context, kubectl KubectlResolver, kubeContext, namespace, targetResource string, remotePort int) (int, func(), error) {
	ctxName, err := CurrentContext(kubeContext)
	if err != nil {
		ctxName = ""
	}

	var kArgs []string
	if ctxName != "" {
		kArgs = append(kArgs, "--context", ctxName)
	}
	if namespace != "" {
		kArgs = append(kArgs, "-n", namespace)
	}
	kArgs = append(kArgs, "port-forward", targetResource, fmt.Sprintf(":%d", remotePort))

	kubectlBin, err := resolveKubectl(ctx, kubectl)
	if err != nil {
		return 0, nil, err
	}
	cmd := exec.CommandContext(ctx, kubectlBin, kArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, nil, fmt.Errorf("creating pipe: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return 0, nil, fmt.Errorf("spawning kubectl port-forward for %s: %w", targetResource, err)
	}
	// Close the parent's write end so pr.Read observes EOF as soon as kubectl exits.
	_ = pw.Close()

	portChan := make(chan int, 1)
	errChan := make(chan error, 1)

	go func() {
		buf := make([]byte, 1024)
		var output strings.Builder
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				output.Write(buf[:n])
				if match := portForwardRegex.FindStringSubmatch(output.String()); len(match) > 1 {
					p, convErr := strconv.Atoi(match[1])
					if convErr == nil && p > 0 {
						portChan <- p
					}
				}
			}
			if err != nil {
				select {
				case errChan <- fmt.Errorf("kubectl port-forward exited: %s", strings.TrimSpace(output.String())):
				default:
				}
				return
			}
		}
	}()

	cleanup := func() {
		_ = pr.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			_ = cmd.Process.Kill()
		}
	}

	select {
	case p := <-portChan:
		return p, cleanup, nil
	case err := <-errChan:
		cleanup()
		return 0, nil, err
	case <-time.After(8 * time.Second):
		cleanup()
		return 0, nil, fmt.Errorf("timed out waiting for port-forward to %s", targetResource)
	case <-ctx.Done():
		cleanup()
		return 0, nil, ctx.Err()
	}
}
