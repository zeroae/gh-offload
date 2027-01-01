# PROTOTYPE: the basic path of an offload

Throwaway code for [issue 4](https://github.com/zeroae/gh-offload/issues/4): does an offload work from the snapshot to the exit code? The verdict is in the issue.

Run it inside a clone of a private repo that the CI runners serve. It needs `git`, `gh` and `python3`.

```bash
prototype/trial/dirty.sh <clone>      # commits, stashes and edits trial files there: use a fresh clone
cd <clone>
offload.py --items a,b -- bash trial/show.sh {}                                       # no service, Fargate Spot
offload.py --items a,b --service redis=public.ecr.aws/docker/library/redis:7-alpine:6379 -- bash trial/redis.sh {}
offload.py --on docker --items a,b -- bash trial/docker.sh {}                         # starts its own container, EC2 Spot
offload.py --items bad,slow -- bash trial/fail.sh {}                                  # exits 7
```

- `offload.py`: the path itself.
- `probe.py`: asks for every log, and for a retry, while a piece still runs.
- `listing.py`: how soon after a push each query shows the run.
