package main

import (
	"bytes"
	"context"
	"fmt"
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
	case "during discovery", "missing run":
		at += "/actions/runs"
	case "queued":
		at += "/actions/runs/24/jobs"
	case "log download":
		at += "/actions/jobs/56/steps/3/logs"
	case "known run", "hangup", "terminate":
		at += "/actions/runs/24"
		if scenario == "hangup" {
			sig = syscall.SIGHUP
		} else if scenario == "terminate" {
			sig = syscall.SIGTERM
		}
	default:
		t.Fatalf("unknown signal scenario %q", scenario)
	}
	signalled, cancelled := scenario == "after receive", false
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if cancelled {
			t.Fatalf("unexpected request after cancel: %s %s", req.Method, req.URL)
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
			signalled = true
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-req.Context().Done():
			case <-time.After(3 * time.Second):
				t.Fatalf("signal did not stop %s", req.URL.Path)
			}
			if scenario == "queued" {
				// The queued response made it back as Ctrl-C arrived.
				return a.RoundTrip(req)
			}
			return nil, req.Context().Err()
		}
		if req.Method == "POST" && req.URL.String() == "https://api.github.com"+base+"/actions/runs/24/cancel" {
			if sig != syscall.SIGINT || !signalled || req.Context().Err() != nil || a.clock.Now().Sub(a.start) < 2*time.Second {
				t.Fatal("expected a fresh cancel request for the matching run")
			}
			cancelled = true
			if scenario == "known run" {
				return response(409, `{"message":"Cannot cancel a workflow run that is completed."}`), nil
			}
			return response(202, ""), nil
		}
		if signalled && scenario != "after receive" && (scenario != "during discovery" || req.URL.Path != at) {
			t.Fatalf("unexpected request after Ctrl-C: %s %s", req.Method, req.URL)
		}
		return a.RoundTrip(req)
	})
	code := run([]string{"--", "sleep", "60"}, r.dir, os.Stdout, os.Stderr, transport, a.clock)
	if scenario == "missing run" {
		if cancelled || a.clock.Now().Sub(a.start) != 2*time.Minute {
			t.Fatal("expected discovery to end at two minutes without sending a cancellation request")
		}
	} else if scenario == "log download" || scenario == "cleanup" || scenario == "closed pipe" {
		if cancelled {
			t.Fatal("sent a cancellation after completion")
		}
	} else if scenario != "before push" && !cancelled {
		t.Fatal("no cancellation request")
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
	contains(t, got.err, "could not request cancellation", "no matching run")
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
		{"queued", accepted, false},
		{"known run", rejected, false},
		{"log download", "already completed", true},
	} {
		t.Run(tc.when, func(t *testing.T) {
			r := newRepo(t)
			got := signalCommand(t, r, tc.when)
			if got.code != 130 || got.out != "" {
				t.Fatalf("Ctrl-C after push, got %+v", got)
			}
			contains(t, got.err, "https://github.com/zeroae/example/actions/runs/24")
			excludes(t, got.err, "exit 130", "cancelled", "no result", "nothing was sent", "could not delete")
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			last := lines[len(lines)-1]
			contains(t, last, tc.lastLine)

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
		"terminal", "local time limit", "gh may exit first", "shell", "prompt", "last line")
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
