# PROTOTYPE. What of the LFS files and submodules is there?
git lfs version || echo "no git-lfs"
for f in *.bin; do echo "$f: $(stat -c %s $f) bytes, sha256 $(sha256sum < $f | cut -c1-12)"; done
git submodule status --recursive
for d in subs/* subs/nested/basic subs/nested/itself; do echo "$d: $(ls -A $d | wc -l) entries"; done
echo "status: [$(git status --porcelain | tr '\n' ';')]"
