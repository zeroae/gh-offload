package main

import (
	"encoding/json"
	"fmt"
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
					Steps   []struct {
						Name string
						Env  map[string]string
					}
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
			var env map[string]string
			for _, step := range piece.Steps {
				if step.Name == "offload" {
					env = step.Env
				}
			}
			if env["FIRST"] != "with spaces" || env["SECOND"] != "a=b" {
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

// The one-minute trial in the canary repo had a cancelled run, job and
// command step, with both of these failure annotations on the job.
const timeoutAnnotations = `[
	{"annotation_level":"failure","message":"The job has exceeded the maximum execution time of 1m0s"},
	{"annotation_level":"failure","message":"The operation was canceled."}]`

func runCancelledJob(t *testing.T, minutes int, annotations string, logStatus int) result {
	t.Helper()
	r := newRepo(t)
	a := newActions(r)
	end := 5*time.Second + time.Duration(minutes)*time.Minute
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		elapsed := a.clock.Now().Sub(a.start)
		if elapsed >= 12*time.Second {
			switch strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example") {
			case "/actions/runs/24":
				if elapsed < end {
					return response(200, `{"id":24,"status":"in_progress"}`), nil
				}
				return response(200, `{"id":24,"status":"completed","conclusion":"cancelled"}`), nil
			case "/actions/runs/24/jobs":
				if elapsed < end {
					return response(200, `{"jobs":[{"id":56,"status":"in_progress","started_at":"2027-01-15T08:00:05Z"}]}`), nil
				}
				return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"cancelled","steps":[
					{"number":2,"name":"Run actions/checkout@v4","conclusion":"success"},
					{"number":3,"name":"offload","conclusion":"cancelled"}]}]}`), nil
			case "/actions/jobs/56/steps/3/logs":
				if logStatus != 200 {
					return response(logStatus, `{"message":"Not Found"}`), nil
				}
				return response(200, "2027-01-15T08:00:06Z working\n"+a.start.Add(end).Format(time.RFC3339)+" ##[error]The operation was canceled.\n"), nil
			case "/check-runs/56/annotations":
				return response(200, annotations), nil
			}
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--timeout", fmt.Sprint(minutes), "--", "sh", "-c", "echo working; sleep 7200")
	if branches := r.remote("for-each-ref", "refs/heads/offload/"); branches != "" {
		t.Errorf("completed branch left behind: %s", branches)
	}
	return got
}

func TestPieceTimeoutReturns124AndKeepsPartialOutput(t *testing.T) {
	for _, tc := range []struct {
		minutes     int
		annotations string
	}{
		{1, timeoutAnnotations},
		{110, `[
			{"annotation_level":"failure","message":"The operation was canceled."},
			{"annotation_level":"failure","message":"The job has exceeded the maximum execution time of 1h50m0s"}]`},
		{60, `[{"annotation_level":"failure","message":"The job has exceeded the maximum execution time of 60m0s"}]`},
	} {
		t.Run(fmt.Sprint(tc.minutes), func(t *testing.T) {
			got := runCancelledJob(t, tc.minutes, tc.annotations, 200)
			if got.code != 124 || got.out != "working\n" {
				t.Errorf("timed-out Piece, got %+v", got)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			last := lines[len(lines)-1]
			contains(t, last, fmt.Sprintf("timed out (%dm limit, 124)", tc.minutes))
			excludes(t, last, "exit 124", "no result")
		})
	}
}

func TestPieceTimeoutStillReturns124WithoutALog(t *testing.T) {
	got := runCancelledJob(t, 1, timeoutAnnotations, 404)
	if got.code != 124 || got.out != "" {
		t.Errorf("missing log for timed-out Piece, got %+v", got)
	}
	contains(t, got.err, "step log", "timed out")
	excludes(t, got.err, "no result")
}

func TestCancelledJobWithoutMatchingTimeLimitHasNoResult(t *testing.T) {
	// This command followed the run to completion without receiving Ctrl-C.
	for _, tc := range []struct{ name, annotations string }{
		{"plain cancellation", `[{"annotation_level":"failure","message":"The operation was canceled."}]`},
		{"cancel warning", `[{"annotation_level":"warning","message":"The run was canceled by example."}]`},
		{"warning", `[{"annotation_level":"warning","message":"The job has exceeded the maximum execution time of 1m0s"}]`},
		{"different limit", `[{"annotation_level":"failure","message":"The job has exceeded the maximum execution time of 10m0s"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runCancelledJob(t, 1, tc.annotations, 200)
			if got.code != 125 || got.out != "working\n" {
				t.Errorf("cancelled job, got %+v", got)
			}
			contains(t, got.err, "no result")
			excludes(t, got.err, "timed out")
		})
	}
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

func TestRemoteCancellationKeepsPartialOutput(t *testing.T) {
	for _, user := range []string{"@example", "example"} {
		got := runCancelledJob(t, 1, `[
			{"annotation_level":"failure","message":"The run was canceled by `+user+`."},
			{"annotation_level":"failure","message":"The operation was canceled."}]`, 200)
		if got.code != 130 || got.out != "working\n" {
			t.Errorf("got %+v", got)
		}
		contains(t, got.err, "cancelled", "130")
		excludes(t, got.err, "timed out", "no result", "exit 130")
	}
}

func TestCheckoutTimeoutIsUnstarted(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/24/jobs") && a.clock.Now().Sub(a.start) >= 12*time.Second {
			return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"cancelled","steps":[
				{"name":"Run actions/checkout@v4","number":2,"conclusion":"cancelled"},
				{"name":"offload","number":3,"conclusion":"skipped"}]}]}`), nil
		}
		if strings.HasSuffix(req.URL.Path, "/annotations") {
			return response(200, timeoutAnnotations), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--timeout", "1", "--", "true")
	if got.code != 125 || got.out != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "no result", "checkout timed out", "did not start")
}
