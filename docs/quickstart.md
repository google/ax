# Quickstart: run an Antigravity coding agent on AX


This quickstart runs an Antigravity coding agent on AX, an open source layer for running agents on Kubernetes, on your own machine. The agent fixes a failing test in an isolated sandbox. A Gateway adds the Gemini API key to the agent's requests outside the sandbox, so the key stays out of the sandbox environment. A second task then prints what a sandbox can see, so you can check that yourself.

It takes about 5 to 10 minutes of commands on a 4 CPU Linux machine in testing, most of it while `ax local start` builds a local cluster.

> [!WARNING]
> AX v0.4 is a developer preview with no service level agreements. APIs and commands can change before v1.0.

## Before you begin

You need:

- A Linux or macOS machine with about 4 CPUs and 8 GB of free memory for the local cluster.
- A rootful container engine running Linux kernel 6.8 or newer (Docker Engine on Linux, or Docker Desktop, OrbStack, or Colima on macOS). See [Local Installer](local_installer.md) for the requirements `ax local start` checks.
- A Gemini API key from [Google AI Studio](https://aistudio.google.com/apikey), in a project on the paid tier. In our tests, agy's default model was Gemini 3.1 Pro, which has no free tier. Create a key for this quickstart, so you can revoke it at the end.

This quickstart was tested in December 2026 on AX `v0.4.0` with Ubuntu 24.04 (4 CPUs, 16 GB of memory) and Docker Engine. The macOS engines are not yet tested with it.

Check that a container can reach the internet, because the local cluster pulls its images from inside containers:

```bash
docker run --rm alpine:3.22 wget -q --spider https://github.com && echo "container network: OK"
```

If the check fails, fix the proxy or firewall that blocks container traffic before you continue. Otherwise `ax local start` fails later with image pull timeouts.

## 1. Install the `ax` CLI and start AX locally

Install the latest `ax` CLI, which writes only to `~/.ax/bin`. This page was tested with `v0.4.0`:

```bash
curl -fsSL https://github.com/google/ax/releases/latest/download/install.sh | sh
export PATH="$HOME/.ax/bin:$PATH"
ax version
```

> [!NOTE]
> On `v0.4.0`, use `ax apply` where this page says `ax create`.

Then start AX on a local kind (Kubernetes in Docker) cluster:

```bash
ax local start
ax local status
```

`ax local start` creates the cluster and installs two parts of the release: Agent Substrate, the open source runtime that runs each sandbox, and the AX server. The Antigravity image does not include the AX runner, the process that runs a task inside its sandbox, so the AX server mounts it into each task from the runner volume image of the release. `ax local start` also switches your Kubernetes context to `ax-local`. In testing, it took about 3 minutes and downloaded its own `kind` and `kubectl` into `~/.ax/bin`. The `ax local status` output ends like this:

```text
Cluster:       ax-local (kind)
State:         Running
Kube Context:  ax-local
Substrate:     ate-api-server (1/1 available)
AX Server:     ax-server (1/1 available in ax-system)
```

## 2. Store the Gemini API key in the cluster

With the cluster running, store the Gemini API key in a Kubernetes Secret instead of passing it into the agent's sandbox. First read the key into a shell variable without printing it. Paste the key at the prompt and press Enter:

```bash
printf "Gemini API key: "; read -rs GEMINI_API_KEY; echo
```

Then create and label the Secret, and clear the variable:

```bash
test -n "$GEMINI_API_KEY" && printf "%s" "$GEMINI_API_KEY" | kubectl --context ax-local create secret generic gemini-api -n default --from-file=api-key=/dev/stdin
kubectl --context ax-local label secret gemini-api -n default ax.io/credential=true
unset GEMINI_API_KEY
```

Piping the key through standard input keeps it out of your shell history and the process list. The `test -n` check stops an empty key from creating an empty Secret, and `--context ax-local` keeps the Secret on the local cluster. The label is required, because the credential policy that `ax local start` writes lets tasks use only Secrets with the label `ax.io/credential` set to `true`.

## 3. Create the Workspace

With the key stored, give the agent something to work on. A Workspace declares the files a task starts from. AX runs the setup once, keeps a snapshot, and gives each task that uses the Workspace its own copy. This one holds a small Python project with a bug: `word_count` splits on single spaces, so a tab or a double space breaks the count.

Save this as `workspace.yaml`:

```yaml
apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: wordcount
  atespace: default
spec:
  # Same profile as the tasks, so they start from the prepared snapshot.
  profile:
    image: "ghcr.io/agentexecutor/agy-cli@sha256:17abf19c99b012a2e991338b574115f5d7624909117bac6636f72144adfe0928"
    resources:
      limits:
        cpu: "2"
        memory: "4Gi"
  setup:
    files:
      - path: "wordcount.py"
        content: |
          def word_count(text):
              """Return the number of words in text."""
              return len(text.split(" "))
      - path: "test_wordcount.py"
        content: |
          import unittest

          from wordcount import word_count


          class WordCountTest(unittest.TestCase):

              def test_single_spaces(self):
                  self.assertEqual(word_count("the quick brown fox"), 4)

              def test_any_whitespace(self):
                  self.assertEqual(word_count("  the quick\tbrown\n\nfox  "), 4)


          if __name__ == "__main__":
              unittest.main()
      - path: "AGENTS.md"
        content: |
          # Rules for agents

          - Do not change the tests. Fix the code they test.
          - Run the tests with `python3 -m unittest -v`.
          - Use only the Python standard library. The sandbox cannot install packages.
      - path: ".gitignore"
        content: |
          .ax/
          __pycache__/
    # Commit and tag the starting point, so the agent's change shows as a diff
    # even if the agent commits it.
    commands:
      - "git init -q -b main"
      - "git add -A"
      - "git -c user.name=ax -c user.email=ax@example.com commit -q -m 'Starting point'"
      - "git tag start"
```

In the manifest, `atespace` is the AX equivalent of a Kubernetes namespace (this quickstart uses `default`). Create the Workspace and check its status:

```bash
ax create -f workspace.yaml
ax describe workspace wordcount
```

`ax create` waits for the setup and the snapshot to finish (a few seconds in testing). In the `ax describe` output, the conditions show `SetupComplete True` and `SnapshotReady True`.

## 4. Create the Gateway

The Workspace holds the code, and next the agent needs to reach the Gemini API. A Gateway lists the hosts a task's sandbox may reach, and connections to other hosts are refused. It can also change a request on the way out, which is how the key reaches the Gemini API. The image includes `agy` (the Antigravity CLI), so the Gemini API is the only host this agent needs.

Save this as `gateway.yaml`:

```yaml
apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: gemini
  atespace: default
spec:
  egress:
    # The Gemini API. The sandbox sends a placeholder key, and the Gateway
    # replaces the header with the real key from the Secret gemini-api.
    - https:
        hostnames: ["generativelanguage.googleapis.com"]
        effects:
          replaceHeaders:
            - header: x-goog-api-key
              # ate-secret://k8s.io/default/<namespace>/<secret>/<key>
              credentialUri: "ate-secret://k8s.io/default/default/gemini-api/api-key"
```

Create the Gateway:

```bash
ax create -f gateway.yaml
```

Note one limit of this Gateway before you run an agent with it: the Gateway attaches the key to every request the sandbox sends to the Gemini API host, on any path. The key stays out of the sandbox environment, but code in the sandbox can still use the key for any Gemini API call and spend its quota. Use a key from a project you created for this quickstart.

## 5. Run the coding agent

A Task puts the image, the Workspace, the Gateway, and a goal together into one unit of agent work. Save this as `task-agent.yaml`:

```yaml
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: fix-test
  atespace: default
spec:
  profile:
    image: "ghcr.io/agentexecutor/agy-cli@sha256:17abf19c99b012a2e991338b574115f5d7624909117bac6636f72144adfe0928"
    resources:
      limits:
        cpu: "2"
        memory: "4Gi"
  workspace:
    name: wordcount
  gateway:
    name: gemini
  goal:
    text: "The test suite in this repository has a failing test. Make it pass without changing the tests, then reply with what you changed."
  env:
    - name: GEMINI_API_KEY
      value: placeholder # the Gateway puts the real key on the request
  remoteAccess:
    enabled: true # local development only: lets `ax ssh` read the result files below
  # AX does not record how a command ends, so the tests write the result:
  # .ax/report.txt, then the exit status to .ax/result. A resume reprints it.
  commands:
    - bash
    - -c
    - |
      ax_dir=/workspace/.ax
      if [ -f "$ax_dir/result" ]; then
        cat "$ax_dir/report.txt"
        exit "$(cat "$ax_dir/result")"
      fi
      /usr/local/bin/ax-launcher 2> /tmp/agent.log
      agent=$?
      {
        echo "== agent exit code: $agent"
        [ "$agent" -eq 0 ] || tail -n 20 /tmp/agent.log
        echo "== git diff --stat"
        git diff --stat start
        echo "== sha256sum test_wordcount.py"
        sha256sum test_wordcount.py
        echo "== python3 -m unittest -v"
        python3 -m unittest -v 2>&1
        tests=$?
      } > "$ax_dir/report.txt"
      { echo; cat "$ax_dir/report.txt"; } >> "$AX_OUTPUT_FILE"
      cat "$ax_dir/report.txt"
      echo "$tests" > "$ax_dir/result.tmp"
      mv "$ax_dir/result.tmp" "$ax_dir/result"
      exit "$tests"
```

AX runs the task's commands but does not record how they ended, so the task records its own result. The commands run the tests after the agent and save two files: the report in `/workspace/.ax/report.txt`, and the exit status of the tests in `/workspace/.ax/result`. The result comes from the tests, not from the agent's reply.

`remoteAccess.enabled: true` lets you read those files with `ax ssh`. It also serves process execution and file access inside the sandbox, so use it only for local development like this quickstart. In production, have the task report its result through its own API, for example to your CI system, and leave `remoteAccess` off.

`GEMINI_API_KEY` holds only the word `placeholder`, and the Gateway swaps it for the real key. The Gateway replaces the header only when a request has one, which is why the task sends a placeholder. The task sets no model, so `agy` uses its default model.

New tasks start suspended, so create the task and then resume it:

```bash
ax create -f task-agent.yaml
ax resume task fix-test
ax get tasks
```

`ax get tasks` prints a row like this:

```text
NAME       ATESPACE   STATE     ACTOR      AGE
fix-test   default    Running   fix-test   23s
```

The `ACTOR` column names the sandbox that runs the task, and the state is the state of that sandbox. It stays `Running` after the commands exit, so the state does not tell you whether the agent finished. The result file does: in testing, it appeared 30 to 50 seconds after `ax resume`.

## 6. Read what the agent did

Read the result and the report from the task's sandbox. If `ax ssh` says that the file does not exist, the commands are still running: wait a few seconds and try again.

```bash
ax ssh fix-test -- cat /workspace/.ax/result
ax ssh fix-test -- cat /workspace/.ax/report.txt
```

The result is `0`, and the report holds the diff, the hash of the test file, and the test run:

```text
0
== agent exit code: 0
== git diff --stat
 wordcount.py | 2 +-
 1 file changed, 1 insertion(+), 1 deletion(-)
== sha256sum test_wordcount.py
a6a0a19fbcfcdebd2186a5de99fe8f63d43d1f4d097c367990465bd8ffeedeb4  test_wordcount.py
== python3 -m unittest -v
test_any_whitespace (test_wordcount.WordCountTest.test_any_whitespace) ... ok
test_single_spaces (test_wordcount.WordCountTest.test_single_spaces) ... ok

----------------------------------------------------------------------
Ran 2 tests in 0.001s

OK
```

The agent changed one line in `wordcount.py`, and both tests pass. The agent's own answer is in `/workspace/.ax/output`, followed by the same report. Its wording varies between runs. Note the hash of the test file: the next step prints the hash of an untouched copy.

Resuming a finished task starts its commands again. This task's commands find the result file, print the saved report, and exit without running the agent a second time. To run the agent again, create a new task.

## 7. Check what a sandbox can see

To check what a sandbox can see and reach, create a second task named `probe`. It runs no agent. It uses the same Workspace and the same Gateway, and prints what its sandbox can see. Save it as `task-probe.yaml`:

```yaml
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: probe
  atespace: default
spec:
  profile:
    image: "ghcr.io/agentexecutor/agy-cli@sha256:17abf19c99b012a2e991338b574115f5d7624909117bac6636f72144adfe0928"
    resources:
      limits:
        cpu: "2"
        memory: "4Gi"
  workspace:
    name: wordcount
  gateway:
    name: gemini
  env:
    - name: GEMINI_API_KEY
      value: placeholder
  remoteAccess:
    enabled: true # local development only: lets `ax ssh` read the output
  # The output is written in full to $AX_OUTPUT_FILE (/workspace/.ax/output),
  # then the probe-done marker, so a reader knows the output is complete.
  commands:
    - bash
    - -c
    - |
      {
        echo "== GEMINI_API_KEY in this sandbox: $GEMINI_API_KEY"
        echo "== python3 -m unittest (this copy of the workspace)"
        python3 -m unittest 2>&1 | tail -n 3
        echo "== sha256sum test_wordcount.py"
        sha256sum test_wordcount.py
        echo "== Gemini API call with the placeholder key"
        curl -sS -m 30 -o /tmp/reply.json -w "HTTP %{http_code}\n" \
          -H "x-goog-api-key: $GEMINI_API_KEY" -H "Content-Type: application/json" \
          -d '{"contents":[{"parts":[{"text":"Reply with one word: pong"}]}]}' \
          https://generativelanguage.googleapis.com/v1beta/models/gemini-flash-latest:generateContent \
          2>&1 | tee /tmp/status
        grep -q "HTTP 200" /tmp/status || { cat /tmp/reply.json 2>/dev/null; echo; }
        echo "== A host the Gateway does not list"
        curl -sS -m 10 -o /dev/null -w "HTTP %{http_code}\n" https://example.com 2>&1
      } > "$AX_OUTPUT_FILE.tmp"
      mv "$AX_OUTPUT_FILE.tmp" "$AX_OUTPUT_FILE"
      cat "$AX_OUTPUT_FILE"
      touch /workspace/.ax/probe-done
```

Create and resume the probe task:

```bash
ax create -f task-probe.yaml
ax resume task probe
```

Wait for the `probe-done` marker (it appeared after 4 seconds in testing), then read the output:

```bash
until ax ssh probe -- test -f /workspace/.ax/probe-done; do sleep 2; done
ax ssh probe -- cat /workspace/.ax/output
```

```text
== GEMINI_API_KEY in this sandbox: placeholder
== python3 -m unittest (this copy of the workspace)
Ran 2 tests in 0.002s

FAILED (failures=1)
== sha256sum test_wordcount.py
a6a0a19fbcfcdebd2186a5de99fe8f63d43d1f4d097c367990465bd8ffeedeb4  test_wordcount.py
== Gemini API call with the placeholder key
HTTP 200
== A host the Gateway does not list
curl: (6) Could not resolve host: example.com
HTTP 000
```

The output shows four things:

1. `GEMINI_API_KEY` inside the sandbox holds `placeholder`, not your key.
2. The test still fails here, because this task has its own copy of the Workspace. The hash matches the one in step 6, so the agent did not change the test file.
3. The Gemini call with the placeholder returns `HTTP 200`, because the Gateway added the real key on the way out.
4. The request to `example.com`, which the Gateway does not list, fails to resolve.

## 8. Clean up

Delete the tasks, the Workspace, the Gateway, the Secret, and the local cluster:

```bash
ax delete task fix-test
ax delete task probe
ax delete workspace wordcount
ax delete gateway gemini
kubectl --context ax-local delete secret gemini-api -n default
ax local delete
```

Then revoke the API key in Google AI Studio if you created it for this quickstart.

## What's next

- Move the same task to a remote cluster with `ax promote`: see [Local Installer](local_installer.md). `ax install` needs a cluster admin on that cluster. Create the labeled Secret there first, because `ax promote` does not copy Secrets. The task keeps `remoteAccess.enabled: true`, so use a cluster that only you can reach. Give its workers more memory than the task: the [example WorkerPool](../examples/workerpool.yaml), with 2 CPU and 6 GiB per worker, runs these tasks.

- Give the agent your own code: replace `setup.files` in the Workspace with a `setup.git` entry, as [Manifests](manifests.md) shows.
- Read how the Antigravity image works, which `config` keys it takes, or build your own, in [agentexecutor/images](https://github.com/agentexecutor/images/tree/main/agy-cli).
- File bugs and questions in [google/ax issues](https://github.com/google/ax/issues).
