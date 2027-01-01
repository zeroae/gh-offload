#!/usr/bin/env python3
"""PROTOTYPE, throwaway. Issue 4: does the basic path work from push to exit code?

  offload.py [--on fargate|docker] [--items a,b] [--service name=image:port] [--keep] -- CMD [{}]

Snapshot -> generated workflow -> push -> follow -> exit code -> clean-up.
Needs git, gh and python3. Private zeroae repos that the CI runners serve only.
"""
import argparse, datetime as dt, hashlib, json, os, re, secrets, shlex, shutil, subprocess, sys, tempfile, time

WORKFLOW = ".github/workflows/gh-offload.yml"  # one name: GitHub lists every name for ever
T0 = time.time()


def say(msg):
    print(f"[offload {time.time() - T0:6.1f}s] {msg}", file=sys.stderr, flush=True)


def git(*args, env=None, stdin=None):
    r = subprocess.run(["git", *args], input=stdin, capture_output=True, text=True,
                       env={**os.environ, "GIT_OPTIONAL_LOCKS": "0", **(env or {})})
    if r.returncode:
        sys.exit(f"git {args[0]} failed: {r.stderr.strip()}")
    return r.stdout.strip()


def api(path, method="GET"):
    """(HTTP status, body). `gh api -i` prints the status line first."""
    # Without the flag, gh prints nothing of a body that has colours in it, and a log always has.
    r = subprocess.run(["gh", "api", "-i", "--allow-escape-sequences", "-X", method, path], capture_output=True)
    out = r.stdout.decode("utf-8", "replace")
    head, _, body = out.replace("\r\n", "\n").partition("\n\n")
    m = re.match(r"HTTP/\S+ (\d+)", head)
    return (int(m[1]) if m else 0), body


def api_json(path):
    for _ in range(5):
        code, body = api(path)
        if code == 200:
            return json.loads(body)
        time.sleep(2)
    sys.exit(f"GET {path}: HTTP {code}")


# --- snapshot ---------------------------------------------------------------

def user_state(top):
    """Everything of the user's that an offload must leave alone."""
    def sha(s): return hashlib.sha256(s).hexdigest()[:12]
    files = git("ls-files", "-co", "-z").split("\0")
    tree = "".join(f"{f}:{sha(open(os.path.join(top, f), 'rb').read())}\n"
                   for f in files if os.path.isfile(os.path.join(top, f)))
    return {
        "branch": subprocess.run(["git", "symbolic-ref", "-q", "HEAD"], capture_output=True, text=True).stdout.strip(),
        "HEAD": git("rev-parse", "HEAD")[:12],
        "index": sha(open(git("rev-parse", "--absolute-git-dir") + "/index", "rb").read()),
        "stash": sha(git("stash", "list", "--format=%H").encode()),
        "refs": sha(git("for-each-ref").encode()),
        "status": sha(git("status", "--porcelain=v2").encode()),
        "files, ignored ones too": sha(tree.encode()),
    }


def snapshot(oid, workflow):
    """A commit of the working tree plus the workflow. Writes objects only: no ref, no index, no file."""
    with tempfile.TemporaryDirectory() as tmp:
        idx = {"GIT_INDEX_FILE": f"{tmp}/index"}
        shutil.copy(git("rev-parse", "--absolute-git-dir") + "/index", f"{tmp}/index")
        git("add", "--all", env=idx)
        blob = git("hash-object", "-w", "--stdin", stdin=workflow)
        git("update-index", "--add", "--cacheinfo", f"100644,{blob},{WORKFLOW}", env=idx)
        tree = git("write-tree", env=idx)
        return git("commit-tree", tree, "-p", "HEAD", "-m", f"offload {oid}")


# --- workflow ---------------------------------------------------------------

def lit(s):
    return s.replace("${{", "${{ '${{' }}")


def generate(oid, a):
    items = a.items.split(",") if a.items else [""]
    command = " ".join('"$OFFLOAD_ITEM"' if w == "{}" else shlex.quote(w) for w in a.cmd)
    labels = ["self-hosted", "ci-spot" if a.on == "docker" else "ci-fargate-spot", f"ci-cpu-{a.cpu}", a.arch,
              "ci-job-${{ github.run_id }}-${{ github.run_attempt }}-piece-${{ strategy.job-index }}"]
    job = {
        "name": "${{ matrix.n }} ${{ matrix.item }}",
        "runs-on": labels,
        "timeout-minutes": 110,
        "strategy": {"fail-fast": False,
                     "matrix": {"include": [{"n": i, "item": lit(x)} for i, x in enumerate(items)]}},
        "steps": [
            {"uses": "actions/checkout@v4"},
            {"name": "offload", "run": lit(command), "env": {"OFFLOAD_ITEM": "${{ matrix.item }}"}},
        ],
    }
    if a.service:
        labels.append("ci-services")
        job["services"] = {}
        for s in a.service:
            name, image = s.split("=", 1)
            image, port = image.rsplit(":", 1)
            job["services"][name] = {"image": image, "ports": [f"{port}:{port}"]}
    # JSON is YAML: nothing to quote by hand, and "1.10" stays text.
    return json.dumps({"name": "gh-offload", "run-name": f"offload {oid}", "on": {"push": {"branches": ["offload/**"]}},
                       "permissions": {"contents": "read"}, "jobs": {"piece": job}}, indent=1)


# --- follow -----------------------------------------------------------------

def when(s):
    return dt.datetime.fromisoformat(s[:26].rstrip("Z") + "+00:00").timestamp()


def find_run(repo, sha):
    """The run of this commit whose workflow is ours."""
    t = time.time()
    while time.time() - t < 120:
        runs = api_json(f"repos/{repo}/actions/runs?head_sha={sha}&event=push")["workflow_runs"]
        for r in runs:
            if r["path"].split("@")[0] == WORKFLOW:
                say(f"run {r['id']} listed {time.time() - t:.1f}s after the push; {len(runs)} run(s) on this commit")
                return r["id"]
        time.sleep(1)
    sys.exit("no run started within 120s")


def piece_log(repo, job):
    """The command's own output: the log of the step named offload."""
    n = next((s["number"] for s in job["steps"] if s["name"] == "offload"), None)
    if n is None:
        return None
    for _ in range(15):
        code, body = api(f"repos/{repo}/actions/jobs/{job['id']}/steps/{n}/logs")
        if code == 200:
            return body
        time.sleep(2)
    say(f"no step log: HTTP {code}")
    return None


def exit_code(repo, job):
    if job["conclusion"] == "success":
        return 0
    notes = api_json(f"repos/{repo}/check-runs/{job['id']}/annotations")
    for n in notes:
        m = re.search(r"Process completed with exit code (\d+)", n["message"])
        if m:
            return int(m[1])
    say(f"{job['name']}: {job['conclusion']}, no exit code: {[n['message'] for n in notes]}")
    return 1


def follow(repo, run):
    seen, done, first = {}, {}, None
    while True:
        jobs = api_json(f"repos/{repo}/actions/runs/{run}/jobs?per_page=100")["jobs"]
        for j in jobs:
            state = (j["status"], j["conclusion"])
            if seen.get(j["id"]) != state:
                seen[j["id"]] = state
                say(f"{j['name']}: {' '.join(s for s in state if s)}")
            if j["status"] != "completed" or j["id"] in done:
                continue
            log = piece_log(repo, j) or ""
            lines = [l.lstrip("\ufeff") for l in log.splitlines()]
            stamped = [(l[:28], l[29:]) for l in lines if re.match(r"\d{4}-\d\d-\d\dT", l)]
            body = stamped
            for i, (_, l) in enumerate(stamped):  # drop GitHub's header of the step
                if l.startswith("##[endgroup]"):
                    body = stamped[i + 1:]
                    break
            if body:
                first = min(first or 9e99, when(body[0][0]))
                say(f"{j['name']}: queued {when(j['created_at']) - T0:.0f}s, started {when(j['started_at']) - T0:.0f}s, "
                    f"first output {when(body[0][0]) - T0:.1f}s on the runner, shown now")
            for _, l in body:
                print(f"{j['name']} | {l}", flush=True)
            done[j["id"]] = (j["name"], exit_code(repo, j))
        if jobs and len(done) == len(jobs) and api_json(f"repos/{repo}/actions/runs/{run}")["status"] == "completed":
            return sorted(done.values()), first
        time.sleep(3)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--on", choices=["fargate", "docker"], default="fargate")
    p.add_argument("--cpu", default="2"); p.add_argument("--arch", default="x64")
    p.add_argument("--items"); p.add_argument("--service", action="append")
    p.add_argument("--keep", action="store_true"); p.add_argument("cmd", nargs="+")
    a = p.parse_args()

    top = git("rev-parse", "--show-toplevel"); os.chdir(top)
    url = git("remote", "get-url", "--push", "origin")
    repo = re.search(r"github\.com[:/](.+?)(\.git)?$", url)[1]
    oid = dt.datetime.now().strftime("%m%d-%H%M%S-") + secrets.token_hex(2)
    ref = f"refs/heads/offload/{oid}"

    before = user_state(top)
    sha = snapshot(oid, generate(oid, a))
    after = user_state(top)
    say(f"snapshot {sha[:12]} for offload/{oid}")
    for k in before:
        say(f"  {k}: {before[k]} -> {after[k]} {'same' if before[k] == after[k] else 'CHANGED'}")
    if before != after:
        sys.exit("the user's state changed: nothing pushed")

    # By URL, so that no remote-tracking ref appears; no hooks, no tags.
    push = ["-c", "push.followTags=false", "push", "--quiet", "--no-verify", "--recurse-submodules=no", url]
    git(*push, f"{sha}:{ref}")
    say("pushed")
    try:
        run = find_run(repo, sha)
        say(f"https://github.com/{repo}/actions/runs/{run}")
        results, first = follow(repo, run)
    finally:
        if not a.keep:
            git(*push, f":{ref}")
            say("offload branch deleted")
    say(f"state after clean-up: {'same as before' if user_state(top) == before else 'CHANGED'}")
    for name, code in results:
        say(f"{name}: exit {code}")
    if first:
        say(f"command to first line of output: {first - T0:.1f}s")
    code = next((c for _, c in results if c), 0)
    say(f"exit {code}")
    sys.exit(code)


main()
