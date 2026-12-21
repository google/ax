#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Scores solver.py on two-dimensional bin-packing instances.

Each item has a CPU size and a memory size, and each bin holds 1000 of each.
An instance is built from N full bins: every bin is cut into three items, every
item is shrunk by up to 5% in each dimension, and the items are shuffled. So
the instance fits in N bins, but no group of items fills a bin exactly.

The score is bins used divided by a lower bound, averaged over the instances.
The lower bound is the total size in the fuller dimension divided by 1000,
rounded up; no packing can use fewer bins. Lower is better. 1.0 would mean
every instance hit its lower bound, which most instances cannot do.

solver.py runs as a separate process. It reads one instance as JSON on stdin
and writes a JSON list to stdout: the bin index of each item, in order. This
script checks the packing and counts the bins itself.

The last line of stdout is "SCORE=<number>" or "INVALID reason=<why>".
"""

import argparse
import json
import math
import os
import random
import subprocess
import sys

CAPACITY = 1000
ITEMS_PER_BIN = 3
MIN_SIZE = 150
SHRINK_PERCENT = 5
PUBLIC_SEEDS = "1,2,3,4,5"
MAX_SOLVER_BYTES = 8192


def split(rng):
    """Cuts CAPACITY into ITEMS_PER_BIN sizes of at least MIN_SIZE each."""
    spare = CAPACITY - ITEMS_PER_BIN * MIN_SIZE
    cuts = sorted(rng.randint(0, spare) for _ in range(ITEMS_PER_BIN - 1))
    edges = [0] + cuts + [spare]
    return [MIN_SIZE + b - a for a, b in zip(edges, edges[1:])]


def shrink(rng, size):
    """Takes up to SHRINK_PERCENT off a size."""
    return size - rng.randint(0, size * SHRINK_PERCENT // 100)


def make_instance(seed, bins):
    """Returns the items of an instance that fits in `bins` bins."""
    rng = random.Random(seed)
    items = []
    for _ in range(bins):
        cpu, mem = split(rng), split(rng)
        items.extend([shrink(rng, c), shrink(rng, m)] for c, m in zip(cpu, mem))
    rng.shuffle(items)
    return items


def lower_bound(items):
    """Returns a number of bins that no packing of the items can beat."""
    return max(math.ceil(sum(item[d] for item in items) / CAPACITY) for d in (0, 1))


def run_solver(solver, items, timeout):
    """Runs the solver on one instance. Returns (assignment, error)."""
    instance = json.dumps({"capacity": [CAPACITY, CAPACITY], "items": items})
    try:
        proc = subprocess.run(
            [sys.executable, solver],
            input=instance,
            capture_output=True,
            text=True,
            timeout=timeout,
        )
    except subprocess.TimeoutExpired:
        return None, "timeout"
    if proc.returncode != 0:
        sys.stderr.write(proc.stderr[-2000:])
        return None, "solver_crashed"
    try:
        return json.loads(proc.stdout), None
    except ValueError:
        return None, "output_not_json"


def count_bins(items, assignment):
    """Checks a packing. Returns (bins used, error)."""
    if not isinstance(assignment, list) or len(assignment) != len(items):
        return None, "wrong_length"
    load = {}
    for (cpu, mem), index in zip(items, assignment):
        if type(index) is not int or index < 0:
            return None, "bad_bin_index"
        used = load.setdefault(index, [0, 0])
        used[0] += cpu
        used[1] += mem
        if used[0] > CAPACITY or used[1] > CAPACITY:
            return None, "bin_over_capacity"
    return len(load), None


def evaluate(solver, seeds, bins, timeout, repeat):
    """Returns (score, error). Exactly one of them is None."""
    if os.path.getsize(solver) > MAX_SOLVER_BYTES:
        return None, "solver_too_large"
    total = 0.0
    for position, seed in enumerate(seeds, start=1):
        items = make_instance(seed, bins)
        bound = lower_bound(items)
        assignment, error = run_solver(solver, items, timeout)
        if error is None:
            used, error = count_bins(items, assignment)
        if error is None and position <= repeat:
            again, error = run_solver(solver, items, timeout)
            if error is None and again != assignment:
                error = "not_deterministic"
        if error is not None:
            return None, f"{error} instance={position}"
        print(f"instance {position}: {used} bins, lower bound {bound}", file=sys.stderr)
        total += used / bound
    return total / len(seeds), None


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--solver", default=os.path.join(here, "solver.py"))
    parser.add_argument("--seeds", default=PUBLIC_SEEDS, help="comma-separated instance seeds")
    parser.add_argument("--bins", type=int, default=60, help="full bins each instance is cut from")
    parser.add_argument("--timeout", type=float, default=5.0, help="seconds allowed per instance")
    parser.add_argument("--repeat", type=int, default=0, help="run this many instances twice and require the same answer")
    args = parser.parse_args()

    seeds = [int(s) for s in args.seeds.split(",") if s.strip()]
    if not seeds:
        parser.error("--seeds is empty")
    score, error = evaluate(args.solver, seeds, args.bins, args.timeout, args.repeat)
    if error is not None:
        print(f"INVALID reason={error}")
        return 1
    print(f"SCORE={score:.4f}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
