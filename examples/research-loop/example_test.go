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

// Package researchloop checks the manifests of the research loop example. The
// tests fill in the templates the way run.sh does and put the result through
// the same decoding and validation as `ax create`, so an API change that
// breaks the example fails here rather than in a live run.
package researchloop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"go.yaml.in/yaml/v4"
)

// maxSolverBytes reads MAX_SOLVER_BYTES from run.sh and checks that
// evaluate.py enforces the same limit.
func maxSolverBytes(t *testing.T) int {
	t.Helper()
	find := func(file, pattern string) int {
		m := regexp.MustCompile(pattern).FindSubmatch(readFile(t, file))
		if m == nil {
			t.Fatalf("%s: no match for %q", file, pattern)
		}
		n, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := find("run.sh", `(?m)^MAX_SOLVER_BYTES=(\d+)$`)
	if e := find("evaluate.py", `(?m)^MAX_SOLVER_BYTES = (\d+)$`); e != n {
		t.Fatalf("MAX_SOLVER_BYTES is %d in run.sh but %d in evaluate.py", n, e)
	}
	return n
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// quote returns s as a JSON string, which is also a YAML scalar, as the
// KEY:json form of run.sh's render does.
func quote(t *testing.T, s string) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

var placeholder = regexp.MustCompile(`\{\{(\w+)\}\}`)

// render fills in a template like run.sh's render and fails if a placeholder
// has no value.
func render(t *testing.T, name string, values map[string]string) []byte {
	t.Helper()
	text := placeholder.ReplaceAllStringFunc(string(readFile(t, name)), func(m string) string {
		key := placeholder.FindStringSubmatch(m)[1]
		v, ok := values[key]
		if !ok {
			t.Errorf("%s: no value for {{%s}}", name, key)
		}
		return v
	})
	return []byte(text)
}

func decode(t *testing.T, name string, data []byte, out any) {
	t.Helper()
	if err := yaml.Unmarshal(data, out); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, data)
	}
}

// solverB64 returns the base64 of a solver of n bytes, as run.sh passes it.
func solverB64(n int) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("#"), n))
}

func TestGateway(t *testing.T) {
	var gw v1alpha1.Gateway
	decode(t, "gateway.yaml", readFile(t, "gateway.yaml"), &gw)
	if errs := apivalidation.ValidateCreateGatewayRequest(context.Background(), &v1alpha1.CreateGatewayRequest{Gateway: &gw}); len(errs) > 0 {
		t.Fatal(errs.ToAggregate())
	}
}

func TestWorkspace(t *testing.T) {
	data := render(t, "workspace.yaml.tmpl", map[string]string{
		"SOLVER_JSON":   quote(t, string(readFile(t, "solver.py"))),
		"EVALUATE_JSON": quote(t, string(readFile(t, "evaluate.py"))),
	})
	var ws v1alpha1.Workspace
	decode(t, "workspace.yaml.tmpl", data, &ws)
	if errs := apivalidation.ValidateCreateWorkspaceRequest(context.Background(), &v1alpha1.CreateWorkspaceRequest{Workspace: &ws}); len(errs) > 0 {
		t.Fatal(errs.ToAggregate())
	}
	if got := len(ws.GetSpec().GetSetup().GetFiles()); got != 2 {
		t.Fatalf("workspace has %d setup files, want solver.py and evaluate.py", got)
	}
}

// worstGoal is the longest goal run.sh writes: program.md, the attempt
// section, and the last 30 rows of results.tsv with long notes.
func worstGoal(t *testing.T) string {
	var b strings.Builder
	b.Write(readFile(t, "program.md"))
	b.WriteString("\n## This attempt\n\nThe score to beat is 1.0000, measured on the unseen instances.\n")
	b.WriteString("The best solver so far is 8192 of the 8192 bytes allowed.\n")
	b.WriteString("Your deadline is the UTC time (HH:MM) in `/workspace/deadline.txt`. Check the time with `date -u`, and write `summary.txt` and stop by then. If time runs out, the `solver.py` you have at that moment is scored.\n")
	b.WriteString("\nWhat has been tried (tab-separated; a lower score is better):\n\n```\nround\tcandidate\tscore\tstatus\tnote\n")
	for i := range 30 {
		note := "worker_timeout; agent_exit=137; solver_not_copied; 1.41 → 1.12 🚀 " + strings.Repeat("x", 102)
		fmt.Fprintf(&b, "%d\tc%d\tINVALID\tdiscard\t%s\n", i+1, i%9+1, note)
	}
	b.WriteString("```\n\nOther attempts run alongside this one. Your direction: " + strings.Repeat("y", 100) + ".\n")
	return b.String()
}

func TestWorkerTask(t *testing.T) {
	model := "  config:\n    model: " + quote(t, "gemini-4-hydrogen-low") + "\n"
	for _, tc := range []struct {
		name, config, solver string
	}{
		{"first round, image's model", "", ""},
		{"largest solver and goal", model, solverB64(maxSolverBytes(t))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := render(t, "task-worker.yaml.tmpl", map[string]string{
				"NAME":           "research-loop-r99-c9",
				"GOAL_JSON":      quote(t, worstGoal(t)),
				"CONFIG_BLOCK":   tc.config,
				"SOLVER_B64":     tc.solver,
				"BUDGET_SECONDS": "600",
			})
			var task v1alpha1.Task
			decode(t, "task-worker.yaml.tmpl", data, &task)
			if errs := apivalidation.ValidateCreateTaskRequest(context.Background(), &v1alpha1.CreateTaskRequest{Task: &task}); len(errs) > 0 {
				t.Fatal(errs.ToAggregate())
			}
			spec := task.GetSpec()
			if spec.GetGateway().GetName() == "" || len(spec.GetCommands()) == 0 || !spec.GetDebug() {
				t.Fatalf("worker needs a gateway, commands, and debug: %v", spec)
			}
			// The commands read these to write solver.py and deadline.txt.
			env := map[string]string{}
			for _, e := range spec.GetEnv() {
				env[e.GetName()] = e.GetValue()
			}
			if env["BEST_SOLVER_B64"] != tc.solver || env["BUDGET_SECONDS"] != "600" {
				t.Fatalf("worker env does not carry the best solver and the budget: %v", env)
			}
		})
	}
}

func TestScoringTask(t *testing.T) {
	for _, tc := range []struct {
		name, solver string
	}{
		{"starting solver", ""},
		{"largest solver", solverB64(maxSolverBytes(t))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := render(t, "task-verifier.yaml.tmpl", map[string]string{
				"NAME":       "research-loop-r99-c9-score",
				"SOLVER_B64": tc.solver,
				"SEEDS":      "9001,9002,9003,9004,9005,9006,9007,9008,9009,9010,9011,9012,9013,9014,9015,9016,9017,9018,9019,9020",
			})
			var task v1alpha1.Task
			decode(t, "task-verifier.yaml.tmpl", data, &task)
			if errs := apivalidation.ValidateCreateTaskRequest(context.Background(), &v1alpha1.CreateTaskRequest{Task: &task}); len(errs) > 0 {
				t.Fatal(errs.ToAggregate())
			}
			// The score can be trusted only if the scoring task cannot reach
			// the network.
			if task.GetSpec().GetGateway() != nil {
				t.Fatal("scoring task must not bind a Gateway")
			}
			if got := task.GetSpec().GetConfig().GetFields()["solverB64"].GetStringValue(); got != tc.solver {
				t.Fatalf("spec.config.solverB64 has %d characters, want %d", len(got), len(tc.solver))
			}
		})
	}
}

func shellFunc(t *testing.T, script, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(name) + `\(\) \{.*?\n\}`)
	fn := re.FindString(script)
	if fn == "" {
		t.Fatalf("run.sh: function %s not found", name)
	}
	return fn
}

// TestRunShNonASCIISummary runs run.sh's own first_line_summary and render
// functions on non-ASCII and malformed inputs and checks that the resulting
// worker manifest still decodes and validates.
func TestRunShNonASCIISummary(t *testing.T) {
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available in PATH", tool)
		}
	}
	script := string(readFile(t, "run.sh"))
	funcs := shellFunc(t, script, "first_line_summary") + "\n" + shellFunc(t, script, "render")

	t.Run("summary pipeline", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			input       []byte
			wantSummary string
		}{
			{
				name:        "emoji and second line",
				input:       []byte("best-fit decreasing 🚀\tfast\nsecond line\n"),
				wantSummary: "best-fit decreasing 🚀 fast",
			},
			{
				name:        "multibyte character straddling byte 120",
				input:       []byte(strings.Repeat("x", 118) + "→ and more\n"),
				wantSummary: strings.Repeat("x", 118),
			},
			{
				name:        "multibyte character ending at byte 120",
				input:       []byte(strings.Repeat("x", 117) + "→ and more\n"),
				wantSummary: strings.Repeat("x", 117) + "→",
			},
			{
				name:        "invalid utf-8 bytes",
				input:       []byte("bad \xff\xfe bytes\n"),
				wantSummary: "bad \ufffd\ufffd bytes",
			},
			{
				name:        "empty and blank",
				input:       []byte("\n"),
				wantSummary: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				outYAML := filepath.Join(tmp, "worker.yaml")
				cmd := exec.Command("bash", "-euo", "pipefail", "-c", funcs+`
summary="$(first_line_summary)"
printf '1\tc1\t1.1000\tkeep\t%s\n' "$summary" > "$1"
render task-worker.yaml.tmpl "$2" NAME=research-loop-r2-c1 "GOAL_JSON:json=$1" CONFIG_BLOCK= SOLVER_B64= BUDGET_SECONDS=600
`, "_", filepath.Join(tmp, "goal.md"), outYAML)
				cmd.Stdin = bytes.NewReader(tc.input)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("run.sh helpers failed: %v\n%s", err, out)
				}
				var task v1alpha1.Task
				decode(t, outYAML, readFile(t, outYAML), &task)
				if errs := apivalidation.ValidateCreateTaskRequest(context.Background(), &v1alpha1.CreateTaskRequest{Task: &task}); len(errs) > 0 {
					t.Fatal(errs.ToAggregate())
				}
				want := "1\tc1\t1.1000\tkeep\t" + tc.wantSummary + "\n"
				if got := task.GetSpec().GetGoal().GetText(); got != want {
					t.Fatalf("goal = %q, want %q", got, want)
				}
			})
		}
	})

	t.Run("render tolerates invalid utf-8 directly", func(t *testing.T) {
		tmp := t.TempDir()
		goalFile := filepath.Join(tmp, "goal.md")
		outYAML := filepath.Join(tmp, "worker.yaml")
		if err := os.WriteFile(goalFile, []byte("summary: \xff\xfe 🚀\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", funcs+`
render task-worker.yaml.tmpl "$2" NAME=research-loop-r2-c1 "GOAL_JSON:json=$1" CONFIG_BLOCK= SOLVER_B64= BUDGET_SECONDS=600
`, "_", goalFile, outYAML)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("render failed: %v\n%s", err, out)
		}
		var task v1alpha1.Task
		decode(t, outYAML, readFile(t, outYAML), &task)
		if errs := apivalidation.ValidateCreateTaskRequest(context.Background(), &v1alpha1.CreateTaskRequest{Task: &task}); len(errs) > 0 {
			t.Fatal(errs.ToAggregate())
		}
		if goal := task.GetSpec().GetGoal().GetText(); !strings.Contains(goal, "\ufffd\ufffd 🚀") {
			t.Fatalf("goal %q missing expected replacement and emoji", goal)
		}
	})
}
