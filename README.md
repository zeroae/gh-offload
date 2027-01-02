# gh-offload

Run a command from your working tree on a ZeroAE CI runner. For example,
`gh offload -- go test ./...` tests your current files, including changes you
haven't committed. You can keep editing while the runner works.

## Build from a checkout

You need Git 2.34 or later for `git add --sparse`, Go 1.27.5 or later and
the GitHub CLI (`gh`). Check `git --version` and upgrade Git if needed.
In your `gh-offload` checkout, run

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
token needs the `workflow` scope. For SSH, the push uses batch mode.
Use an SSH config file or a simple `GIT_SSH_COMMAND` or `core.sshCommand`
with literal key options. Shell expressions are not expanded.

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

While the command runs, its combined output goes to stdout, even when you
redirect it to a file. Progress, the GitHub run address and the result go
to stderr. The extension returns the command's exit code. If there is no
result, it returns 125 and explains why on the last line.

Output arrives in windows of 10 seconds for the first minute, 30 seconds
for the next nine and 60 seconds after that. The last window ends when
the command finishes. In a trial with the shorter windows used in the
first 10 minutes, the median delay was 13 to 14 seconds. Individual lines
can take longer. Later windows can put a line a little over a minute
behind. Some commands also buffer output when they have no terminal.
You can also read the command's own step log on GitHub.

If a window is still missing after retries, `gh offload` checks the finished
command's log. It skips lines whose order or masking it cannot verify and
warns `output may be incomplete` on stderr. Later verified output still
appears, and the command's exit code stays the same.

Use `gh offload --help` for Snapshot checks and file exceptions. Keep
secrets out of arguments and `--env` values. Both go into the workflow.

For a false positive in a test fixture, put `betterleaks:allow` in a
comment on the same line as the value. Explanations can go before or
after the marker. Go files use Go comment syntax. In other supported
formats, use a simple trailing comment without quotes. Use LF or CRLF.
Other line breaks, including a lone carriage return, stop recognition
on that line and for the rest of the file.

- Use `#` in shell scripts, Python and YAML, `#` or `;` in INI, and
  `#` or `//` in plain text (`.txt`). Separate the comment with whitespace.
  In YAML, leave a space after the list dash and the key's colon, as in
  `- example.org/name: "sample"`.
- Use `//` in C, Java, JavaScript and TypeScript, and `--` in SQL and Lua.
  In Java files and `java` fences, `\u` stops recognition on that line and
  for the rest of the file, even inside comments or strings.
  In SQL, leave a space after `--` or recognition stops. Lines of dashes
  alone are fine.
  A single-line `/* … */` also works in those languages except Lua, and in CSS.
- Use `<!-- … -->` in HTML and Markdown. HTML tags can stop recognition.
  Markdown fences with three backticks support a limited set of labels,
  including `sh`, `python` and `yaml`. The Go scanner applies only to `.go` files.

A marker inside a quoted value gives no exception. Ambiguous syntax can
stop line exceptions for the rest of the file. Examples include multiline
or repeated quotes, ambiguous quoted fields in prose or YAML, shell here
documents and substitutions, braces in Python strings, division or `<` in
JavaScript and TypeScript, and multiline block comments. JSON, JSONL,
NDJSON, the generated workflow and unsupported formats such as TOML,
Ruby and Rust have no line exceptions.
Use `--allow <path>` only after checking the whole file.

## Choose a runner and time limit

The default is Fargate Spot with 4 vCPUs and your workstation's architecture.
For a command that starts Docker containers, use EC2 Spot. For example,

```sh
gh offload --capacity spot -- docker run --rm public.ecr.aws/docker/library/alpine:latest echo hello
```

For On-Demand capacity, choose `--capacity fargate` for Fargate or
`--capacity ondemand` for EC2 with Docker. Set `--cpu` to 2, 4, 8 or 16
and `--arch` to `x64` or `arm64`. Each flag changes only its own setting.

```sh
gh offload --cpu 8 --arch x64 --timeout 25 -- go test ./...
```

The job limit includes checkout. It defaults to 110 minutes. Set
`--timeout` to a whole number from 1 to 110 to change it. If checkout
times out before the command starts, the result is 125. If the limit cuts
the command short, the result is 124 and the last line says `timed out`.
If the command itself returns 124 or 125, that line says `exit 124` or
`exit 125`.
