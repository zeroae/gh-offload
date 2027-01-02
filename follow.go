package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type follower struct {
	api             *github
	runID           int64
	runURL          string
	completed       bool
	commandNumber   int
	lastWindow      int
	shown           int
	hidden          int
	gap             bool
	clock           clock
	started, pushed time.Time
	limit           time.Duration
	stdout, stderr  io.Writer
}

const startWait = 2 * time.Minute

// The plain list shows new runs sooner than the head_sha filter. Several
// workflows can start on the same push.
func (f *follower) findRun(sha string) (workflowRun, error) {
	// Keep looking at the newest page while walking at most one older
	// page per poll. A busy repository cannot consume the request budget.
	api := *f.api
	api.deadline = f.pushed.Add(startWait)
	// GitHub may list the match after we already passed its page.
	// Revisit recent pages, growing the search by one page each pass.
	older, last := 2, 2
	listed := false
	for f.clock.Now().Sub(f.pushed) < startWait {
		for _, number := range []int{1, older} {
			page, err := api.runs(number)
			if listed && err == errListDeadline {
				break
			}
			if err != nil {
				if listed {
					err = fmt.Errorf("no matching run in earlier listings, %w", err)
				}
				return workflowRun{}, err
			}
			listed = true
			for _, r := range page.Runs {
				path, _, _ := strings.Cut(r.Path, "@")
				if r.HeadSHA == sha && r.Event == "push" && path == workflowPath {
					f.runID, f.runURL = r.ID, r.HTMLURL
					f.completed = r.Status == "completed"
					fmt.Fprintln(f.stderr, " ", r.HTMLURL)
					return r, nil
				}
			}
			if !f.clock.Now().Before(api.deadline) || len(page.Runs) < 100 || page.Total > 0 && number*100 >= page.Total {
				older = 2
				break
			}
			if number == last {
				older = 2
				last++
			} else if number > 1 {
				older++
			}
		}
		remaining := startWait - f.clock.Now().Sub(f.pushed)
		if remaining <= 0 {
			break
		}
		if err := f.clock.Wait(f.api.ctx, min(time.Second, remaining)); err != nil {
			return workflowRun{}, err
		}
	}
	return workflowRun{}, fmt.Errorf("no matching run within 2 minutes of the push. Actions may be disabled or GitHub may have reached its workflow run limit")
}

func (f *follower) follow(sha string) (int, error) {
	// Let Write report EPIPE so the completed branch still gets deleted.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)
	run, err := f.findRun(sha)
	if err != nil {
		return 125, err
	}
	var queued, started, warned bool
	poll := *f.api
	hint := setupPossible
	poll.onDeadline = func() {
		fmt.Fprintf(f.stderr, "  Still waiting after 2 minutes. The budget may be full. %s On-Demand requests for 16 vCPUs never start. Press Ctrl-C to cancel.\n", hint)
		warned = true
	}
	warnAt := f.pushed.Add(startWait)
	poll.deadline = warnAt
	for {
		done := run.Status == "completed"
		f.completed = done
		if done {
			poll.deadline = time.Time{}
		}
		// Let a running workflow report the Piece's actual start
		// before warning, but still warn during a retry wait.
		poll.waitOnly = run.Status == "in_progress"
		pieces, err := poll.jobs(run.ID)
		poll.waitOnly = false
		if err != nil {
			return 125, err
		}
		for _, p := range pieces {
			queued = queued || p.Status == "queued"
			if !started && p.gotMachine() {
				at := p.StartedAt
				if at.IsZero() {
					at = f.clock.Now()
				}
				// A slow read can also confirm that the Piece started late.
				if !warned && !p.StartedAt.Before(warnAt) && !f.clock.Now().Before(warnAt) {
					poll.onDeadline()
				}
				poll.deadline = time.Time{}
				fmt.Fprintf(f.stderr, "  started after %s\n", max(0, at.Sub(f.started).Round(time.Second)))
				started = true
			}
		}
		if len(pieces) == 1 {
			// While the Piece is running, the jobs response alone tells
			// us when to fetch logs. Confirm the run ended before cleanup.
			if !done && pieces[0].Status == "completed" {
				if err := poll.get(fmt.Sprintf("actions/runs/%d", run.ID), &run); err != nil {
					return 125, err
				}
				done = run.Status == "completed"
				f.completed = done
			}
			if err := f.showWindows(pieces[0]); err != nil {
				return 125, err
			}
		}
		if done {
			if queued && !started && f.clock.Now().Sub(f.pushed) >= 24*time.Hour {
				return 125, fmt.Errorf("GitHub dropped the queued job after 24 hours")
			}
			if len(pieces) == 0 {
				return 125, f.api.rejectedWorkflow(run.CheckSuiteID)
			}
			if len(pieces) != 1 {
				return 125, fmt.Errorf("expected one Piece, got %d", len(pieces))
			}
			return f.result(pieces[0])
		}
		delay := 15 * time.Second
		if started {
			delay = 6 * time.Second
		}
		if f.clock.Now().Sub(f.pushed) < time.Minute {
			delay = 3 * time.Second
		}
		if !started && !warned {
			// Leave time to inspect 30 other runs, then poll with
			// three seconds to spare and again in the last second.
			remaining := poll.deadline.Sub(f.clock.Now())
			if remaining > 15*time.Second {
				delay = min(delay, remaining-15*time.Second)
			} else if remaining > time.Second && hint == setupPossible {
				pollAt := warnAt.Add(-3 * time.Second)
				hint = f.api.setupHint(run, pollAt)
				delay = max(0, pollAt.Sub(f.clock.Now()))
			} else if remaining > time.Second {
				delay = remaining - time.Second
			} else {
				delay = max(0, remaining)
			}
		}
		if err := poll.wait(delay); err != nil {
			return 125, err
		}
		if len(pieces) == 1 && (pieces[0].Status == "in_progress" || pieces[0].Status == "completed") {
			continue
		}
		if err := poll.get(fmt.Sprintf("actions/runs/%d", run.ID), &run); err != nil {
			return 125, err
		}
	}
}

var errTimedOut = errors.New("timed out")

var errRemoteCancel = errors.New("cancelled on GitHub")
var userCancel = regexp.MustCompile(`^The run was cancel(?:l)?ed by @?[a-zA-Z0-9-]+\.?$`)

func (f *follower) result(p job) (int, error) {
	var command jobStep
	for _, s := range p.Steps {
		if s.Number > f.commandNumber {
			break
		}
		if s.Number == f.commandNumber && s.Name == "offload" {
			command = s
			break
		}
		if s.Conclusion == "failure" {
			if s.Name == "submodules" {
				err := f.streamStep(p.ID, s, func(line string) error {
					_, err := io.WriteString(f.stderr, line)
					return err
				})
				if err != nil {
					fmt.Fprintln(f.stderr, "  cannot show Git's error:", err)
				}
			}
			return 125, fmt.Errorf("command did not start because %s failed", s.Name)
		}
	}
	switch command.Conclusion {
	case "success":
		return 0, nil
	case "failure":
		// Annotations belong to the job. Wait propagates the command's
		// failure, but a replay shell can report its own exit code.
		for _, s := range p.Steps {
			offset := s.Number - command.Number
			if s.Conclusion == "failure" && (offset > 0 && offset <= windowCount || offset == restOffset) {
				return 125, fmt.Errorf("a failed output window makes the command's exit code annotation ambiguous")
			}
		}
		return f.exitCode(p.ID)
	}
	started := command.Conclusion == "cancelled" || command.Conclusion == "timed_out"
	// A cancelled step alone identifies neither a timeout nor a person.
	timedOut := p.Conclusion == "timed_out" || command.Conclusion == "timed_out"
	if !timedOut && (p.Conclusion == "cancelled" || started) {
		notes, err := f.api.annotations(p.ID)
		if err != nil {
			return 125, err
		}
		cancelled := false
		for _, note := range notes {
			if note.Level != "failure" {
				continue
			}
			if duration, ok := strings.CutPrefix(note.Message, "The job has exceeded the maximum execution time of "); ok {
				if limit, err := time.ParseDuration(duration); err == nil && limit == f.limit {
					timedOut = true
				}
			}
			cancelled = cancelled || userCancel.MatchString(note.Message)
		}
		if cancelled && !timedOut {
			return 130, errRemoteCancel
		}
	}
	if timedOut {
		if !started {
			return 125, fmt.Errorf("command did not start because checkout timed out")
		}
		return 124, errTimedOut
	}
	return 125, fmt.Errorf("command did not finish")
}

var exitMessage = regexp.MustCompile(`^Process completed with exit code ([0-9]+)\.$`)

// A log can contain anything the program printed. Only the check run's
// annotation decides the exit code.
func (f *follower) exitCode(id int64) (int, error) {
	notes, err := f.api.annotations(id)
	if err != nil {
		return 125, fmt.Errorf("cannot read exit code annotations: %w", err)
	}
	code := 0
	for _, note := range notes {
		match := exitMessage.FindStringSubmatch(note.Message)
		if note.Level != "failure" || match == nil {
			continue
		}
		value, err := strconv.ParseUint(match[1], 10, 8)
		if err != nil || value == 0 || code != 0 && int(value) != code {
			return 125, fmt.Errorf("GitHub's failure annotations have invalid or conflicting exit codes")
		}
		code = int(value)
	}
	if code == 0 {
		return 125, fmt.Errorf("GitHub reported failure without an exit code annotation")
	}
	return code, nil
}
