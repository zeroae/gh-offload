# PROTOTYPE: split a mutation run

Throwaway code for [issue 15](https://github.com/zeroae/gh-offload/issues/15): what is one Item of a full mutation run, and how long does the slowest Piece take? The verdict is in the issue.

It needs `git`, `gh` and `python3`, and a private repo that the CI runners serve. The harness that changes the code and runs the tests belongs to the private repo, so it is not here.

```bash
python3 split.py SPEC.json out                          # Shared build, one Piece for each Item, follow, delete the branch
python3 split.py --follow out                           # go on after the follower was stopped
python3 split.py --again SPEC.json out out2 6/24 9/24   # run some Items again, beside what still runs
python3 split.py --report out                           # times and cost
python3 other_splits.py list.json out/[0-9]*.log        # what other splits would have taken
```

The Items come from the spec's own command: `seq -f '%g/24' 0 23`.
