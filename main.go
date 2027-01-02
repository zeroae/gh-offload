package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type clock interface {
	Now() time.Time
	Wait(context.Context, time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func main() {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(125)
	}
	os.Exit(run(os.Args[1:], dir, os.Stdout, os.Stderr, ghTransport{}, realClock{}))
}

func run(args []string, dir string, stdout, stderr io.Writer, transport http.RoundTripper, clock clock) int {
	if len(args) == 1 && args[0] == "--help" {
		fmt.Fprint(stdout, help)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	started := clock.Now()
	g := gitRepo{dir: dir, ctx: ctx}
	o, problems := parse(args)
	api, err := destination(g, transport, clock)
	if err != nil {
		problems = append(problems, err.Error())
	}
	snap, issues, err := g.snapshot(o)
	if ctx.Err() != nil {
		return cancelledBeforePush(stderr)
	}
	if len(snap.omitted) > 0 {
		fmt.Fprintln(stderr, "offload: left out", strings.Join(snap.omitted, ", "))
	}
	problems = append(problems, issues...)
	if err != nil {
		problems = append(problems, fmt.Sprintf("cannot prepare the Snapshot (%v). Check the working tree and Git configuration.", err))
	}
	if len(problems) > 0 {
		fmt.Fprintln(stderr, "offload: refused, nothing was sent:", strings.Join(problems, "\n"))
		fmt.Fprintln(stderr, "offload: no result (125)")
		return 125
	}
	var nonce [6]byte
	rand.Read(nonce[:])
	id := fmt.Sprintf("%x", nonce)
	sha, err := g.send(snap, api.pushURL, id, o.command)
	pushed := clock.Now()
	if err != nil {
		if ctx.Err() != nil {
			return cancelledBeforePush(stderr)
		}
		fmt.Fprintf(stderr, "offload %s: no result, cannot send Snapshot: %v\n", id, err)
		return 125
	}
	fmt.Fprintf(stderr, "offload %s: %s, on %s (%s vCPUs, %s)\n", id, shellCommand(o.command), o.capacity, o.cpu, o.arch)
	if snap.files == 1 {
		fmt.Fprintln(stderr, "  sent 1 file, 0 untracked")
	} else {
		fmt.Fprintf(stderr, "  sent %d files, %d of them untracked\n", snap.files, snap.untracked)
	}
	f := follower{
		api: api, clock: clock, started: started, pushed: pushed,
		commandNumber: snap.commandNumber, lastWindow: snap.commandNumber,
		limit: time.Duration(o.timeout) * time.Minute, stdout: stdout, stderr: stderr,
	}
	code, err := f.follow(sha)
	var cancellation string
	if ctx.Err() != nil {
		cancellation = f.cancel(id, sha)
	}
	if f.completed {
		// The run has ended even if Ctrl-C interrupted the log download.
		g.ctx = context.WithoutCancel(ctx)
		if err := g.push(api.pushURL, id, "", sha); err != nil {
			fmt.Fprintf(stderr, "  could not delete offload/%s: %v\n", id, err)
		}
	}
	if cancellation != "" {
		if f.runURL != "" {
			cancellation += "  " + f.runURL
		}
		fmt.Fprintf(stderr, "offload %s: %s\n", id, cancellation)
		return 130
	}
	if err == errRemoteCancel {
		fmt.Fprintf(stderr, "offload %s: cancelled on GitHub (130)\n", id)
		return code
	}
	if err == errTimedOut {
		fmt.Fprintf(stderr, "offload %s: timed out (%dm limit, %d)\n", id, o.timeout, code)
		return code
	}
	if err != nil {
		fmt.Fprintf(stderr, "offload %s: no result, %v\n", id, err)
		return 125
	}
	fmt.Fprintf(stderr, "offload %s: exit %d after %s\n", id, code, clock.Now().Sub(started).Round(time.Second))
	return code
}

func cancelledBeforePush(stderr io.Writer) int {
	fmt.Fprintln(stderr, "offload: cancelled, nothing was sent")
	return 130
}

type options struct {
	capacity string
	cpu      string
	arch     string
	timeout  int
	allow    map[string]bool
	command  []string
	env      []string
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

func parse(args []string) (options, []string) {
	o := options{
		allow:    make(map[string]bool),
		capacity: "fargate-spot", cpu: "4", arch: architecture(), timeout: 110,
	}
	envIndex := 0
	var problems []string
	for len(args) > 0 {
		if args[0] == "--" {
			o.command = args[1:]
			break
		}
		flag, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		if !inline && len(args) > 0 && !strings.HasPrefix(args[0], "--") {
			value, args = args[0], args[1:]
		}
		switch flag {
		case "--capacity":
			switch value {
			case "fargate-spot", "spot", "fargate", "ondemand":
				o.capacity = value
			default:
				problems = append(problems, "Invalid --capacity. Choose fargate-spot, spot, fargate or ondemand.")
			}
		case "--cpu":
			switch value {
			case "2", "4", "8", "16":
				o.cpu = value
			default:
				problems = append(problems, "Invalid --cpu. Choose 2, 4, 8 or 16.")
			}
		case "--arch":
			if value == "x64" || value == "arm64" {
				o.arch = value
			} else {
				problems = append(problems, "Invalid --arch. Choose x64 or arm64.")
			}
		case "--timeout":
			minutes, err := strconv.Atoi(value)
			if err != nil || minutes < 1 || minutes > 110 {
				problems = append(problems, "Invalid --timeout. Use a whole number of minutes from 1 to 110.")
			} else {
				o.timeout = minutes
			}
		case "--env":
			envIndex++
			name, _, ok := strings.Cut(value, "=")
			if !ok || !envName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("Invalid --env %d. Use --env NAME=value with a shell variable name.", envIndex))
			} else {
				o.env = append(o.env, value)
			}
		case "--allow":
			if value == "" {
				problems = append(problems, "--allow needs one repository-relative path. Use --allow <path>.")
				continue
			}
			o.allow[filepath.Clean(value)] = true
		default:
			problems = append(problems, "Unknown option. Run gh offload --help for the available flags.")
		}
	}
	if len(o.command) == 0 {
		problems = append(problems, "Missing command. Use gh offload -- <command>.")
	}
	return o, problems
}

const help = `gh offload [options] -- <command> [args...]

Run a command from this directory on a ZeroAE CI runner. Use a private
zeroae repository with the runners enabled, a GitHub origin, Git push
access and an authenticated gh CLI.

  --capacity <kind>    fargate-spot (Fargate Spot, default) or
                       fargate (Fargate On-Demand). For Docker, choose
                       spot (EC2 Spot) or ondemand (EC2 On-Demand).
  --cpu <count>        2, 4, 8 or 16 vCPUs. The default is 4 vCPUs.
  --arch <arch>        x64 or arm64. Defaults to this machine's architecture.
  --timeout <minutes>  Job limit in whole minutes from 1 to 110.
                       The default and maximum are 110 minutes.
  --env NAME=value     Set a variable for the command. Repeat for more.
  --allow <path>       Allow one repository-relative file past the secret and
                       10 MB checks. Repeat for more files.
  --help               Print this help.

The Snapshot includes tracked files as they are on disk, conflict markers
and untracked files. It omits ignored files, nested repositories, nested
worktrees and edits hidden by skip-worktree or assume-unchanged. Unpushed
history stays local. The command leaves your branch, index and files alone.

New or changed files over 10 MB or with likely secrets stop the push.
A recognized betterleaks:allow comment exempts its line from content checks.
Use # in shell scripts and Python. Only SQL and Lua accept -- comments.
Quoted markers and ambiguous syntax give no exception. If the end of a
value is unclear, later lines in that file stay subject to checks.
JSON, JSONL, NDJSON and the generated workflow have no line exceptions.
Git LFS files always stop the push.
Arguments and environment values go into .github/workflows/gh-offload.yml.
Use UTF-8 and choose variable names that differ by more than case.
Use --allow on that path only for a false alarm. Never send credentials.

The runner gets checked-out submodules at their local commits, including
nested ones. Uninitialized submodules stay empty. Before pushing, offload
fetches each commit over HTTPS without credentials. Submodule edits,
private or unavailable repositories, unpushed commits and Git LFS files
stop the push even with --allow. A checkout failure on the runner prints
Git's error on stderr and returns 125.

The command pushes a temporary offload/<id> branch. Other workflows that
match the push can also run. Following to completion deletes the branch.
Combined output goes to stdout while the command runs, even when redirected.
Status messages and the run address go to stderr.

Output arrives in windows of 10 seconds for the first minute, 30 seconds
for the next nine and 60 seconds after that. A trial with the shorter
windows used in the first 10 minutes saw a median delay of 13 to 14 seconds.
Individual lines can take longer. Later lines can be a little over a minute
behind. Some commands buffer output when they have no terminal.

If a window is still missing after retries, gh offload checks the finished
command's log. It skips lines whose order or masking it cannot verify and
warns "output may be incomplete" on stderr. Later verified output still
appears, and the command's exit code stays the same.

If GitHub refuses the push for missing workflow scope, run
gh auth refresh -s workflow. If no matching run appears within 2 minutes
of the push or the workflow ends without jobs, there is no result (125).

If the run is still waiting for a machine at 2 minutes, gh offload warns once
and keeps waiting. Check the runner setup and budget. On-Demand requests
for 16 vCPUs never start. Press Ctrl-C to cancel. If GitHub drops a queued
job after 24 hours, gh offload returns 125.

Ctrl-C stops the extension with 130. Press it before the push and nothing
is sent. After the push, the extension asks GitHub to cancel this Offload.
The last line on stderr reports whether GitHub accepted the cancellation
request and links to the GitHub run if found. If the command itself exits
130, the last line says "exit 130".

Ctrl-C doesn't wait for the runner to stop or the open window to close.
You may miss up to a minute of output locally. Follow the link to read
that output in the job log once GitHub makes it available.

Ctrl-C also reaches gh. Since gh may exit first, your shell may see gh's
exit code or show the prompt before the extension prints its last line.
Other ways of stopping the extension, such as closing the terminal or
hitting a local time limit, leave the Offload running.

Returns the command's exit code, including 0 on success. A refusal, failed
checkout or other case with no result returns 125. If the command itself
exits 125, the last line on stderr says "exit 125" instead of "no result".
A checkout timeout gives 125. A command cut short by the limit returns 124
and the last line says "timed out". Cancellation by a person on GitHub
returns 130. An unexplained interruption gives 125.
If the command itself exits 124, the last line says "exit 124".
`
