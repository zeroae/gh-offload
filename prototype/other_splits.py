#!/usr/bin/env python3
"""PROTOTYPE, throwaway. Issue 15: what would other splits have cost? Replays the measured times of one offload.

  other_splits.py LIST.json LOG...      the RESULT lines in the logs of all pieces

A piece = setup + unit tests (each change alone, WORKERS at a time) + suites (many changes at once, LANES at a time).
For the suites it plays the same choice as the harness, with the measured time of each class and the class that noticed
each change. The first line compares it with the real pieces.
"""
import collections, json, re, statistics, sys
WORKERS, LANES, MOST, SETUP, PRICE = 4, 3, 24, 1.3, 0.071   # minutes of setup, $ an hour
L = json.load(open(sys.argv[1]))
unit, by, real, times, fails = {}, {}, {}, collections.defaultdict(list), []
met = collections.defaultdict(set)   # from the runs: a change that stays meets each of its classes
for f in sys.argv[2:]:
    rows = [json.loads(l.split("RESULT ", 1)[1]) for l in open(f) if "RESULT {" in l and '"RESULT' not in l]
    end = next((r for r in rows if "share" in r), None)
    if not end: continue
    mine = {r["unit"] for r in rows if "unit" in r}
    for r in rows:
        if "unit" in r: unit[r["unit"]] = r["took"]; by[r["unit"]] = "unit" if r["by"] else None
        if "suite" in r:
            met[r["suite"]] |= set(r["group"])
            whole = r["what"] == [r["suite"].split(":")[2]]
            if r["how"] == "ok" and whole: times[r["suite"]].append(r["took"])
            if r["how"] != "ok": fails.append(r["took"])
            if r["how"] != "ok" and len(r["group"]) == 1: by[r["group"][0]] = r["suite"]
    real[end["share"]] = (mine, end)
cost = {c: statistics.median(times[c]) if times[c] else 20 for c in met}
fail = statistics.mean(fails) if fails else 5
where = {i: (L[i]["file"], (L[i].get("function") or {}).get("function_name")) for i in unit}


def piece(ids):
    """Minutes of one piece with these changes."""
    u = max(sum(unit[i] for i in ids) / WORKERS, max((unit[i] for i in ids), default=0))
    todo = {i for i in ids if by[i] != "unit"}; lanes = [0.0] * LANES; pending = {c: met[c] & todo for c in met}; gone = set()
    while True:
        best = None
        for c, p in pending.items():
            p -= gone
            if not p: continue
            group, seen = [], set()
            for i in sorted(p):
                if where[i] not in seen and len(group) < MOST: group.append(i); seen.add(where[i])
            score = len(group) / (cost[c] + 3)
            if not best or score > best[0]: best = (score, c, group)
        if not best: break
        _, c, group = best; w = lanes.index(min(lanes)); bad = [i for i in group if by[i] == c]
        if bad: lanes[w] += fail * (1 + 2 * len(bad) * max(1, len(group).bit_length() - 1)); gone |= set(bad)
        else: lanes[w] += cost[c]; pending[c] -= set(group)
    return SETUP + (u + max(lanes)) / 60


def show(what, groups):
    m = [piece(g) for g in groups if g]
    print(f"{what:34} {len(m):4} pieces  slowest {max(m):6.1f}  median {statistics.median(m):6.1f}  machine-hours {sum(m) / 60:6.1f}  ${sum(m) / 60 * PRICE:5.2f}" + ("  OVER 110" if max(m) > 110 else ""))


print(f"{len(unit)} changes, {len(real)} shares; noticed by: unit {sum(b == 'unit' for b in by.values())}, suites {sum(bool(b) and b != 'unit' for b in by.values())}, nothing {sum(not b for b in by.values())}")
print("measured / replayed minutes:", ", ".join(f"{k}: {e['all_s'] / 60 + SETUP:.0f}/{piece(m):.0f}" for k, (m, e) in sorted(real.items(), key=lambda x: int(x[0].split('/')[0]))))
ids = sorted(unit); files = collections.defaultdict(list)
for i in ids: files[L[i]["file"]].append(i)
for n in (6, 8, 12, 16, 24, 32, 48, 64, 128): show(f"share k/{n}, dealt out in turn", [ids[k::n] for k in range(n)])
size = -(-len(ids) // 24); show("24 blocks, one after the other", [ids[k:k + size] for k in range(0, len(ids), size)])
show("one file", files.values())
parts = collections.defaultdict(list)
for i in ids: parts[re.sub(r"\.rs$", "", "/".join(L[i]["file"].split("/")[:2]))].append(i)
show("one module", parts.values()); show("everything in one piece", [ids])
