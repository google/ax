# Research program

You are improving a bin-packing solver. There is one file to change and one number to lower.

## Goal

Lower the score that `python3 evaluate.py` prints in `/workspace`. The score is the number of bins the solver used divided by a lower bound that no packing can beat, averaged over the instances. A score of 1.0 is usually out of reach, so there is always room to improve.

## The problem

Each instance is a list of items. Every item has a CPU size and a memory size, and every bin holds 1000 of each. Put each item in a bin so that no bin goes over 1000 in either dimension, and use as few bins as you can.

`solver.py` reads one instance as JSON on stdin:

```json
{"capacity": [1000, 1000], "items": [[cpu, mem], [cpu, mem]]}
```

It writes a JSON list to stdout with one bin index (0 or greater) for each item, in the same order as the input.

## Rules

- Change only `solver.py`.
- Use only the Python standard library.
- The same input must always give the same output. Do not use the clock to decide when to stop, and give any random number generator a fixed seed.
- Keep `solver.py` under 8192 bytes. Check with `wc -c solver.py`, and replace or drop unused helpers instead of piling new code onto old code so later rounds still have room.
- Each instance must finish within 5 seconds. Aim for under 1 second.
- Keep `/workspace/solver.py` working at all times. Try risky ideas in another file and copy them over only once they score better, because if you run out of time, whatever is in `solver.py` is what gets scored.

`/workspace/solver.py` already holds the best solver so far. Start from it.

`evaluate.py` in `/workspace` is there for your own testing. When you finish, a separate task scores your `solver.py` with its own copy of `evaluate.py`, on instances you have not seen. Only that score counts, so a solver tuned to the local instances will not help.

## When you are done

Write one line to `/workspace/summary.txt` that says what you changed, then stop.
