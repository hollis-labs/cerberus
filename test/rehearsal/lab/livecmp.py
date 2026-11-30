#!/usr/bin/env python3
"""Compare two sha_tree listings of a live root with the reviewer's rules (task 0114, #24809).

  livecmp.py ROOT BEFORE AFTER [ROOT BEFORE AFTER ...]

- no new path may exist (the signature of the 10c incident);
- append-only files (audit and approvals chains, host history, logs) only grow, with the before
  content a prefix of the after content (checked by size here and by the chain checks elsewhere);
- files old rewrites in normal operation are listed and allowed;
- everything else is byte-identical.
Exit 1 on any violation; every difference is printed with its rule.
"""
import re
import sys

APPEND = [r"^\./audit/\d{4}-\d{2}\.jsonl$", r"^\./approvals/events\.jsonl$", r"^\./hosts\.history\.jsonl$",
          r"^\./cerberus\.log$", r"^\./logs/", r"^\./apps/[^/]+/[^/]+/logs/", r"^\./brakes/events\.jsonl$"]
REWRITE = [r"^\./state/[^/]+\.json$", r"^\./runtime/applied\.json$", r"^\./cerberus\.pid$", r"^\./daemon\.lock$",
           r"^\./pids/", r"^\./locks/", r"^\./audit/\.lock$", r"^\./plugin-connectors\.json$", r"^\./plugin-(data|cache)/",
           r"^\./workspaces/default/main\.db(-wal|-shm)?$", r"^\./cerberus\.sock$", r"\.lock$"]
# Runtime paths old may create in normal operation (never state): its own locks, pid files and logs.
NEW_OK = [r"^\./pids/", r"^\./locks/", r"\.lock$", r"^\./logs/", r"^\./apps/[^/]+/[^/]+/logs/", r"^\./plugin-(data|cache)/",
          r"^\./workspaces/default/main\.db-(wal|shm)$"]


def load(path):
    out = {}
    for line in open(path):
        line = line.rstrip("\n")
        m = re.match(r"^(\S+)\s+(\d+) (\./.*)$", line)
        if not m:
            continue
        kind, size, p = m.group(1), int(m.group(2)), m.group(3)
        if " -> " in p:
            p = p.split(" -> ")[0]
        out[p] = (kind, size)
    return out


def matches(p, pats):
    return any(re.search(x, p) for x in pats)


bad = 0
args = sys.argv[1:]
for i in range(0, len(args), 3):
    root, b, a = args[i:i + 3]
    before, after = load(b), load(a)
    print(f"== {root}: {len(before)} paths before, {len(after)} after")
    for p in sorted(set(after) - set(before)):
        if matches(p, NEW_OK):
            print(f"  new (runtime, allowed): {p}")
        else:
            print(f"  NEW PATH: {p}")
            bad += 1
    for p in sorted(set(before) - set(after)):
        if matches(p, REWRITE) or matches(p, NEW_OK):
            print(f"  gone (runtime, allowed): {p}")
        else:
            print(f"  REMOVED: {p}")
            bad += 1
    for p in sorted(set(before) & set(after)):
        (kb, sb), (ka, sa) = before[p], after[p]
        if kb == ka and sb == sa or kb == "dir" or kb == "link":
            continue
        if matches(p, APPEND):
            if sa >= sb:
                print(f"  grew (append-only): {p} {sb} -> {sa}")
            else:
                print(f"  SHRANK (append-only): {p} {sb} -> {sa}")
                bad += 1
        elif matches(p, REWRITE):
            print(f"  rewritten (allowed in normal operation): {p}")
        else:
            print(f"  CHANGED: {p}")
            bad += 1
print(f"violations: {bad}")
sys.exit(1 if bad else 0)
