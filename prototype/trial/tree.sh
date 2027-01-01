# PROTOTYPE. Run in a fresh clone of the canary repo: adds LFS files and submodules, some of which must not go.
# new.bin is never uploaded; uploaded.bin is uploaded by hand, as a user would do it.
set -e
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p trial; cp "$here/show.sh" trial/
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=url.https://github.com/.insteadOf GIT_CONFIG_VALUE_0=git@github.com:
add() { git submodule --quiet add "$1" "$2"; }
add https://github.com/zeroae/actions subs/old;      git -C subs/old checkout -q "$(git -C subs/old rev-list HEAD | sed -n 3p)"
add git@github.com:zeroae/gh-offload.git subs/ssh
add ../gh-offload.git subs/relative
add https://github.com/git-fixtures/submodule.git subs/nested; git -C subs/nested submodule --quiet update --init basic
add https://github.com/git-fixtures/basic.git subs/not-checked-out; git submodule --quiet deinit -f subs/not-checked-out
git submodule status --recursive
