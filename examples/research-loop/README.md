# Research loop

An agent experiments autonomously across rounds to improve a bin-packing solver, and the loop keeps a change only when an independent check reports a better score.

It uses the same keep-or-discard loop structure as [karpathy/autoresearch](https://github.com/karpathy/autoresearch): modify the code, measure one number, keep or discard, and repeat. Instead of training an LLM on a GPU, this example runs on CPU so it works on a local cluster.

Unlike the [verifier example](../verifier/README.md), which stops once the tests pass, this loop has no pass-or-fail target: it keeps looking for a lower score until it runs out of rounds, logs every attempt, and can run multiple candidates in parallel.

## What it does

The problem is to pack items into as few bins as possible. Every item has a CPU size and a memory size, and a bin holds 1000 of each. Each instance is made by cutting full bins into three items each and then shrinking every item a little, so no group of items fills a bin exactly and there is no lookup trick that finds the answer. The score is the number of bins used divided by a lower bound that no packing can beat (the total size in the fuller dimension, divided by 1000 and rounded up). Lower is better. The best packing is usually a bin or so above the lower bound, so the score rarely gets to 1.0. The starting solver in [`solver.py`](solver.py) scores about 1.41, and a 20-line best-fit-decreasing solver scores about 1.12.

Each round goes like this:

1. A worker task puts the best solver so far into `solver.py` and runs the agent. The agent gets [`program.md`](program.md) and the log of what has been tried. It edits `solver.py` and can test it with `evaluate.py`.
2. `run.sh` copies `solver.py` out of the worker with `ax ssh` and deletes the worker.
3. A scoring task grades that `solver.py` and writes one line: `SCORE=<number>` or `INVALID reason=<why>`.
4. If the score is lower than the best so far, the new solver becomes the best. Otherwise it is dropped.

Every attempt is added to `results.tsv`, whether it was kept or not. The loop stops after `MAX_ROUNDS`, or earlier if a solver reaches the lower bound on every instance.

## Why the score can be trusted

The scoring task is separate from the worker in the ways that matter:

- It starts from its own clean copy of the Workspace, so it runs the original `evaluate.py`, not one a worker edited.
- It takes only `solver.py` from the worker, as a single file in `spec.config`.
- It uses instance seeds that are set when the task is created. No worker task is given them.
- It has no Gateway, so it cannot reach the network.
- It runs `solver.py` as a separate process and counts the bins itself, so a solver cannot report its own score.
- It runs two instances twice and rejects a solver whose answers differ. A solver that stops on a timer would score differently from run to run, and the loop would keep a change that was only luck.

This stops shortcuts an agent takes by accident or out of laziness. It is not a security boundary against a `solver.py` written to attack the scoring task, because that file runs inside the same sandbox as `evaluate.py`.

## Files

| File | Purpose |
|---|---|
| [`program.md`](program.md) | The instructions every worker gets. Edit this to change how the agent works. |
| [`solver.py`](solver.py) | The starting solver, and the only file the agent may change. |
| [`evaluate.py`](evaluate.py) | Builds instances, runs the solver, checks the packing, prints the score. Runs on your machine too. |
| [`workspace.yaml.tmpl`](workspace.yaml.tmpl) | The Workspace both kinds of task start from. `run.sh` puts `solver.py` and `evaluate.py` into it. |
| [`gateway.yaml`](gateway.yaml) | Lets worker tasks reach the Gemini API. Scoring tasks do not bind it. |
| [`task-worker.yaml.tmpl`](task-worker.yaml.tmpl) | The worker task. Its commands write the best solver so far and the agent's deadline, start the agent, and record the agent's exit code. |
| [`task-verifier.yaml.tmpl`](task-verifier.yaml.tmpl) | The scoring task. |
| [`run.sh`](run.sh) | Runs the rounds and decides what to keep. |
| [`example_test.go`](example_test.go) | Checks that the manifests still pass AX's validation and size limits. Runs with `go test ./...`. |

## Prerequisites

1. A running AX cluster (for example, `ax local start`) with an `ax` CLI in `$PATH` that supports `ax create` (newer than `v0.4.0`, or built from source with `make build-local-cluster` and `export PATH="$PWD/bin:$PATH"`).
2. A labeled `gemini-api` Secret in the `default` namespace, the same one [the Antigravity quickstart](../../docs/quickstart.md) uses:

   ```bash
   test -n "$GEMINI_API_KEY" && printf "%s" "$GEMINI_API_KEY" | kubectl create secret generic gemini-api -n default --from-file=api-key=/dev/stdin
   kubectl label secret gemini-api -n default ax.io/credential=true
   ```

You can try the scoring without a cluster:

```bash
python3 examples/research-loop/evaluate.py
```

## Run

```bash
./examples/research-loop/run.sh
```

This runs three rounds with one worker in each and typically takes around 30 minutes (up to about 45 minutes if every worker hits `TASK_TIMEOUT`). The script prints nothing while waiting for a worker to finish; pass `MAX_ROUNDS=1` for a shorter run. At the end it prints the log and the path of the best solver. Task names are fixed, so run one loop at a time on a cluster.

To try two ideas in each round, give the cluster a worker for each task that runs at the same time, then ask for two candidates:

```bash
kubectl -n ate-workers scale workerpool ax-workers --replicas=2
CANDIDATES=2 ./examples/research-loop/run.sh
```

The next `ax local start` or `make build-local-cluster` sets the cluster back to one worker.

Settings, all optional:

| Variable | Default | Meaning |
|---|---|---|
| `MAX_ROUNDS` | `3` | Rounds to run. The loop always stops. |
| `CANDIDATES` | `1` | Worker tasks in each round. They run at the same time. |
| `MODEL` | `gemini-4-hydrogen-low` | Model for the agent. Set it to empty to use the image's default. |
| `AX_CONTEXT` | current context | Kubeconfig context to use. |
| `OUT_DIR` | a new temporary directory | Where `results.tsv`, `best_solver.py`, every candidate, and every scoring log are saved. |
| `TASK_TIMEOUT` | `900` | Wall-clock seconds, measured on your machine, that a round's workers and then its scoring tasks get before the loop stops waiting for them. Each agent is asked to stop two thirds of the way in. |
| `HIDDEN_SEEDS` | `9001` to `9020` | Instance seeds for scoring. |

A run starts at most `MAX_ROUNDS` times `CANDIDATES` worker tasks, so that is the most agent runs it can pay for.

## Changing the files

`program.md` is read on every run, so edits to it take effect the next time you run the script.

`solver.py` and `evaluate.py` are copied into the Workspace when it is created, and a Workspace cannot be changed afterwards. After editing either one, delete it with `ax delete workspace research-loop` so the next run creates it again (if you forget, `run.sh` stops and prints that command).

## Clean up

`run.sh` deletes its tasks. It leaves the Workspace and the Gateway so the next run can reuse them. To remove them:

```bash
ax delete workspace research-loop
ax delete gateway research-loop
```

## Limits

`solver.py` can be at most 8192 bytes. It travels to the next worker in `spec.env` and to the scoring task in `spec.config`, which AX caps at 16 KiB, and the whole Task must stay under 31 KiB. For larger files, push the code to a Git branch and have the next task fetch it.

Each worker writes a deadline, two thirds of `TASK_TIMEOUT` from when it starts (10 minutes by default), to `/workspace/deadline.txt` using the sandbox's own clock, and the goal asks the agent to check `date -u` and stop by then. That leaves a 5-minute buffer before `TASK_TIMEOUT`, which is the hard limit. A worker still running at `TASK_TIMEOUT` is stopped, and the `solver.py` it has at that moment is checked and scored like any other, so its work is not thrown away. A worker whose agent exits with an error does not hold up the round: its exit code goes into the log, and its `solver.py` is scored too.
