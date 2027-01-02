package main

import (
	"encoding/json"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChooseRunner(t *testing.T) {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	for _, tc := range []struct {
		flags, machine, capacity, cpu, arch string
		timeout                             int
	}{
		{"--capacity spot", "spot (4 vCPUs, " + arch + ")", "ci-spot", "ci-cpu-4", arch, 110},
		{"--cpu=2 --capacity=fargate --arch arm64 --timeout 1", "fargate (2 vCPUs, arm64)", "ci-fargate", "ci-cpu-2", "arm64", 1},
		{"--capacity ondemand --arch=x64 --cpu 8 --timeout=25", "ondemand (8 vCPUs, x64)", "ci-ondemand", "ci-cpu-8", "x64", 25},
		{"--cpu 16 --capacity fargate-spot", "fargate-spot (16 vCPUs, " + arch + ")", "ci-fargate-spot", "ci-cpu-16", arch, 110},
		{"--cpu 4 --arch x64 --timeout 110", "fargate-spot (4 vCPUs, x64)", "ci-fargate-spot", "ci-cpu-4", "x64", 110},
	} {
		t.Run(tc.flags, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			args := append(strings.Fields(tc.flags), "--env", "FIRST=with spaces", "--env=SECOND=a=b", "--", "echo", "hello")
			got := invoke(r.dir, a, a.clock, args...)
			if got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			first, _, _ := strings.Cut(got.err, "\n")
			contains(t, first, "on "+tc.machine)

			var workflow struct {
				Jobs map[string]struct {
					Labels  []string `json:"runs-on"`
					Timeout int      `json:"timeout-minutes"`
					Steps   []struct{ Env map[string]string }
				}
			}
			body := r.remote("show", a.sha+":.github/workflows/gh-offload.yml")
			if err := json.Unmarshal([]byte(body), &workflow); err != nil {
				t.Fatal(err)
			}
			want := []string{"self-hosted", tc.capacity, tc.cpu, tc.arch,
				"ci-job-${{ github.run_id }}-${{ github.run_attempt }}-piece-${{ strategy.job-index }}"}
			piece := workflow.Jobs["piece"]
			if !slices.Equal(piece.Labels, want) {
				t.Errorf("runner labels %q, want %q", piece.Labels, want)
			}
			if piece.Timeout != tc.timeout {
				t.Errorf("job limit %d minutes, want %d", piece.Timeout, tc.timeout)
			}
			if env := piece.Steps[len(piece.Steps)-1].Env; env["FIRST"] != "with spaces" || env["SECOND"] != "a=b" {
				t.Errorf("command environment %q", env)
			}
		})
	}
}

func TestRefuseUnknownMachineBeforePush(t *testing.T) {
	for _, tc := range []struct{ flag, invalid, choices string }{
		{"--capacity", "ec2", "fargate-spot, spot, fargate or ondemand"},
		{"--cpu", "3", "2, 4, 8 or 16"},
		{"--arch", "amd64", "x64 or arm64"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			r := newRepo(t)
			contains(t, r.refused(tc.flag, tc.invalid, "--", "true"), tc.flag, tc.choices)
			contains(t, r.refused(tc.flag, "--", "true"), tc.flag, tc.choices)
		})
	}
}

func TestRefuseInvalidTimeLimitBeforePush(t *testing.T) {
	for _, value := range []string{"0", "-1", "111", "1.5", "2m", ""} {
		t.Run(value, func(t *testing.T) {
			r := newRepo(t)
			msg := r.refused("--timeout="+value, "--", "true")
			contains(t, msg, "--timeout", "whole number of minutes", "1 to 110")
		})
	}
}

func runWithJobTimeout(t *testing.T, logStatus int) result {
	t.Helper()
	r := newRepo(t)
	a := newActions(r)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		elapsed := a.clock.Now().Sub(a.start)
		if elapsed >= 12*time.Second {
			switch strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example") {
			case "/actions/runs/24":
				if elapsed < 65*time.Second {
					return response(200, `{"id":24,"status":"in_progress"}`), nil
				}
				return response(200, `{"id":24,"status":"completed","conclusion":"failure"}`), nil
			case "/actions/runs/24/jobs":
				if elapsed < 65*time.Second {
					return response(200, `{"jobs":[{"id":56,"status":"in_progress","started_at":"2027-01-15T08:00:05Z"}]}`), nil
				}
				return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"timed_out","steps":[
					{"number":2,"name":"Run actions/checkout@v4","conclusion":"success"},
					{"number":3,"name":"offload","conclusion":"cancelled"}]}]}`), nil
			case "/actions/jobs/56/steps/3/logs":
				if logStatus != 200 {
					return response(logStatus, `{"message":"Not Found"}`), nil
				}
				return response(200, "2027-01-15T08:00:06Z working\n2027-01-15T08:01:05Z ##[error]The operation was canceled.\n"), nil
			case "/check-runs/56/annotations":
				return response(200, `[{"message":"The operation was canceled."}]`), nil
			}
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--timeout", "1", "--", "sh", "-c", "echo working; sleep 120")
	if branches := r.remote("for-each-ref", "refs/heads/offload/"); branches != "" {
		t.Errorf("completed branch left behind: %s", branches)
	}
	return got
}

func TestPieceTimeoutReturns124AndKeepsPartialOutput(t *testing.T) {
	got := runWithJobTimeout(t, 200)
	if got.code != 124 || got.out != "working\n" {
		t.Errorf("timed-out Piece, got %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	last := lines[len(lines)-1]
	contains(t, last, "timed out", "124")
	excludes(t, last, "exit 124", "no result")
}

func TestPieceTimeoutStillReturns124WithoutALog(t *testing.T) {
	got := runWithJobTimeout(t, 404)
	if got.code != 124 || got.out != "" {
		t.Errorf("missing log for timed-out Piece, got %+v", got)
	}
	contains(t, got.err, "step log", "timed out")
	excludes(t, got.err, "no result")
}

func TestRunnerHelp(t *testing.T) {
	got := invoke(t.TempDir(), nil, &testClock{}, "--help")
	if got.code != 0 || got.err != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.out, "--capacity", "fargate-spot", "spot (EC2 Spot", "Docker", "fargate (Fargate On-Demand",
		"ondemand (EC2 On-Demand", "--cpu", "2, 4, 8 or 16", "4 vCPUs", "--arch", "x64", "arm64",
		"--timeout <minutes>", "1 to 110", "110 minutes", "timed out", "exit 124")
}
