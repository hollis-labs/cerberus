#!/usr/bin/env python3
"""Check that one JSONL chain file continues another: the before file is a byte prefix of the
after file, and every appended record carries the next seq and the previous record's hash.

  chaincheck.py KIND BEFORE AFTER
"""
import json
import sys

kind, bpath, apath = sys.argv[1:4]
b = open(bpath, "rb").read()
a = open(apath, "rb").read()
if not a.startswith(b):
    print(f"{kind}: the before file is not a prefix of the after file")
    sys.exit(1)
lines = [json.loads(x) for x in a.decode().splitlines() if x.strip()]
nb = len([x for x in b.decode().splitlines() if x.strip()])
print(f"{kind}: {nb} records before, {len(lines)} after ({len(lines) - nb} appended)")


def seq(r):
    for k in ("seq", "Seq", "sequence"):
        if k in r:
            return r[k]
    return None


def h(r):
    for k in ("hash", "Hash", "line_hash"):
        if k in r:
            return r[k]
    return None


def prev(r):
    for k in ("prev_hash", "prev", "PrevHash", "previous_hash"):
        if k in r:
            return r[k]
    return None


bad = 0
for i in range(max(nb, 1), len(lines)):
    r, p = lines[i], lines[i - 1]
    if seq(r) is not None and seq(p) is not None and seq(r) != seq(p) + 1:
        print(f"  record {i}: seq {seq(r)} after {seq(p)}")
        bad += 1
    if prev(r) is not None and h(p) is not None and prev(r) != h(p):
        print(f"  record {i}: prev hash does not name the previous record")
        bad += 1
if lines:
    print(f"head: seq {seq(lines[-1])} hash {h(lines[-1])}")
sys.exit(1 if bad else 0)
