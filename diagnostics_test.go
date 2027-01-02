package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestPushWithoutWorkflowScopeExplainsHowToRefresh(t *testing.T) {
	r := newRepo(t)
	hook := filepath.Join(r.bare, "hooks", "pre-receive")
	body := "#!/bin/sh\necho 'refusing to allow an OAuth App to create or update workflow `.github/workflows/gh-offload.yml` without `workflow` scope' >&2\nexit 1\n"
	if err := os.WriteFile(hook, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	got := invoke(r.dir, r.transport, &testClock{}, "--", "true")
	if got.code != 125 || got.out != "" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("refused push, got %+v", got)
	}
	contains(t, strings.TrimSpace(got.err), "no result", "workflow", "gh auth refresh -s workflow")
}

func TestMissingRunTimesOutTwoMinutesAfterPush(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	var pushed time.Time
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/zeroae/example":
			a.clock.Sleep(45 * time.Second)
			return r.transport.RoundTrip(req)
		case "/repos/zeroae/example/actions/runs":
			if pushed.IsZero() {
				pushed = a.clock.Now()
				ref := r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
				a.sha = r.remote("rev-parse", ref)
				// Later successful listings supersede this temporary failure.
				return nil, errGHAuth
			}
			if a.clock.Now().Sub(pushed) > 2*time.Minute {
				t.Fatal("still searching after two minutes")
			}
			return response(200, fmt.Sprintf(`{"workflow_runs":[
				{"id":21,"head_sha":"other","event":"push","path":".github/workflows/gh-offload.yml"},
				{"id":22,"head_sha":%[1]q,"event":"push","path":"another.yml"},
				{"id":23,"head_sha":%[1]q,"event":"workflow_dispatch","path":".github/workflows/gh-offload.yml"}]}`, a.sha)), nil
		}
		t.Fatalf("unexpected request %s", req.URL)
		return nil, nil
	})
	got := invoke(r.dir, transport, a.clock, "--", "true")
	if got.code != 125 || got.out != "" || a.clock.Now().Sub(pushed) != 2*time.Minute {
		t.Fatalf("after %s, got %+v", a.clock.Now().Sub(pushed), got)
	}
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "no result", "no matching run", "2 minutes", "Actions", "disabled", "limit")
	excludes(t, got.err, "Ctrl-C", "started after", "gh auth status")
}

func TestDiscoveryDeadlineCutsOffLastListing(t *testing.T) {
	for _, stage := range []string{"request", "body"} {
		t.Run(stage, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			cutOff := false
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/actions/runs") {
					return a.RoundTrip(req)
				}
				left := a.start.Add(2 * time.Minute).Sub(a.clock.Now())
				if left > time.Second {
					a.clock.Sleep(300 * time.Millisecond)
					return response(200, `{"workflow_runs":[]}`), nil
				}
				cutOff = true
				a.clock.Sleep(left)
				if stage == "request" {
					return nil, context.DeadlineExceeded
				}
				res := response(200, "")
				res.Body = io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))
				return res, nil
			})
			got := invoke(r.dir, transport, a.clock, "--", "true")
			if elapsed := a.clock.Now().Sub(a.start); !cutOff || elapsed != 2*time.Minute || got.code != 125 || got.out != "" {
				t.Fatalf("after %s, got %+v", elapsed, got)
			}
			contains(t, got.err, "no result", "no matching run", "2 minutes", "Actions", "disabled", "limit")
			excludes(t, got.err, "network", "actions/runs")
		})
	}
}

func TestDiscoveryDeadlinePreservesFailureBeforeFinalRetry(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		status int
		want   string
	}{
		{"early timeout", context.DeadlineExceeded, 0, "Check the network connection"},
		{"sign-in", errGHAuth, 0, "gh auth status"},
		{"unavailable", nil, 503, "HTTP 503"},
		{"rate limit", nil, 429, "rate limit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/actions/runs") {
					return a.RoundTrip(req)
				}
				switch elapsed := a.clock.Now().Sub(a.start); {
				case elapsed < 118*time.Second:
					return response(200, `{"workflow_runs":[]}`), nil
				case elapsed < 119*time.Second:
					if tt.err != nil {
						return nil, tt.err
					}
					return response(tt.status, "raw detail"), nil
				default:
					a.clock.Sleep(2*time.Minute - elapsed)
					return nil, context.DeadlineExceeded
				}
			})
			got := invoke(r.dir, transport, a.clock, "--", "true")
			if elapsed := a.clock.Now().Sub(a.start); elapsed != 2*time.Minute || got.code != 125 || got.out != "" {
				t.Fatalf("after %s, got %+v", elapsed, got)
			}
			contains(t, got.err, "no result", "earlier listings", tt.want)
			excludes(t, got.err, "Actions may be disabled", "actions/runs", "raw detail")
		})
	}
}

type lateTimerClock struct {
	*testClock
	lateAt time.Time
}

func (c lateTimerClock) Wait(ctx context.Context, d time.Duration) error {
	if c.Now().Add(d).Equal(c.lateAt) {
		d += 2 * time.Millisecond
	}
	return c.testClock.Wait(ctx, d)
}

func TestDiscoveryKeepsAccessFailureWhenRetryWakesLate(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	deadline := a.start.Add(2 * time.Minute)
	clock := lateTimerClock{a.clock, deadline.Add(-time.Millisecond)}
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/actions/runs") {
			return a.RoundTrip(req)
		}
		elapsed := clock.Now().Sub(a.start)
		if elapsed < 112*time.Second {
			return response(200, `{"workflow_runs":[]}`), nil
		}
		if elapsed == 112*time.Second {
			clock.Sleep(time.Second - time.Millisecond)
		}
		if !clock.Now().Before(deadline) {
			t.Fatal("retried after the discovery deadline")
		}
		return nil, fmt.Errorf("raw detail: %w", errGHAuth)
	})
	got := invoke(r.dir, transport, clock, "--", "true")
	if clock.Now().Sub(deadline) != time.Millisecond || got.code != 125 || got.out != "" {
		t.Fatalf("after %s, got %+v", clock.Now().Sub(a.start), got)
	}
	contains(t, got.err, "no result", "earlier listings", "gh auth status")
	excludes(t, got.err, "Actions may be disabled", "actions/runs", "raw detail")
}

func TestDiscoveryReportsSustainedAccessFailure(t *testing.T) {
	for _, tt := range []struct {
		name          string
		err           error
		status        int
		cause, remedy string
	}{
		{"sign-in", fmt.Errorf("raw detail: %w", errGHAuth), 0, "credentials", "gh auth status"},
		{"network", fmt.Errorf("raw detail"), 0, "network", "Check the network connection"},
		{"unavailable", nil, 503, "HTTP 503", "try again"},
		{"rate limit", nil, 429, "rate limit", "reset"},
		{"quota exhausted", nil, 403, "rate limit", "reset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/actions/runs") {
					if tt.err != nil {
						return nil, tt.err
					}
					res := response(tt.status, "raw detail")
					if tt.status == 403 {
						res.Header = make(http.Header)
						res.Header.Set("X-RateLimit-Remaining", "0")
						res.Header.Set("X-RateLimit-Reset", fmt.Sprint(a.start.Add(2*time.Minute).Unix()))
					}
					return res, nil
				}
				return a.RoundTrip(req)
			})
			got := invoke(r.dir, transport, a.clock, "--", "true")
			if elapsed := a.clock.Now().Sub(a.start); elapsed != 2*time.Minute || got.code != 125 || got.out != "" {
				t.Fatalf("after %s, got %+v", elapsed, got)
			}
			if r.remote("for-each-ref", "refs/heads/offload/") == "" {
				t.Fatal("expected the branch to remain while the run's outcome is unknown")
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], "no result", tt.cause, tt.remedy)
			excludes(t, got.err, "raw detail", "actions/runs", "no matching run", "Actions may be disabled")
		})
	}
}

func TestDiscoveryReportsDeniedAccess(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/actions/runs") {
					return response(status, "raw detail"), nil
				}
				return a.RoundTrip(req)
			})
			got := invoke(r.dir, transport, a.clock, "--", "true")
			if got.code != 125 || got.out != "" || !a.clock.Now().Equal(a.start) {
				t.Fatalf("after %s, got %+v", a.clock.Now().Sub(a.start), got)
			}
			contains(t, got.err, "no result", fmt.Sprintf("HTTP %d", status), "gh auth status", "access")
			excludes(t, got.err, "raw detail", "actions/runs", "rate limit", "no matching run")
		})
	}
}

func TestUnreadableRunListDoesNotExposeResponseDetails(t *testing.T) {
	for _, body := range []string{`{"workflow_runs":[{"id":"raw detail"}]}`, `{}`} {
		r := newRepo(t)
		a := newActions(r)
		transport := roundTrip(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/actions/runs") {
				return response(200, body), nil
			}
			return a.RoundTrip(req)
		})
		got := invoke(r.dir, transport, a.clock, "--", "true")
		if got.code != 125 || got.out != "" || a.clock.Now().Sub(a.start) > 2*time.Minute {
			t.Fatalf("after %s, got %+v", a.clock.Now().Sub(a.start), got)
		}
		contains(t, got.err, "no result", "GitHub", "Check")
		excludes(t, got.err, "raw detail", "actions/runs", "unmarshal", "no matching run")
	}
}

func TestWorkflowWithNoJobsReportsRejection(t *testing.T) {
	for _, tt := range []struct{ name, checks, want string }{
		{"annotation", `{"check_runs":[{"id":48,"output":{"annotations_count":1}}]}`, "Line 12: Unexpected value."},
		{"summary", `{"check_runs":[{"id":48,"output":{"summary":"Invalid workflow file"}}]}`, "Invalid workflow file"},
		{"no details", `{"check_runs":[]}`, "before creating any jobs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/zeroae/example/actions/runs/24":
					return response(200, `{"id":24,"status":"completed","conclusion":"failure","check_suite_id":75}`), nil
				case "/repos/zeroae/example/actions/runs/24/jobs":
					return response(200, `{"total_count":0,"jobs":[]}`), nil
				case "/repos/zeroae/example/check-suites/75/check-runs":
					return response(200, tt.checks), nil
				case "/repos/zeroae/example/check-runs/48/annotations":
					return response(200, `[{"message":"The workflow is not valid.\nLine 12: Unexpected value."}]`), nil
				}
				return a.RoundTrip(req)
			})
			got := invoke(r.dir, transport, a.clock, "--", "true")
			if got.code != 125 || got.out != "" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
				t.Fatalf("completed without jobs, got %+v", got)
			}
			contains(t, got.err, "https://github.com/zeroae/example/actions/runs/24")
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], "no result", "GitHub rejected the workflow", tt.want)
		})
	}
}

// Show the run after 2s. GitHub can set started_at even for a queued job.
type queuedRun struct {
	*actions
	wait time.Duration
}

func (q *queuedRun) RoundTrip(req *http.Request) (*http.Response, error) {
	elapsed := q.clock.Now().Sub(q.start)
	if elapsed > q.wait+time.Minute {
		q.r.t.Fatal("still following after completion")
	}
	status := "queued"
	if elapsed >= q.wait+10*time.Second {
		status = "completed"
	} else if elapsed >= q.wait {
		status = "in_progress"
	}
	switch strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example") {
	case "":
		return q.r.transport.RoundTrip(req)
	case "/actions/runs":
		if elapsed < 2*time.Second {
			return response(200, `{"workflow_runs":[]}`), nil
		}
		q.ref = q.r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
		q.sha = q.r.remote("rev-parse", q.ref)
		return response(200, fmt.Sprintf(`{"workflow_runs":[{"id":24,"workflow_id":8,"head_sha":%q,"event":"push",
			"path":".github/workflows/gh-offload.yml","html_url":"https://github.com/zeroae/example/actions/runs/24","status":%q}]}`, q.sha, status)), nil
	case "/actions/runs/24":
		return response(200, fmt.Sprintf(`{"id":24,"workflow_id":8,"status":%q}`, status)), nil
	case "/actions/runs/24/jobs":
		if status == "queued" {
			return response(200, fmt.Sprintf(`{"jobs":[{"id":56,"status":"queued","started_at":%q,
				"labels":["self-hosted","ci-fargate-spot","ci-cpu-4","arm64","ci-job-24-1-piece-0"]}]}`, q.start.Format(time.RFC3339))), nil
		}
		return response(200, fmt.Sprintf(`{"jobs":[{"id":56,"status":%q,"runner_id":201,"started_at":%q,
			"steps":[{"name":"offload","number":3,"conclusion":"success"}]}]}`, status, q.start.Add(q.wait).Format(time.RFC3339))), nil
	case "/actions/jobs/56/steps/3/logs":
		return response(200, "2027-01-15T08:13:00Z hello\n"), nil
	}
	q.r.t.Fatalf("unexpected request %s", req.URL)
	return nil, nil
}

func TestQueuedPieceWarnsOnceThenStarts(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: 13 * time.Minute}
	var out, stderr bytes.Buffer
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		elapsed := q.clock.Now().Sub(q.start)
		if elapsed < 2*time.Minute {
			excludes(t, stderr.String(), "Ctrl-C")
		} else if elapsed > 2*time.Minute && !strings.Contains(stderr.String(), "Ctrl-C") {
			t.Fatalf("still no warning after %s: %s", elapsed, stderr.String())
		}
		return q.RoundTrip(req)
	})
	code := run([]string{"--", "echo", "hello"}, r.dir, &out, &stderr, transport, q.clock)
	if code != 0 || out.String() != "hello\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("wanted one waiting line, got %q", stderr.String())
	}
	contains(t, lines[2], "https://github.com/zeroae/example/actions/runs/24")
	contains(t, lines[3], "no other runs", "2 minutes", "budget", "full", "set up", "16 vCPUs", "On-Demand", "never", "Ctrl-C")
	contains(t, lines[4], "started after 13m0s")
	contains(t, lines[5], "exit 0 after")
}

func TestRunnerSetupHintChecksOtherWorkflowsInShortHistory(t *testing.T) {
	for _, tt := range []struct {
		name, job string
		likely    bool
	}{
		{"earlier queued Offload", `{"status":"queued","labels":["ci-spot"]}`, false},
		{"incomplete jobs", "", false},
		{"truncated list", `{"labels":["ubuntu-latest"]}`, false},
		{"other runners", `{"labels":["ubuntu-latest"],"runner_id":32}`, true},
		{"requests our runners", `{"labels":["self-hosted","ci-spot","ci-cpu-8","x64"],"status":"queued"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			q := &queuedRun{actions: newActions(r), wait: 3 * time.Minute}
			history := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/zeroae/example/actions/runs":
					if q.ref != "" {
						if tt.name == "truncated list" {
							return response(200, `{"total_count":3,"workflow_runs":[{"id":23},{"id":22}]}`), nil
						}
						if tt.name == "earlier queued Offload" {
							return response(200, `{"total_count":2,"workflow_runs":[{"id":24},{"id":22,"path":".github/workflows/gh-offload.yml"}]}`), nil
						}
						return response(200, `{"total_count":3,"workflow_runs":[
					{"id":24,"workflow_id":8,"event":"push","path":".github/workflows/gh-offload.yml"},
					{"id":23,"event":"push","path":".github/workflows/ci.yml"},
					{"id":22,"event":"pull_request","path":".github/workflows/test.yml"}]}`), nil
					}
				case "/repos/zeroae/example/actions/runs/23/jobs":
					return response(200, `{"jobs":[{"labels":["self-hosted","arm64","other"],"runner_id":31}]}`), nil
				case "/repos/zeroae/example/actions/runs/22/jobs":
					if tt.job == "" {
						return response(200, `{}`), nil
					}
					return response(200, `{"jobs":[`+tt.job+`]}`), nil
				}
				return q.RoundTrip(req)
			})
			got := invoke(r.dir, history, q.clock, "--", "echo", "hello")
			if got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			contains(t, got.err, "set up", "Ctrl-C")
			if tt.likely {
				contains(t, got.err, "likely", "2 other runs", "no earlier Offload")
			} else {
				excludes(t, got.err, "likely")
			}
		})
	}
}

func TestRunnerSetupHintChecksEarlierOffloadsBeyondRecentRuns(t *testing.T) {
	for _, tt := range []struct{ name, earlierJob, want string }{
		{"got a machine", `{"status":"completed","conclusion":"failure","runner_id":15}`, "earlier Offload got a machine"},
		{"passed", `{"status":"completed","conclusion":"success","started_at":"2027-01-10T08:00:00Z"}`, "earlier Offload got a machine"},
		{"incomplete", "", "Could not check"},
		{"never started", `{"status":"completed","conclusion":"cancelled","runner_id":0,"labels":["self-hosted","ci-spot"]}`, "likely"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			q := &queuedRun{actions: newActions(r), wait: 3 * time.Minute}
			recent := []string{`{"id":24,"workflow_id":8,"event":"push","path":".github/workflows/gh-offload.yml"}`}
			for i := range 30 {
				recent = append(recent, fmt.Sprintf(`{"id":%d,"workflow_id":9,"path":".github/workflows/tests.yml"}`, 100+i))
			}
			history := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/zeroae/example/actions/runs":
					if q.ref != "" {
						return response(200, `{"total_count":32,"workflow_runs":[`+strings.Join(recent, ",")+`]}`), nil
					}
				case "/repos/zeroae/example/actions/workflows/8/runs":
					if tt.name == "incomplete" {
						return response(200, `{"total_count":102,"workflow_runs":[]}`), nil
					}
					return response(200, `{"total_count":2,"workflow_runs":[{"id":24},{"id":10,"event":"push","path":".github/workflows/gh-offload.yml"}]}`), nil
				case "/repos/zeroae/example/actions/runs/10/jobs":
					return response(200, `{"jobs":[`+tt.earlierJob+`]}`), nil
				default:
					if strings.HasSuffix(req.URL.Path, "/jobs") && strings.Contains(req.URL.Path, "/runs/1") {
						q.clock.Sleep(200 * time.Millisecond)
						return response(200, `{"jobs":[{"labels":["ubuntu-latest"]}]}`), nil
					}
				}
				return q.RoundTrip(req)
			})
			got := invoke(r.dir, history, q.clock, "--", "echo", "hello")
			if got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			contains(t, got.err, "set up", "Ctrl-C", tt.want)
			if tt.want != "likely" {
				excludes(t, got.err, "likely")
			} else {
				contains(t, got.err, "30 other runs")
			}
		})
	}
}

func TestGitHubDropsQueuedJobAfter24Hours(t *testing.T) {
	for _, jobs := range []string{
		`{"jobs":[{"id":56,"status":"completed","conclusion":"cancelled","runner_id":0,"started_at":"2027-01-15T08:00:00Z","steps":[]}]}`,
		`{"jobs":[]}`,
	} {
		r := newRepo(t)
		q := &queuedRun{actions: newActions(r), wait: 24 * time.Hour}
		transport := roundTrip(func(req *http.Request) (*http.Response, error) {
			elapsed := q.clock.Now().Sub(q.start)
			if req.URL.Path == "/repos/zeroae/example/actions/runs/24" && elapsed >= 15*time.Minute {
				q.clock.Sleep(24*time.Hour - elapsed)
				return response(200, `{"id":24,"status":"completed","conclusion":"cancelled"}`), nil
			}
			if req.URL.Path == "/repos/zeroae/example/actions/runs/24/jobs" && elapsed >= 24*time.Hour {
				return response(200, jobs), nil
			}
			return q.RoundTrip(req)
		})
		got := invoke(r.dir, transport, q.clock, "--", "true")
		if got.code != 125 || got.out != "" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
			t.Fatalf("expired queue, got %+v", got)
		}
		lines := strings.Split(strings.TrimSpace(got.err), "\n")
		contains(t, lines[len(lines)-1], "no result", "queued", "24 hours")
		excludes(t, got.err, "started after", "exit 125", "rejected")
	}
}

func TestHelpExplainsWaitingAndMissingResults(t *testing.T) {
	got := invoke(t.TempDir(), nil, &testClock{}, "--help")
	if got.code != 0 || got.err != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.out, "gh auth refresh -s workflow", "2 minutes", "no matching run", "without jobs",
		"warns once", "Ctrl-C", "24 hours", "no result", "125")
}

func TestStartJustBeforeTwoMinutesThenCheckoutFails(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: 119 * time.Second}
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/24/jobs") && q.clock.Now().Sub(q.start) >= 129*time.Second {
			return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"failure","runner_id":201,
				"steps":[{"name":"Run actions/checkout@v4","number":2,"conclusion":"failure"},
				{"name":"offload","number":3,"conclusion":"skipped"}]}]}`), nil
		}
		return q.RoundTrip(req)
	})
	got := invoke(r.dir, transport, q.clock, "--", "true")
	if got.code != 125 || got.out != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "started after 1m59s")
	excludes(t, got.err, "Ctrl-C", "budget")
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "no result", "checkout")
}

func TestRunnerHistoryIncludesLargeWorkflowsAndHandlesMissingJobs(t *testing.T) {
	for _, status := range []int{200, 403, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			r := newRepo(t)
			q := &queuedRun{actions: newActions(r), wait: 3 * time.Minute}
			var resume time.Time
			history := roundTrip(func(req *http.Request) (*http.Response, error) {
				if q.clock.Now().Before(resume) {
					t.Fatal("polled before history rate limit reset")
				}
				switch req.URL.Path {
				case "/repos/zeroae/example/actions/runs":
					if q.ref != "" {
						return response(200, `{"total_count":2,"workflow_runs":[{"id":24},{"id":23}]}`), nil
					}
				case "/repos/zeroae/example/actions/runs/23/jobs":
					if req.URL.Query().Get("page") == "2" {
						if status == 429 {
							resume = q.clock.Now().Add(90 * time.Second)
							res := response(429, "")
							res.Header = http.Header{"Retry-After": {"90"}}
							return res, nil
						}
						return response(status, `{"total_count":101,"jobs":[{"labels":["self-hosted","ci-fargate","ci-job-23-1-build"]}]}`), nil
					}
					other := strings.Repeat(`{"labels":["ubuntu-latest"]},`, 100)
					return response(200, `{"total_count":101,"jobs":[`+strings.TrimSuffix(other, ",")+`]}`), nil
				}
				return q.RoundTrip(req)
			})
			got := invoke(r.dir, history, q.clock, "--", "echo", "hello")
			if got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			contains(t, got.err, "Ctrl-C", "set up")
			excludes(t, got.err, "likely")
			if status == 200 {
				contains(t, got.err, "1 other run.")
			} else {
				contains(t, got.err, "Could not check")
			}
		})
	}
}

func TestRejectedPushReportsRemedyWithoutRemoteDetails(t *testing.T) {
	r := newRepo(t)
	hook := filepath.Join(r.bare, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho private-detail >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	got := invoke(r.dir, r.transport, &testClock{}, "--", "true")
	contains(t, got.err, "origin", "rejected", "rules")
	excludes(t, got.err, "private-detail", r.bare, originURL)
}

func TestDiscoveryRetryCannotExtendTwoMinuteDeadline(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/actions/runs") {
			if a.clock.Now().Sub(a.start) >= 119*time.Second {
				res := response(429, "")
				res.Header = http.Header{"Retry-After": {"30"}}
				return res, nil
			}
			return response(200, `{"workflow_runs":[]}`), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "true")
	if got.code != 125 || got.out != "" || a.clock.Now().Sub(a.start) != 2*time.Minute {
		t.Fatalf("at %s: %+v", a.clock.Now().Sub(a.start), got)
	}
	contains(t, got.err, "no matching run", "rate limit", "reset")
	excludes(t, got.err, "actions/runs", "Actions may be disabled")
}

func TestLongQueueRespectsWarningAndRequestBudget(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: time.Hour}
	var out, stderr bytes.Buffer
	var requests int
	var limited bool
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		elapsed := q.clock.Now().Sub(q.start)
		if elapsed > 2*time.Minute && !strings.Contains(stderr.String(), "Ctrl-C") {
			t.Fatalf("warning delayed until %s", elapsed)
		}
		if elapsed >= 105*time.Second && !limited && strings.HasSuffix(req.URL.Path, "/runs/24") {
			limited = true
			res := response(429, "")
			res.Header = http.Header{"Retry-After": {"30"}}
			return res, nil
		}
		return q.RoundTrip(req)
	})
	code := run([]string{"--", "echo", "hello"}, r.dir, &out, &stderr, transport, q.clock)
	if code != 0 || out.String() != "hello\n" || requests > 600 || strings.Count(stderr.String(), "Ctrl-C") != 1 {
		t.Fatalf("%d requests, exit %d, stderr %s", requests, code, stderr.String())
	}
}

func TestRunListedAtDiscoveryDeadline(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: 119 * time.Second}
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/actions/runs") {
			elapsed := q.clock.Now().Sub(q.start)
			if elapsed < 119*time.Second {
				return response(200, `{"workflow_runs":[]}`), nil
			}
			q.clock.Sleep(time.Second)
		}
		return q.RoundTrip(req)
	})
	got := invoke(r.dir, transport, q.clock, "--", "true")
	if got.code != 0 || got.out != "hello\n" {
		t.Fatalf("got %+v", got)
	}
	excludes(t, got.err, "Ctrl-C")
}

func TestRateLimitsDuringDiscoveryAndFollowing(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: 3 * time.Minute}
	var resume time.Time
	var out, stderr bytes.Buffer
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if q.clock.Now().Before(resume) {
			t.Fatalf("requested %s before rate limit reset", req.URL.Path)
		}
		if resume.IsZero() && strings.HasSuffix(req.URL.Path, "/actions/runs") {
			resume = q.start.Add(90 * time.Second)
			res := response(429, "")
			res.Header = http.Header{"Retry-After": {"90"}}
			return res, nil
		}
		if resume == q.start.Add(90*time.Second) && strings.HasSuffix(req.URL.Path, "/24/jobs") {
			resume = q.start.Add(q.wait)
			res := response(403, "")
			res.Header = make(http.Header)
			res.Header.Set("X-RateLimit-Remaining", "0")
			res.Header.Set("X-RateLimit-Reset", fmt.Sprint(resume.Unix()))
			return res, nil
		}
		return q.RoundTrip(req)
	})
	code := run([]string{"--", "true"}, r.dir, &out, &stderr, transport, q.clock)
	if code != 0 || out.String() != "hello\n" || strings.Count(stderr.String(), "Ctrl-C") != 1 {
		t.Fatalf("exit %d, output %q, stderr %q", code, out.String(), stderr.String())
	}
	excludes(t, stderr.String(), "likely")
}

func TestSlowQueuePollCannotHideWarning(t *testing.T) {
	for _, suffix := range []string{"/runs/24", "/runs/24/jobs"} {
		t.Run(suffix, func(t *testing.T) {
			r := newRepo(t)
			q := &queuedRun{actions: newActions(r), wait: 125 * time.Second}
			var out, stderr bytes.Buffer
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				elapsed := q.clock.Now().Sub(q.start)
				if elapsed > 2*time.Minute && !strings.Contains(stderr.String(), "Ctrl-C") {
					t.Fatalf("warning delayed until %s", elapsed)
				}
				if strings.HasSuffix(req.URL.Path, suffix) && elapsed >= 105*time.Second && elapsed < 2*time.Minute {
					// A 25s read would finish after the Piece starts.
					if deadline, ok := req.Context().Deadline(); ok && time.Until(deadline) <= 2*time.Minute-elapsed {
						q.clock.Sleep(2*time.Minute - elapsed)
						return nil, context.DeadlineExceeded
					}
					q.clock.Sleep(25 * time.Second)
				}
				return q.RoundTrip(req)
			})
			code := run([]string{"--", "true"}, r.dir, &out, &stderr, transport, q.clock)
			if code != 0 || out.String() != "hello\n" || strings.Count(stderr.String(), "Ctrl-C") != 1 {
				t.Fatalf("exit %d, output %q, stderr %q", code, out.String(), stderr.String())
			}
			contains(t, stderr.String(), "started after 2m5s")
		})
	}
}

func TestSlowJobsReadAfterQueueEndsBeforeTwoMinutes(t *testing.T) {
	// The run is completed or in progress when the slow jobs read begins.
	for _, tt := range []struct {
		wait, latency, jobsLatency time.Duration
		history                    int
	}{
		{107 * time.Second, 600 * time.Millisecond, 4 * time.Second, 0},
		{110 * time.Second, 600 * time.Millisecond, 600 * time.Millisecond, 0},
		{110 * time.Second, 1200 * time.Millisecond, 4 * time.Second, 0},
		{116 * time.Second, 1100 * time.Millisecond, 1100 * time.Millisecond, 30},
	} {
		t.Run(tt.wait.String()+"/"+tt.latency.String(), func(t *testing.T) {
			r := newRepo(t)
			q := &queuedRun{actions: newActions(r), wait: tt.wait}
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "/actions/") {
					latency := tt.latency
					if strings.HasSuffix(req.URL.Path, "/24/jobs") && q.clock.Now().Sub(q.start) >= tt.wait {
						latency = tt.jobsLatency
					}
					if deadline, ok := req.Context().Deadline(); ok && time.Until(deadline) < latency {
						q.clock.Sleep(time.Until(deadline))
						return nil, context.DeadlineExceeded
					}
					q.clock.Sleep(latency)
				}
				if tt.history > 0 && q.ref != "" && strings.HasSuffix(req.URL.Path, "/actions/runs") {
					recent := []string{`{"id":24}`}
					for i := range tt.history {
						recent = append(recent, fmt.Sprintf(`{"id":%d}`, 100+i))
					}
					return response(200, `{"total_count":31,"workflow_runs":[`+strings.Join(recent, ",")+`]}`), nil
				}
				if req.URL.Query().Get("filter") == "all" {
					return response(200, `{"jobs":[{"labels":["ubuntu-latest"]}]}`), nil
				}
				return q.RoundTrip(req)
			})
			got := invoke(r.dir, transport, q.clock, "--", "true")
			if got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			contains(t, got.err, "started after "+tt.wait.String())
			excludes(t, got.err, "Still waiting")
		})
	}
}

func TestQueuedPieceWarnsDuringJobsRetryInRunningWorkflow(t *testing.T) {
	r := newRepo(t)
	q := &queuedRun{actions: newActions(r), wait: 4 * time.Minute}
	var out, stderr bytes.Buffer
	var resume time.Time
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		elapsed := q.clock.Now().Sub(q.start)
		if q.clock.Now().Before(resume) {
			t.Fatal("polled before Retry-After elapsed")
		}
		if elapsed < 2*time.Minute {
			excludes(t, stderr.String(), "Still waiting")
		} else if !strings.Contains(stderr.String(), "Still waiting") {
			t.Fatalf("no warning before retry at %s", elapsed)
		}
		if elapsed >= 117*time.Second && resume.IsZero() {
			if strings.HasSuffix(req.URL.Path, "/runs/24") {
				return response(200, `{"id":24,"status":"in_progress"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/24/jobs") {
				resume = q.clock.Now().Add(90 * time.Second)
				res := response(429, "")
				res.Header = http.Header{"Retry-After": {"90"}}
				return res, nil
			}
		}
		return q.RoundTrip(req)
	})
	code := run([]string{"--", "true"}, r.dir, &out, &stderr, transport, q.clock)
	if resume.IsZero() || code != 0 || out.String() != "hello\n" || strings.Count(stderr.String(), "Still waiting") != 1 {
		t.Fatalf("exit %d, output %q, stderr %q", code, out.String(), stderr.String())
	}
}
