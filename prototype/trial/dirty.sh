# Makes a clone of the canary repo dirty in every way: dirty.sh <clone> [extra]
set -e
here=$(cd "$(dirname "$0")" && pwd); cd "$1"
git switch -qc trial-work; mkdir -p trial-files trial; cp "$here"/*.sh trial/
echo committed > trial-files/both.txt; echo committed > trial-files/gone.txt; echo '*.log' > .gitignore
git add -A; git commit -qm "Local commit, never pushed"
echo stashed > trial-files/both.txt; git stash -q
echo staged > trial-files/staged.txt; echo staged > trial-files/both.txt; git add trial-files
echo unstaged >> trial-files/both.txt; rm trial-files/gone.txt
echo untracked > trial-files/untracked.txt; echo ignored > trial-files/ignored.log
if [ "$2" = extra ]; then
  printf 'on: push\njobs:\n  x:\n    runs-on: ubuntu-latest\n    steps: [{run: "echo another workflow"}]\n' > .github/workflows/other-push.yml
fi
git status --short; git stash list
