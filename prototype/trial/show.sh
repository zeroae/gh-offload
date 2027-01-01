# No service: what of the working tree arrived?
echo "item=[$1] on $(uname -m), $(git rev-parse --abbrev-ref HEAD) $(git rev-parse --short HEAD)"
for f in staged.txt both.txt untracked.txt gone.txt ignored.log; do
  echo "$f: $(cat trial-files/$f 2>/dev/null || echo ABSENT)"
done
