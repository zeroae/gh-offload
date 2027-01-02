# gh-offload

Run a command from your working tree on a ZeroAE CI runner. For example,
`gh offload -- go test ./...` tests your current files, including changes you
haven't committed. You can keep editing while the runner works.

## Build from a checkout

You need Git, Go 1.27.5 or later and the GitHub CLI (`gh`). In your
`gh-offload` checkout, run

```sh
go build -o gh-offload .
./gh-offload --help
gh extension install .
```

## Try it

Use a checkout of a **private repository in the zeroae organization** with
the ZeroAE CI runners enabled. Its `origin` must point to that repository
on github.com. Sign in with `gh auth login` and make sure Git can push
branches containing workflows without prompting. For an HTTPS push the
token needs the `workflow` scope.

Check `git status` first. The Snapshot includes untracked files, unstaged
edits and conflict markers. Ignored files and unpushed commit history stay
local. The command pushes a temporary `offload/<id>` branch with a generated
workflow. Other workflows matching the push may also run. Following the
run to completion deletes the branch, but its commit can remain accessible.

From the directory where you would run the command locally, try

```sh
gh offload -- pwd
gh offload --env GREETING=hello -- sh -c 'echo "$GREETING"' > greeting.txt
gh offload -- sh -c 'exit 7'
echo "$?"
```

The default runner uses Fargate Spot with 4 vCPUs and your workstation's
architecture. The job limit is 110 minutes. When the run ends, the command's
combined output goes to stdout. Progress, the GitHub run address and the
result go to stderr. The exit code belongs to the command. If there is no
result, the extension returns 125 and explains why on the last line.

Use `gh offload --help` for Snapshot checks and file exceptions. Keep
secrets out of arguments and `--env` values. Both go into the workflow.
