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

"""Starting point: put each item in the current bin, or open a new one."""

import json
import sys


def pack(capacity, items):
    """Returns the bin index of each item, in order."""
    cap_cpu, cap_mem = capacity
    assignment = []
    current = cpu = mem = 0
    for item_cpu, item_mem in items:
        if cpu + item_cpu > cap_cpu or mem + item_mem > cap_mem:
            current += 1
            cpu = mem = 0
        cpu += item_cpu
        mem += item_mem
        assignment.append(current)
    return assignment


def main():
    instance = json.load(sys.stdin)
    json.dump(pack(instance["capacity"], instance["items"]), sys.stdout)


if __name__ == "__main__":
    main()
