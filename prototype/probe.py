#!/usr/bin/env python3
"""PROTOTYPE, throwaway. probe.py OWNER/REPO RUN: what do logs and retry answer while a piece still runs?"""
import datetime as dt, json, subprocess, sys, time
repo, run = sys.argv[1:]


def api(path, method="GET"):
    r = subprocess.run(["gh", "api", "-i", "--allow-escape-sequences", "-X", method, f"repos/{repo}/actions/{path}"], capture_output=True, text=True)
    head, _, body = r.stdout.replace("\r\n", "\n").partition("\n\n")
    return (head.split() + ["?", "?"])[1], body


def now(): return dt.datetime.now(dt.timezone.utc)
def age(s): return f"{(now() - dt.datetime.fromisoformat(s.replace('Z', '+00:00'))).total_seconds():.0f}s"
def say(*a): print(now().strftime("%H:%M:%S"), *a, flush=True)


polled, end = {}, time.time() + 300
rerun = False
while time.time() < end:
    jobs = json.loads(api(f"runs/{run}/jobs?per_page=100")[1]).get("jobs", [])
    for j in jobs:
        targets = [("whole job", f"jobs/{j['id']}/logs", j["status"], j["completed_at"])]
        targets += [(f"step {s['name']!r}", f"jobs/{j['id']}/steps/{s['number']}/logs", s["status"], s["completed_at"])
                    for s in j["steps"]]
        for name, path, status, ended in targets:
            if status not in ("in_progress", "completed") or polled.get(path) == "200":
                continue
            code, body = api(path)
            if polled.get(path) != code or code == "200":
                say(f"{j['name']} (job {j['status']}), {name} {status}{', ended ' + age(ended) + ' ago' if ended else ''}: HTTP {code}, {len(body)} bytes")
            polled[path] = code
    failed = [j for j in jobs if j["conclusion"] == "failure"]
    if failed and not rerun and any(j["status"] == "in_progress" for j in jobs):
        rerun = True
        say("retry of the failed job while another runs:", *api(f"jobs/{failed[0]['id']}/rerun", "POST"))
    if jobs and all(j["status"] == "completed" for j in jobs):
        break
    time.sleep(2)
