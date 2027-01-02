#!/usr/bin/env python3
"""PROTOTYPE, throwaway. Issue 15: how is a full mutation run split into pieces?

  split.py SPEC.json OUT_DIR          snapshot of the repo in the current folder, push, follow, delete the branch
  split.py --follow OUT_DIR           go on after the follower was stopped
  split.py --again SPEC.json OLD_DIR OUT_DIR ITEM...   run some items again, beside what still runs
  split.py --report OUT_DIR

SPEC: {"items": [...] or "items_run": "command", "max_pieces": 24, "runs_on": [...], "services": {...}, "env": {...},
       "setup": [steps], "run": "command with $OFFLOAD_ITEM", "timeout": 110,
       "build": {"runs_on": [...], "run": "...", "path": "...", "setup": [steps]}, "extra": {"name": {a job like build}}}
Private zeroae repos that the CI runners serve only.
"""
import datetime as dt, json, os, re, secrets, shutil, statistics, subprocess, sys, tempfile, time
WORKFLOW = ".github/workflows/gh-offload.yml"; T0 = time.time()
ACTIONS = "zeroae/actions/%s-artifact@v1"


def say(*a): print(f"[{time.time() - T0:7.1f}s]", *a, flush=True)
def epoch(s): return dt.datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()


def git(*args, env=None, stdin=None):
    r = subprocess.run(["git", *args], input=stdin, capture_output=True, text=True, env={**os.environ, "GIT_OPTIONAL_LOCKS": "0", **(env or {})})
    if r.returncode: sys.exit(f"git {args[0]} failed: {r.stderr.strip()}")
    return r.stdout.strip()


def api(path, method="GET"):
    for wait in (2, 5, 10, 0):
        r = subprocess.run(["gh", "api", "-i", "--allow-escape-sequences", "-X", method, path], capture_output=True)
        head, _, body = r.stdout.replace(b"\r\n", b"\n").partition(b"\n\n"); m = re.match(rb"HTTP/\S+ (\d+)", head)
        code = int(m[1]) if m else 0
        if 200 <= code < 300 or method != "GET" or code in (403, 404): break
        time.sleep(wait)
    return code, body.decode("utf-8", "replace")


def snapshot(oid, workflow):
    with tempfile.TemporaryDirectory() as tmp:
        idx = {"GIT_INDEX_FILE": f"{tmp}/index"}; shutil.copy(git("rev-parse", "--absolute-git-dir") + "/index", f"{tmp}/index")
        git("add", "--all", env=idx); blob = git("hash-object", "-w", "--stdin", stdin=workflow)
        git("update-index", "--add", "--cacheinfo", f"100644,{blob},{WORKFLOW}", env=idx)
        return git("commit-tree", git("write-tree", env=idx), "-p", "HEAD", "-m", f"offload {oid}")


def generate(oid, s, items):
    label = lambda job: "ci-job-${{ github.run_id }}-${{ github.run_attempt }}-" + job + "-${{ strategy.job-index }}"
    def job(name, j, steps):
        out = {"name": name, "runs-on": ["self-hosted", *j.get("runs_on", s["runs_on"]), label(name.split(" ")[0])], "timeout-minutes": j.get("timeout", 110),
               "permissions": {"contents": "read", "id-token": "write"}, "env": {**s.get("env", {}), **j.get("env", {})},
               "steps": [{"uses": "actions/checkout@v4", "with": {"persist-credentials": False}}, *j.get("setup", s.get("setup", [])), *steps]}
        return out
    b = s["build"]; jobs = {"build": job("build", b, [{"name": "offload", "run": b["run"]}, {"uses": ACTIONS % "upload", "with": {"name": "build", "path": b["path"]}}])}
    piece = job("piece", s, [{"uses": ACTIONS % "download", "with": {"name": "build", "path": b["path"]}}, {"name": "offload", "run": s["run"]}])
    piece |= {"name": "${{ matrix.n }} ${{ matrix.item }}", "needs": "build", "strategy": {"fail-fast": False, "matrix": {"include": [{"n": i, "item": x} for i, x in enumerate(items)]}}}
    piece["env"]["OFFLOAD_ITEM"] = "${{ matrix.item }}"
    if s.get("services"): piece["services"] = s["services"]; piece["runs-on"].insert(1, "ci-services")
    if s.get("max_pieces") and s["max_pieces"] < len(items):
        # max-parallel would start the waiting machines at once, idle: see issue 8.
        for i, x in enumerate(piece["strategy"]["matrix"]["include"]): x["slot"] = i % s["max_pieces"]
        piece["concurrency"] = {"group": oid + "-${{ matrix.slot }}", "queue": "max"}
    jobs["piece"] = piece
    for name, j in s.get("extra", {}).items(): jobs[name] = job(name, j, [{"name": "offload", "run": j["run"]}])
    return json.dumps({"name": "gh-offload", "run-name": f"offload {oid}", "on": {"push": {"branches": ["offload/**"]}}, "permissions": {"contents": "read"}, "jobs": jobs}, indent=1)


def main():
    s = json.load(open(sys.argv[1])); out = os.path.abspath(sys.argv[2]); os.makedirs(out, exist_ok=True); os.chdir(git("rev-parse", "--show-toplevel"))
    items = s["items"] if "items" in s else subprocess.run(s["items_run"], shell=True, capture_output=True, text=True, check=True).stdout.split("\n")[:-1]
    if len(items) > 256: sys.exit(f"{len(items)} items: a run holds at most 256")
    url = git("remote", "get-url", "--push", "origin"); repo = re.search(r"github\.com[:/](.+?)(\.git)?$", url)[1]
    oid = dt.datetime.now().strftime("%m%d-%H%M%S-") + secrets.token_hex(2); text = generate(oid, s, items); open(f"{out}/workflow.json", "w").write(text)
    sha = snapshot(oid, text); push = ["push", "--quiet", "--no-verify", url]
    git(*push, f"{sha}:refs/heads/offload/{oid}"); say(f"pushed offload/{oid}: {len(items)} items, {len(text)} bytes of workflow")
    start(out, repo, oid, sha)


def start(out, repo, oid, sha):
    pushed, run = time.time(), None
    while not run:
        time.sleep(2); run = next((r["id"] for r in json.loads(api(f"repos/{repo}/actions/runs?per_page=20")[1])["workflow_runs"] if r["head_sha"] == sha), None)
    json.dump({"oid": oid, "sha": sha, "pushed": pushed, "repo": repo, "run": run}, open(f"{out}/offload.json", "w"))
    say(f"https://github.com/{repo}/actions/runs/{run}"); follow(out)


def again(s, old, out, items):
    """A new try of some items: the same files, a workflow with only these, as a new commit on the same branch."""
    o = json.load(open(f"{old}/offload.json")); os.makedirs(out, exist_ok=True); text = generate(o["oid"], s, items); open(f"{out}/workflow.json", "w").write(text)
    with tempfile.TemporaryDirectory() as tmp:
        idx = {"GIT_INDEX_FILE": f"{tmp}/index"}; git("read-tree", o["sha"], env=idx)
        git("update-index", "--add", "--cacheinfo", f"100644,{git('hash-object', '-w', '--stdin', stdin=text)},{WORKFLOW}", env=idx)
        sha = git("commit-tree", git("write-tree", env=idx), "-p", o["sha"], "-m", f"offload {o['oid']}, next try")
    git("push", "--quiet", "--no-verify", f"https://github.com/{o['repo']}.git", f"{sha}:refs/heads/offload/{o['oid']}"); start(out, o["repo"], o["oid"], sha)


def follow(out):
    o = json.load(open(f"{out}/offload.json")); repo, run = o["repo"], o["run"]; seen, got = {}, set()
    while True:
        jobs = []
        for page in (1, 2, 3):
            code, body = api(f"repos/{repo}/actions/runs/{run}/jobs?per_page=100&page={page}")
            if code != 200: break
            now = json.loads(body)["jobs"]; jobs += now
            if len(now) < 100: break
        for j in jobs:
            state = f"{j['status']} {j['conclusion'] or ''}"
            if seen.get(j["id"]) != state: seen[j["id"]] = state; say(j["name"], state)
            if j["status"] == "completed" and j["id"] not in got:
                code, log = api(f"repos/{repo}/actions/jobs/{j['id']}/logs")
                if code == 200: got.add(j["id"]); open(f"{out}/{j['name'].replace('/', '-').replace(' ', '_')}.log", "w").write(log)
        json.dump(jobs, open(f"{out}/jobs.json", "w"))
        if jobs and all(j["status"] == "completed" for j in jobs) and json.loads(api(f"repos/{repo}/actions/runs/{run}")[1])["status"] == "completed": break
        time.sleep(10)
    if os.environ.get("KEEP"): return report(out)  # another run of this offload still goes
    git("push", "--quiet", "--no-verify", f"https://github.com/{repo}.git", f":refs/heads/offload/{o['oid']}"); say("offload branch deleted"); report(out)


# $ an hour on Spot, arm64, with disk and address: ci-runner's runbook, "Measured numbers". EC2 sizes are scaled from ci-cpu-4.
def price(labels):
    cpu = int(next(l for l in labels if l.startswith("ci-cpu-"))[7:])
    return 0.0710 * cpu / 4 if "ci-fargate-spot" in labels else 0.0926 * cpu / 4 + 0.0055


def report(out):
    jobs = json.load(open(f"{out}/jobs.json")); pushed = json.load(open(f"{out}/offload.json"))["pushed"]; cost = 0; mins = []
    for j in jobs:
        if not j["started_at"] or not j["steps"]: print(j["name"], j["conclusion"], "no steps"); continue
        a, b = epoch(j["started_at"]), epoch(j["completed_at"]); main = next((x for x in j["steps"] if x["name"] == "offload" and x["completed_at"]), None)
        run = epoch(main["completed_at"]) - epoch(main["started_at"]) if main else 0; c = (b - a + 50) / 3600 * price(j["labels"]); cost += c
        if re.match(r"\d", j["name"]): mins.append(((b - a) / 60, (b - a - run) / 60, j["name"]))
        print(f"{j['name']:16} {j['conclusion']:9} waited {a - epoch(j['created_at']):5.0f}s  job {(b - a) / 60:6.1f} min, of it command {run / 60:6.1f}  ${c:.3f}")
    if mins: print(f"pieces {len(mins)}: slowest {max(mins)[0]:.1f} min, median {statistics.median(m[0] for m in mins):.1f}, fastest {min(mins)[0]:.1f}; setup median {statistics.median(m[1] for m in mins):.1f}")
    print(f"push to end {(max(epoch(j['completed_at']) for j in jobs) - pushed) / 60:.1f} min, about ${cost:.2f}")


if sys.argv[1] == "--follow": follow(os.path.abspath(sys.argv[2]))  # after the first follower went away
elif sys.argv[1] == "--again": again(json.load(open(sys.argv[2])), *map(os.path.abspath, sys.argv[3:5]), sys.argv[5:])
elif sys.argv[1] == "--report": report(sys.argv[2])
else: main()
