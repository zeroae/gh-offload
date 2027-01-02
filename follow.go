package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type follower struct {
	api            *github
	runID          int64
	clock          clock
	started        time.Time
	stdout, stderr io.Writer
}

// The plain list shows new runs sooner than the head_sha filter. Several
// workflows can start on the same push.
func (f *follower) findRun(sha string) (workflowRun, error) {
	for {
		runs, err := f.api.runs()
		if err != nil {
			return workflowRun{}, err
		}
		for _, r := range runs {
			path, _, _ := strings.Cut(r.Path, "@")
			if r.HeadSHA == sha && r.Event == "push" && path == workflowPath {
				f.runID = r.ID
				fmt.Fprintln(f.stderr, " ", r.HTMLURL)
				return r, nil
			}
		}
		if err := f.clock.Wait(f.api.ctx, time.Second); err != nil {
			return workflowRun{}, err
		}
	}
}

func (f *follower) follow(sha string, cleanup func()) (int, error) {
	run, err := f.findRun(sha)
	if err != nil {
		return 125, err
	}
	started := false
	for {
		done := run.Status == "completed"
		if done {
			defer cleanup()
		}
		if !started || done {
			pieces, err := f.api.jobs(run.ID)
			if err != nil {
				return 125, err
			}
			for _, p := range pieces {
				if !started && !p.StartedAt.IsZero() && (p.Status == "in_progress" || p.Status == "completed") {
					fmt.Fprintf(f.stderr, "  started after %s\n", max(0, p.StartedAt.Sub(f.started).Round(time.Second)))
					started = true
				}
			}
			if done {
				if len(pieces) != 1 {
					return 125, fmt.Errorf("expected one Piece, got %d", len(pieces))
				}
				return f.result(pieces[0])
			}
		}
		if err := f.clock.Wait(f.api.ctx, 3*time.Second); err != nil {
			return 125, err
		}
		if err := f.api.get(fmt.Sprintf("actions/runs/%d", run.ID), &run); err != nil {
			return 125, err
		}
	}
}

var errTimedOut = errors.New("timed out")

func (f *follower) result(p job) (int, error) {
	for _, s := range p.Steps {
		if s.Name != "offload" {
			if s.Conclusion == "failure" {
				if s.Name == "submodules" {
					if err := f.printStepLog(f.stderr, p.ID, s); err != nil {
						fmt.Fprintln(f.stderr, "  cannot show Git's error:", err)
					}
				}
				return 125, fmt.Errorf("command did not start because %s failed", s.Name)
			}
			continue
		}
		// A timeout can cancel the command step. Cancellation alone
		// doesn't tell us whether the Piece reached its limit.
		timedOut := p.Conclusion == "timed_out"
		if s.Conclusion == "skipped" || !timedOut && s.Conclusion != "success" && s.Conclusion != "failure" {
			break
		}
		err := f.printStepLog(f.stdout, p.ID, s)
		if timedOut {
			if err != nil {
				fmt.Fprintln(f.stderr, " ", err)
			}
			return 124, errTimedOut
		}
		if err != nil {
			return 125, err
		}
		if s.Conclusion == "success" {
			return 0, nil
		}
		return f.exitCode(p.ID)
	}
	return 125, fmt.Errorf("command did not finish")
}

func (f *follower) printStepLog(w io.Writer, id int64, step jobStep) error {
	log, err := f.api.stepLog(id, step.Number, f.clock)
	if err != nil {
		return err
	}
	defer log.Close()
	return printLog(w, log, step.Conclusion != "success")
}

var exitMessage = regexp.MustCompile(`^Process completed with exit code ([0-9]+)\.$`)

// A log can contain anything the program printed. Only the check run's
// annotation decides the exit code.
func (f *follower) exitCode(id int64) (int, error) {
	var notes []struct{ Message string }
	if err := f.api.get(fmt.Sprintf("check-runs/%d/annotations", id), &notes); err != nil {
		return 125, err
	}
	for _, note := range notes {
		if match := exitMessage.FindStringSubmatch(note.Message); match != nil {
			if code, err := strconv.ParseUint(match[1], 10, 8); err == nil && code > 0 {
				return int(code), nil
			}
		}
	}
	return 125, fmt.Errorf("GitHub reported failure without an exit code")
}

// The runner prefixes the first timestamp of each 2 MiB block with a BOM.
var timestamp = regexp.MustCompile(`^\x{FEFF}?\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z `)

func printLog(w io.Writer, body io.Reader, failed bool) error {
	r := bufio.NewReader(body)
	header := false
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if stamp := timestamp.FindStringIndex(line); stamp != nil {
			line = line[stamp[1]:]
		}
		if first {
			header = strings.HasPrefix(line, "##[group]") || strings.HasPrefix(line, "##[endgroup]")
		}
		if header {
			header = !strings.HasPrefix(line, "##[endgroup]")
		} else {
			// Only the final runner diagnostic belongs to a failed step.
			// Identical lines in command output must survive.
			if msg, ok := strings.CutPrefix(line, "##[error]"); failed && ok {
				msg = strings.TrimRight(msg, "\r\n")
				if exitMessage.MatchString(msg) || msg == "The operation was canceled." {
					if _, next := r.Peek(1); next == io.EOF {
						return nil
					}
				}
			}
			if _, writeErr := io.WriteString(w, line); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
