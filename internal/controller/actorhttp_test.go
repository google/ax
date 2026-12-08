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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

// fakeRunner serves the runner's blocking setup push endpoint.
type fakeRunner struct {
	transientErrors int32  // how many pushes answer 503 first
	pushCode        int    // reply to the setup push after transientErrors; 0 means 200
	reason          string // body of a failed push
	pushes          atomic.Int32
	body            atomic.Value
	target          atomic.Value // ate-target-actor header of the setup push
}

func (f *fakeRunner) start(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+v1alpha1.RunnerSetupPath, func(w http.ResponseWriter, r *http.Request) {
		attempt := f.pushes.Add(1)
		b, _ := io.ReadAll(r.Body)
		f.body.Store(string(b))
		f.target.Store(r.Header.Get("ate-target-actor"))
		if attempt <= f.transientErrors {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.pushCode != 0 && f.pushCode != http.StatusOK {
			msg := f.reason
			if msg == "" {
				msg = "busy with other work"
			}
			http.Error(w, msg, f.pushCode)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newTestSetupRunner(routerURL string) *controller.HTTPSetupRunner {
	r := controller.NewHTTPSetupRunner(routerURL)
	r.PollInterval = 10 * time.Millisecond
	return r
}

func setupWorkspace() *v1alpha1.Workspace {
	return &v1alpha1.Workspace{
		Metadata: &v1alpha1.ObjectMeta{Atespace: "default", Name: "repo", Uid: "ws-uid"},
		Spec:     &v1alpha1.WorkspaceSpec{},
	}
}

func TestHTTPSetupRunner_PushesAndWaits(t *testing.T) {
	f := &fakeRunner{transientErrors: 2}
	runner := newTestSetupRunner(f.start(t))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.RunSetup(ctx, "default", "setup-1", setupWorkspace()); err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	if got := f.pushes.Load(); got != 3 {
		t.Errorf("pushes = %d, want 3", got)
	}
	if body, _ := f.body.Load().(string); !strings.Contains(body, "name: repo") {
		t.Errorf("pushed body %q does not carry the Workspace", body)
	}
	if got, _ := f.target.Load().(string); got != "default/setup-1" {
		t.Errorf("ate-target-actor = %q, want default/setup-1", got)
	}
}

func TestHTTPSetupRunner_SetupFailed(t *testing.T) {
	f := &fakeRunner{pushCode: http.StatusInternalServerError, reason: "git clone failed"}
	runner := newTestSetupRunner(f.start(t))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runner.RunSetup(ctx, "default", "setup-1", setupWorkspace())
	if err == nil || !strings.Contains(err.Error(), "git clone failed") {
		t.Fatalf("RunSetup error = %v, want the runner's reason", err)
	}
	if got := f.pushes.Load(); got != 1 {
		t.Errorf("pushes = %d, want 1 (a 500 setup failure is not retried)", got)
	}
}

func TestHTTPSetupRunner_RejectedPushIsNotRetried(t *testing.T) {
	f := &fakeRunner{pushCode: http.StatusConflict}
	runner := newTestSetupRunner(f.start(t))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runner.RunSetup(ctx, "default", "setup-1", setupWorkspace())
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("RunSetup error = %v, want the 409 rejection", err)
	}
	if got := f.pushes.Load(); got != 1 {
		t.Errorf("pushes = %d, want 1 (a 4xx is not retried)", got)
	}
}

func TestHTTPSetupRunner_NoRouter(t *testing.T) {
	start := time.Now()
	err := newTestSetupRunner("").RunSetup(context.Background(), "default", "setup-1", setupWorkspace())
	if err == nil || !strings.Contains(err.Error(), "router URL is not set") {
		t.Fatalf("RunSetup error = %v, want router URL is not set", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("RunSetup took %v; without a router URL it must fail at once", time.Since(start))
	}
}

func TestHTTPSetupRunner_RetriesInProgressConflictAfterTransientError(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+v1alpha1.RunnerSetupPath, func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusGatewayTimeout)
		case 2:
			http.Error(w, "push already in progress", http.StatusConflict)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	runner := newTestSetupRunner(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.RunSetup(ctx, "default", "setup-1", setupWorkspace()); err != nil {
		t.Fatalf("RunSetup = %v, want nil after retrying 409 in-progress following 504", err)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}
