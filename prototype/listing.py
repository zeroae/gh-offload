#!/usr/bin/env python3
"""PROTOTYPE, throwaway. listing.py CLONE OWNER/REPO: seconds from the end of `git push` until each query shows the run.
Ten pushes of a workflow whose only job is skipped, so no machine starts."""
import json, subprocess, sys, threading, time
clone, repo = sys.argv[1:]
WF = ".github/workflows/gh-offload.yml"
body = json.dumps({"name": "gh-offload", "on": {"push": {"branches": ["offload/**"]}},
                   "jobs": {"x": {"if": False, "runs-on": "ubuntu-latest", "steps": [{"run": "true"}]}}})
def git(*a, i=None): return subprocess.run(["git", "-C", clone, *a], input=i, capture_output=True, text=True, check=True).stdout.strip()
url = git("remote", "get-url", "origin")
blob = git("hash-object", "-w", "--stdin", i=body)
wf = git("mktree", i=f"100644 blob {blob}\tgh-offload.yml\n")
tree = git("mktree", i=f"040000 tree {git('mktree', i=f'040000 tree {wf}{chr(9)}workflows{chr(10)}')}\t.github\n")
def ask(path, jq): return subprocess.run(["gh", "api", f"repos/{repo}/{path}", "--jq", jq], capture_output=True, text=True).stdout.strip()
rows = []
def one(n):
    time.sleep(4 * n)
    sha = git("commit-tree", tree, "-m", f"listing {n} {time.time()}"); ref = f"refs/heads/offload/listing-{n}-{sha[:6]}"
    git("push", "-q", "--no-verify", url, f"{sha}:{ref}"); t = time.time(); got = {}
    qs = {"head_sha filter": (f"actions/runs?head_sha={sha}", ".workflow_runs[0].id // empty"),
          "unfiltered list": ("actions/runs?per_page=20", f'.workflow_runs[]|select(.head_sha=="{sha}").id'),
          "check-suites of commit": (f"commits/{sha}/check-suites", '.check_suites[]|select(.app.slug=="github-actions").id')}
    while len(got) < len(qs) and time.time() - t < 30:
        for k, q in qs.items():
            if k not in got and ask(*q): got[k] = round(time.time() - t, 1)
        time.sleep(.5)
    git("push", "-q", "--no-verify", url, f":{ref}"); rows.append((n, got))
ts = [threading.Thread(target=one, args=(n,)) for n in range(10)]
[t.start() for t in ts]; [t.join() for t in ts]
for r in sorted(rows, key=lambda r: r[0]): print(*r)
