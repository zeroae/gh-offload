# PROTOTYPE: LFS files and submodules in an offload

Throwaway code for [issue 14](https://github.com/zeroae/gh-offload/issues/14): do Git LFS files and submodules reach the runner? The verdict is in the issue.

Run it inside a fresh clone of a private repo that the CI runners serve. It needs `git`, `git-lfs`, `gh` and `python3`.

```bash
# in the clone: two LFS files, of which one is uploaded as a user would do it
echo '*.bin filter=lfs diff=lfs merge=lfs -text' > .gitattributes
head -c 2048 /dev/urandom > uploaded.bin; head -c 2048 /dev/urandom > new.bin; git add -A; git commit -m trial
git lfs push --object-id origin <the object id of uploaded.bin>     # stays in that repo's LFS storage for good
bash <here>/prototype/trial/tree.sh                                 # adds the submodules

offload.py --check -- true                  # only the checks: refuses, and names new.bin
offload.py --raw -- bash trial/show.sh      # sends new.bin as an ordinary file
git rm --cached new.bin; rm new.bin
offload.py -- bash trial/show.sh            # the full path; --install apt, --arch arm64 and --no-lfs vary it
```

`offload.py` is the script of `prototype/4-basic-path` with the checks of LFS content and submodules added.
