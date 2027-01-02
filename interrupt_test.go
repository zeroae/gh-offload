package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Deliver real signals only to the child running the extension. The parent
// can inspect both repositories even when a signal terminates the child.
func signalCommand(t *testing.T, r *repo, scenario string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalCommand$")
	cmd.Dir = r.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(cmd.Environ(), "OFFLOAD_TEST_SIGNAL="+scenario, "OFFLOAD_TEST_REMOTE="+r.bare)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if scenario == "closed pipe" {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		defer writer.Close()
		cmd.Stdout = writer
	}
	if err := cmd.Run(); cmd.ProcessState == nil || ctx.Err() != nil {
		t.Fatalf("running extension: %v, stderr %q", err, stderr.String())
	}
	return result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

type interruptRead func()

func (interrupt interruptRead) Read([]byte) (int, error) {
	interrupt()
	return 0, context.Canceled
}

type interruptClock struct {
	*testClock
	onWait func(context.Context)
}

func (c *interruptClock) Wait(ctx context.Context, d time.Duration) error {
	if c.onWait != nil {
		c.onWait(ctx)
	}
	return c.testClock.Wait(ctx, d)
}

func TestSignalCommand(t *testing.T) {
	scenario := os.Getenv("OFFLOAD_TEST_SIGNAL")
	if scenario == "" {
		return
	}
	r := &repo{t: t, dir: ".", bare: os.Getenv("OFFLOAD_TEST_REMOTE"), transport: repositoryResponse(t, true)}
	a := newActions(r)
	const base = "/repos/zeroae/example"
	at := base
	sig := syscall.SIGINT
	switch scenario {
	case "closed pipe":
		at = ""
	case "before push":
	case "after receive", "cleanup":
		// The remote already has the branch but the local Git process
		// hasn't yet returned. Ctrl-C goes to the whole foreground group.
		hook := fmt.Sprintf("#!/bin/sh\nkill -INT -%d\n", os.Getpid())
		if scenario == "cleanup" {
			hook = fmt.Sprintf("#!/bin/sh\nread before after ref\ncase $after in 0000000000000000000000000000000000000000) kill -INT -%d ;; esac\n", os.Getpid())
		}
		if err := os.WriteFile(filepath.Join(r.bare, "hooks/post-receive"), []byte(hook), 0755); err != nil {
			t.Fatal(err)
		}
		at = ""
	case "during discovery", "discovery response", "missing run":
		at += "/actions/runs"
	case "queued":
		at += "/actions/runs/24/jobs"
	case "window read", "window retry":
		at += "/actions/jobs/56/steps/6/logs"
	case "final window":
		at += "/actions/jobs/56/steps/130/logs"
	case "log download":
		at += "/actions/jobs/56/steps/3/logs"
	case "after output":
		a.exit = 7
		at += "/check-runs/56/annotations"
	case "known run", "unconfirmed request", "hangup", "terminate":
		at += "/actions/runs/24"
		if scenario == "hangup" {
			sig = syscall.SIGHUP
		} else if scenario == "terminate" {
			sig = syscall.SIGTERM
		}
	default:
		t.Fatalf("unknown signal scenario %q", scenario)
	}
	signalled := false
	clock := &interruptClock{testClock: a.clock}
	sendSignal := func(ctx context.Context) {
		if signalled {
			t.Fatal("waited again after Ctrl-C")
		}
		signalled = true
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("signal did not stop %s", scenario)
		}
	}
	var cancelAt time.Time
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if !cancelAt.IsZero() {
			t.Fatalf("unexpected request after cancel: %s %s", req.Method, req.URL)
		}
		if scenario == "after receive" && req.URL.Path == base+"/actions/runs" {
			signalled = true // The post-receive hook already sent Ctrl-C.
		}
		if scenario == "missing run" && req.URL.Path == at {
			elapsed := a.clock.Now().Sub(a.start)
			if elapsed > 2*time.Minute {
				t.Fatal("Ctrl-C restarted the discovery deadline")
			}
			if elapsed < 119*time.Second || signalled {
				return response(200, `{"workflow_runs":[]}`), nil
			}
		}
		if !signalled && req.URL.Path == at {
			if scenario == "discovery response" {
				// The run finishes before the first listing comes back.
				a.clock.Sleep(12 * time.Second)
			}
			if scenario == "after output" {
				// Cleanup must warn if someone has moved the completed branch.
				r.remote("update-ref", "refs/heads/"+a.ref, r.remote("rev-parse", "main"), a.sha)
			}
			switch scenario {
			case "window read", "final window":
				res := response(200, stamp+"::stop-commands::***\n"+stamp+"partial")
				res.Body = io.NopCloser(io.MultiReader(res.Body, interruptRead(func() { sendSignal(req.Context()) })))
				return res, nil
			case "window retry":
				clock.onWait = sendSignal
				return response(404, ""), nil
			}
			sendSignal(req.Context())
			if scenario == "queued" || scenario == "discovery response" {
				// The response made it back as Ctrl-C arrived.
				return a.RoundTrip(req)
			}
			return nil, req.Context().Err()
		}
		if req.Method == "POST" && req.URL.String() == "https://api.github.com"+base+"/actions/runs/24/cancel" {
			if sig != syscall.SIGINT || !signalled || req.Context().Err() != nil || a.clock.Now().Sub(a.start) < 2*time.Second {
				t.Fatal("expected a fresh cancel request for the matching run")
			}
			cancelAt = a.clock.Now()
			if scenario == "known run" {
				return response(409, `{"message":"Cannot cancel a workflow run that is completed."}`), nil
			}
			if scenario == "unconfirmed request" {
				return nil, io.ErrUnexpectedEOF
			}
			return response(202, ""), nil
		}
		discovering := (scenario == "after receive" || scenario == "during discovery") && req.URL.Path == base+"/actions/runs"
		if signalled && !discovering {
			t.Fatalf("unexpected request after Ctrl-C: %s %s", req.Method, req.URL)
		}
		if scenario == "window read" || scenario == "window retry" || scenario == "final window" {
			w := windowRun{actions: a, windows: []windowLog{
				{10 * time.Second, windowBody(stamp + "shown\n")},
				{10 * time.Second, windowBody(stamp + "later\n")},
				{10 * time.Second, windowBody("")},
			}}
			if scenario == "final window" {
				w.windows, w.cancelled, w.rest = w.windows[:1], true, windowBody("")
			}
			return w.RoundTrip(req)
		}
		return a.RoundTrip(req)
	})
	code := run([]string{"--", "sleep", "60"}, r.dir, os.Stdout, os.Stderr, transport, clock)
	cancelled := !cancelAt.IsZero()
	if cancelled && !a.clock.Now().Equal(cancelAt) {
		t.Fatal("waited after the cancellation request")
	}
	switch scenario {
	case "missing run":
		if cancelled || a.clock.Now().Sub(a.start) != 2*time.Minute {
			t.Fatal("expected discovery to end at two minutes without sending a cancellation request")
		}
	case "before push", "log download", "after output", "discovery response", "cleanup", "closed pipe", "final window":
		if cancelled {
			t.Fatal("sent a cancellation without an active run")
		}
	default:
		if !cancelled {
			t.Fatal("no cancellation request")
		}
	}
	if !t.Failed() {
		os.Exit(code)
	}
}

func TestCtrlCWithNoMatchingRunKeepsTheDiscoveryDeadline(t *testing.T) {
	r := newRepo(t)
	got := signalCommand(t, r, "missing run")
	if got.code != 130 || got.out != "" {
		t.Fatalf("Ctrl-C with no matching run, got %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "could not request cancellation", "no matching run within 2 minutes of the push",
		"Actions may be disabled", "workflow run limit")
	excludes(t, got.err, "https://", "/actions/runs/")
	if r.remote("for-each-ref", "refs/heads/offload/") == "" {
		t.Error("removed the branch without finding a completed run")
	}
}

func TestCtrlCBeforePushLeavesBothRepositoriesAlone(t *testing.T) {
	r := newRepo(t)
	r.write("script", "staged")
	r.git("add", "script")
	r.write("script", "edited")
	r.write("untracked", "new")
	before := r.userState()
	refs, objects := r.remote("for-each-ref"), r.remote("count-objects", "-v")
	got := signalCommand(t, r, "before push")
	if got.code != 130 || got.out != "" {
		t.Fatalf("Ctrl-C before push, got %+v", got)
	}
	contains(t, got.err, "cancelled", "nothing was sent")
	excludes(t, got.err, "https://", "/actions/runs/")
	r.checkUserState(before)
	if refs != r.remote("for-each-ref") || objects != r.remote("count-objects", "-v") {
		t.Error("Ctrl-C before push sent data to the remote")
	}
}

func TestCtrlCAfterPushCancelsOnlyTheMatchingRun(t *testing.T) {
	const accepted = "GitHub accepted the cancellation request"
	const rejected = "GitHub rejected the cancellation request (HTTP 409)"
	for _, tc := range []struct {
		when, lastLine string
		completed      bool
	}{
		{"after receive", accepted, false},
		{"during discovery", accepted, false},
		{"discovery response", "interrupted, run already completed", true},
		{"queued", accepted, false},
		{"known run", rejected, false},
		{"unconfirmed request", "could not confirm the cancellation request", false},
		{"log download", "already completed", true},
	} {
		t.Run(tc.when, func(t *testing.T) {
			r := newRepo(t)
			got := signalCommand(t, r, tc.when)
			if got.code != 130 || got.out != "" {
				t.Fatalf("Ctrl-C after push, got %+v", got)
			}
			excludes(t, got.err, "exit 130", "cancelled", "no result", "nothing was sent", "could not delete", "api.github.com")
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			last := lines[len(lines)-1]
			offload, _, _ := strings.Cut(lines[0], ":")
			contains(t, last, offload+":", tc.lastLine, "https://github.com/zeroae/example/actions/runs/24")

			branch := r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
			if tc.completed {
				if branch != "" {
					t.Error("left the completed Offload branch behind")
				}
			} else {
				id, ok := strings.CutPrefix(branch, "offload/")
				if !ok || id == "" {
					t.Fatalf("expected a running Offload branch, got %q", branch)
				}
				contains(t, last, "offload "+id)
			}
		})
	}
}

func TestCtrlCAfterOutputKeepsTheRunOnTheLastLineDespiteACleanupWarning(t *testing.T) {
	r := newRepo(t)
	got := signalCommand(t, r, "after output")
	if got.code != 130 || got.out != "Process completed with exit code 3.\nstderr\n" {
		t.Fatalf("Ctrl-C after output, got %+v", got)
	}
	branch := r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
	if branch == "" || r.remote("rev-parse", branch) != r.remote("rev-parse", "main") {
		t.Fatal("cleanup changed the replacement branch")
	}
	contains(t, got.err, "could not delete "+branch)
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "offload "+strings.TrimPrefix(branch, "offload/"),
		"interrupted, run already completed", "https://github.com/zeroae/example/actions/runs/24")
}

func TestHangupAndTerminationLeaveTheOffloadRunning(t *testing.T) {
	for _, scenario := range []string{"hangup", "terminate"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRepo(t)
			got := signalCommand(t, r, scenario)
			if got.code != -1 || got.out != "" {
				t.Fatalf("expected termination by signal, got %+v", got)
			}
			contains(t, got.err, "https://github.com/zeroae/example/actions/runs/24")
			excludes(t, got.err, "cancel")
			if r.remote("for-each-ref", "refs/heads/offload/") == "" {
				t.Error("deleted the branch of a running Offload")
			}
		})
	}
}

func TestHelpExplainsInterruptsAndTheGhExitCode(t *testing.T) {
	got := invoke(t.TempDir(), nil, &testClock{}, "--help")
	if got.code != 0 || got.err != "" {
		t.Fatalf("--help, got %+v", got)
	}
	text := strings.Join(strings.Fields(got.out), " ")
	contains(t, text, "Ctrl-C", "before the push", "cancellation request", "exit 130",
		"open window", "up to a minute of output", "last line on stderr", "GitHub run",
		"job log", "terminal", "local time limit", "gh may exit first", "shell", "prompt")
}

func TestCtrlCDuringCleanupKeepsTheCompletedResult(t *testing.T) {
	r := newRepo(t)
	got := signalCommand(t, r, "cleanup")
	if got.code != 0 || got.out != "hello\n" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("got %+v", got)
	}
	excludes(t, got.err, "cancel")
	contains(t, got.err, "exit 0 after")
}

func TestClosedStdoutStillDeletesCompletedBranch(t *testing.T) {
	r := newRepo(t)
	got := signalCommand(t, r, "closed pipe")
	if got.code != 125 || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "no result", "broken pipe")
	excludes(t, got.err, "cancel")
}

func TestCtrlCDuringFinalWindowKeepsShownLines(t *testing.T) {
	r := newRepo(t)
	got := signalCommand(t, r, "final window")
	if got.code != 130 || got.out != "shown\n" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "interrupted, run already completed")
	excludes(t, got.err, "output may be incomplete")
}

func TestCtrlCDuringWindowReadOrRetryKeepsShownLines(t *testing.T) {
	for _, scenario := range []string{"window read", "window retry"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRepo(t)
			got := signalCommand(t, r, scenario)
			if got.code != 130 || got.out != "shown\n" {
				t.Fatalf("got %+v", got)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], "GitHub accepted the cancellation request", "https://github.com/zeroae/example/actions/runs/24")
			excludes(t, got.err, "exit 130", "no result", "output may be incomplete")
			if r.remote("for-each-ref", "refs/heads/offload/") == "" {
				t.Fatal("deleted the active Offload branch")
			}
		})
	}
}
