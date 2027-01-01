#!/usr/bin/env python3
"""PROTOTYPE, throwaway. Issue 14: do LFS files and submodules reach the runner?
Issue 4's script, plus the checks of LFS content and submodules before the push.

  offload.py [--on fargate|docker] [--items a,b] [--service name=image:port] [--keep]
             [--check] [--no-lfs] [--raw] -- CMD [{}]

Snapshot -> generated workflow -> push -> follow -> exit code -> clean-up.
Needs git, gh and python3. Private zeroae repos that the CI runners serve only.
"""
import argparse, base64, datetime as dt, hashlib, json, os, re, secrets, shlex, shutil, subprocess, sys, tempfile, time, urllib.request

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


# --- LFS and submodules -----------------------------------------------------

def lfs_files(tree):
    """(path, oid, size) of every LFS pointer in the tree. Reads the blobs, so it needs no git-lfs."""
    rows = [l.split(None, 4) for l in git("ls-tree", "-r", "-l", "--full-tree", tree).splitlines()]
    small = [(r[2], r[4]) for r in rows if r[1] == "blob" and int(r[3]) < 1024]
    out = subprocess.run(["git", "cat-file", "--batch"], input="\n".join(b for b, _ in small).encode(), capture_output=True).stdout
    found, at = [], 0
    for _, path in small:
        end = out.index(b"\n", at); n = int(out[at:end].split()[2]); body = out[end + 1:end + 1 + n]; at = end + n + 2
        m = re.match(rb"version https://git-lfs.github.com/spec/v1\n(?:.*\n)*?oid sha256:(\w{64})\nsize (\d+)", body)
        if m: found.append((path, m[1].decode(), int(m[2])))
    return found


def lfs_lacking(repo, files):
    """Those whose content GitHub doesn't have. Asks for a download, so it changes nothing there."""
    token, lacking = subprocess.run(["gh", "auth", "token"], capture_output=True, text=True).stdout.strip(), []
    for i in range(0, len(files), 100):
        part = files[i:i + 100]
        body = {"operation": "download", "transfers": ["basic"], "objects": [{"oid": o, "size": s} for _, o, s in part]}
        req = urllib.request.Request(f"https://github.com/{repo}.git/info/lfs/objects/batch", json.dumps(body).encode(), {
            "Accept": "application/vnd.git-lfs+json", "Content-Type": "application/vnd.git-lfs+json",
            "Authorization": "Basic " + base64.b64encode(f"x:{token}".encode()).decode()})
        has = {o["oid"] for o in json.load(urllib.request.urlopen(req))["objects"] if "error" not in o}
        lacking += [f for f in part if f[1] not in has]
    return lacking


def submodules(top, origin):
    """Those checked out, nested ones too, each with the reason why it can't be reproduced, if any."""
    subs, bad = [], []
    g = lambda *x: subprocess.run(["git", "-C", top, *x], capture_output=True, text=True).stdout.strip()
    for line in g("config", "-f", ".gitmodules", "--get-regexp", r"^submodule\..*\.path$").splitlines():
        key, rel = line.split(" ", 1); name = key[len("submodule."):-len(".path")]; path = os.path.normpath(f"{top}/{rel}")
        if not os.path.exists(f"{path}/.git"):
            continue
        url = re.sub(r"^(ssh://)?git@github\.com[:/]", "https://github.com/", g("config", f"submodule.{name}.url"))
        sha = git("-C", path, "rev-parse", "HEAD")
        subs.append({"in": top, "rel": rel, "path": path, "name": name, "url": url, "sha": sha})
        if git("-C", path, "status", "--porcelain"):
            bad.append(f"{path}: has edits")
        # What the runner will do: fetch this commit without any credentials.
        with tempfile.TemporaryDirectory() as tmp:
            subprocess.run(["git", "init", "-q", "--bare", tmp])
            r = subprocess.run(["git", "-C", tmp, "-c", "credential.helper=", "-c", "credential.https://github.com.helper=", "fetch", "-q",
                                "--depth", "1", "--filter=blob:none", url, sha], capture_output=True, text=True,
                               env={**os.environ, "GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "true"})
        if r.returncode:
            why = "its commit isn't on its remote" if "not our ref" in r.stderr else "private, or gone" if "Authentication" in r.stderr else r.stderr.strip()
            bad.append(f"{path}: {why} ({url} {sha[:12]})")
        s, b = submodules(path, url); subs += s; bad += b
    return subs, bad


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


def snapshot(oid, make, a, url, repo):
    """A commit of the working tree plus the workflow. Writes objects only: no ref, no index, no file."""
    with tempfile.TemporaryDirectory() as tmp:
        idx = {"GIT_INDEX_FILE": f"{tmp}/index"}
        shutil.copy(git("rev-parse", "--absolute-git-dir") + "/index", f"{tmp}/index")
        git("add", "--all", env=idx)
        files = lfs_files(git("write-tree", env=idx))
        t = time.time(); lacking = lfs_lacking(repo, files)
        say(f"LFS: {len(files)} file(s), GitHub lacks the content of {len(lacking)}; asked in {time.time() - t:.2f}s")
        refused = []
        for path, oid_, size in lacking:
            if a.raw and os.path.isfile(path) and size <= 10 * 2**20:
                raw = git("hash-object", "-w", "--no-filters", path)
                git("update-index", "--cacheinfo", f"100644,{raw},{path}", env=idx)
                say(f"  {path}: goes as an ordinary file ({size} bytes)")
            else:
                refused.append(f"{path}: LFS content that GitHub doesn't have ({size} bytes); upload it with: git lfs push --object-id origin {oid_}")
        t = time.time(); subs, bad = submodules(".", url)
        say(f"submodules: {[s['path'] for s in subs]}; checked in {time.time() - t:.2f}s")
        refused += bad
        if refused:
            sys.exit("refused, nothing pushed:\n  " + "\n  ".join(refused))
        blob = git("hash-object", "-w", "--stdin", stdin=make(bool(files) and not a.no_lfs, subs))
        git("update-index", "--add", "--cacheinfo", f"100644,{blob},{WORKFLOW}", env=idx)
        tree = git("write-tree", env=idx)
        return git("commit-tree", tree, "-p", git("merge-base", "HEAD", "origin/HEAD"), "-m", f"offload {oid}")


# --- workflow ---------------------------------------------------------------

def lit(s):
    return s.replace("${{", "${{ '${{' }}")


# The runner image has no git-lfs.
INSTALL = {
    "release": """set -e
case $(uname -m) in x86_64) arch=amd64;; *) arch=arm64;; esac
mkdir -p "$RUNNER_TEMP/git-lfs"
curl -fsSL --retry 3 https://github.com/git-lfs/git-lfs/releases/download/v3.8.1/git-lfs-linux-$arch-v3.8.1.tar.gz | tar -xz --strip-components=1 -C "$RUNNER_TEMP/git-lfs"
echo "$RUNNER_TEMP/git-lfs" >> "$GITHUB_PATH"
""",
    "apt": "sudo apt-get update -qq && sudo apt-get install -y -qq --no-install-recommends git-lfs",
}


def generate(oid, a, lfs, subs):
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
            *([{"name": "git-lfs", "run": INSTALL[a.install]}] if lfs else []),
            {"uses": "actions/checkout@v4", **({"with": {"lfs": True}} if lfs else {})},
            *([{"name": "submodules", "run": "set -e\n" + "".join(
                # The URL that was checked, so the runner fetches just that, whatever .gitmodules says.
                f"git -C {shlex.quote(s['in'])} config {shlex.quote('submodule.' + s['name'] + '.url')} {shlex.quote(s['url'])}\n"
                f"git -C {shlex.quote(s['in'])} submodule update --init --depth 1 -- {shlex.quote(s['rel'])}\n"
                for s in subs)}] if subs else []),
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
    p.add_argument("--install", choices=["release", "apt"], default="release"); p.add_argument("--items"); p.add_argument("--service", action="append")
    p.add_argument("--keep", action="store_true")
    for f in ("--check", "--no-lfs", "--raw"): p.add_argument(f, action="store_true")
    p.add_argument("cmd", nargs="+")
    a = p.parse_args()

    top = git("rev-parse", "--show-toplevel"); os.chdir(top)
    url = git("remote", "get-url", "--push", "origin")
    repo = re.search(r"github\.com[:/](.+?)(\.git)?$", url)[1]
    oid = dt.datetime.now().strftime("%m%d-%H%M%S-") + secrets.token_hex(2)
    ref = f"refs/heads/offload/{oid}"

    before = user_state(top)
    sha = snapshot(oid, lambda lfs, subs: generate(oid, a, lfs, subs), a, url, repo)
    after = user_state(top)
    if a.check:
        return say("checks passed, nothing pushed")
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
