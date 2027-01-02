package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Read the job from the commit that actually arrived on the bare remote.
type runnerStep struct {
	Name, ID, Run, If, Wait string
	Background              bool
}

func pushedSteps(t *testing.T, command ...string) []runnerStep {
	t.Helper()
	r := newRepo(t)
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, append([]string{"--"}, command...)...)
	if got.code != 0 {
		t.Fatalf("offload: %+v", got)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []runnerStep }
	}
	if err := json.Unmarshal([]byte(r.remote("show", a.sha+":.github/workflows/gh-offload.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs["piece"].Steps
}

func TestPieceOutputWindows(t *testing.T) {
	steps := pushedSteps(t, "echo", "hello")
	if len(steps) != 3+124+2 || steps[2].Name != "offload" || !steps[2].Background || steps[2].ID == "" {
		t.Fatalf("expected checkout, preparation, background command, 124 windows, wait and remainder, got %d steps", len(steps))
	}
	for i, window := range steps[3:127] {
		seconds := 10
		switch {
		case i >= 24:
			seconds = 60
		case i >= 6:
			seconds = 30
		}
		if !strings.HasSuffix(window.Run, fmt.Sprintf(" %d", seconds)) {
			t.Errorf("window %d: expected %ds, got %q", i+1, seconds, window.Run)
		}
		contains(t, window.Name, "env.OFFLOAD_LINE")
		if i > 0 {
			contains(t, window.If, "env.OFFLOAD_DONE != '1'")
		}
	}
	wait, rest := steps[127], steps[128]
	if wait.Wait != steps[2].ID {
		t.Errorf("wait for %q, want %q", wait.Wait, steps[2].ID)
	}
	contains(t, rest.If, "always()", "env.OFFLOAD_DONE != '1'")
	contains(t, rest.Run, "show-window")
}

func shellStep(t *testing.T, dir, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "RUNNER_TEMP="+dir, "GITHUB_ENV="+filepath.Join(dir, "env"))
	return cmd
}

func TestRunnerExecutesLiteralCommandName(t *testing.T) {
	for _, name := range []string{"if", "FLAG=set"} {
		t.Run(name, func(t *testing.T) {
			steps := pushedSteps(t, name)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho called\n"), 0755); err != nil {
				t.Fatal(err)
			}
			cmd := shellStep(t, dir, steps[1].Run+"\n"+steps[2].Run)
			cmd.Env = append(cmd.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err != nil || string(out) != "called\n" {
				t.Fatalf("command %q: %q (%v)", name, out, err)
			}
		})
	}
}

func TestRunnerKeepsBashErrexit(t *testing.T) {
	steps := pushedSteps(t, "eval", "echo before; false; echo after")
	dir := t.TempDir()
	cmd := shellStep(t, dir, steps[1].Run+"\n"+steps[2].Run)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 1 || string(out) != "before\n" {
		t.Fatalf("got %q (%v)", out, err)
	}
}

func TestRunnerDrainsOutputWithoutWaitingForAnInheritedPipe(t *testing.T) {
	// Keep stdout open until the test releases the writer on fd 3.
	// The read timeout only breaks a deadlock if capture waits for EOF.
	steps := pushedSteps(t, "bash", "-c", `echo done
(sleep 0.1; echo late; read -r -t 60 release <&3) &
exit 3`)
	dir := t.TempDir()
	cmd := shellStep(t, dir, steps[1].Run+"\n"+steps[2].Run)
	hold, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	cmd.ExtraFiles = []*os.File{hold}
	out, err := cmd.CombinedOutput()
	hold.Close() // Only the descendant can still be reading.
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 3 || string(out) != "done\nlate\n" {
		t.Fatalf("got %q (%v)", out, err)
	}
	if _, err := release.WriteString("release\n"); err != nil {
		t.Fatalf("writer did not outlive capture: %v", err)
	}
	if tail, err := shellStep(t, dir, steps[3].Run).CombinedOutput(); err != nil || !bytes.Contains(tail, out) {
		t.Fatalf("replay: %q (%v)", tail, err)
	}
}

func TestRunnerCountsCRLFAndBareCRAcrossWindows(t *testing.T) {
	steps := pushedSteps(t, "true")
	raw, err := shellStep(t, t.TempDir(), steps[1].Run+`
printf 'one\r::debug::two\r\nthree\rfour\r' > "$d/log"
bash "$d/show-window" 0
printf '\nfive\r' >> "$d/log"
touch "$d/done"
`+steps[len(steps)-1].Run).CombinedOutput()
	// The runner reads CRLF, CR and LF as single line endings.
	records := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(raw))
	if err != nil || !strings.Contains(records, "\none\n::debug::two\nthree\n::") ||
		!strings.Contains(records, "\noffload-from 3 1\n") || !strings.Contains(records, "\nfour\nfive\n::") || strings.Contains(records, "no-newline") {
		t.Fatalf("replay %q (%v)", raw, err)
	}
}

func TestRunnerKeepsNULAtWindowBoundaries(t *testing.T) {
	steps := pushedSteps(t, "true")
	dir := t.TempDir()
	// Close a timed window immediately, then let rest finish the record.
	raw, err := shellStep(t, dir, steps[1].Run+`
printf 'a\0' > "$d/log"
bash "$d/show-window" 0
printf 'b\0' >> "$d/log"
touch "$d/done"
`+steps[len(steps)-1].Run).CombinedOutput()
	if err != nil || bytes.Contains(raw, []byte("warning:")) || !bytes.Contains(raw, []byte("\na\x00b\x00\n::")) || !bytes.HasSuffix(raw, []byte("::no-newline\n")) {
		t.Fatalf("replay %q (%v)", raw, err)
	}
}

func TestRunnerShowsWholeLinesAcrossWindowsAndKeepsCommandExit(t *testing.T) {
	// Hold the command open across the first window. Acknowledge a line
	// while the window is still open, so end-only replay would fail.
	steps := pushedSteps(t, "sh", "-c", `printf '::error::first\n'
while [ ! -f acknowledged ]; do sleep 0.1; done
printf '\033[32msecond\033[0m\npar' >&2
while [ ! -f finish ]; do sleep 0.1; done
sleep 2
printf 'tial\nlast'
exit 7`)
	dir := t.TempDir()
	if out, err := shellStep(t, dir, steps[1].Run).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %s (%v)", out, err)
	}
	command := shellStep(t, dir, steps[2].Run)
	var log bytes.Buffer
	command.Stdout = &log
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	signal := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			signal("acknowledged")
			signal("finish")
			command.Wait()
		}
	})
	first := shellStep(t, dir, steps[3].Run)
	out, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "offload-from 0" {
		t.Fatalf("first window position: %q", scanner.Text())
	}
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "::stop-commands::") {
		t.Fatalf("missing stop marker: %q", scanner.Text())
	}
	token := strings.TrimPrefix(scanner.Text(), "::stop-commands::")
	if !scanner.Scan() || scanner.Text() != "::error::first" {
		t.Fatalf("expected first line, got %q", scanner.Text())
	}
	signal("acknowledged")
	const second = "\x1b[32msecond\x1b[0m"
	if !scanner.Scan() || scanner.Text() != second || !scanner.Scan() || scanner.Text() != "::"+token+"::" || scanner.Scan() {
		t.Fatalf("expected second line and resume marker, got %q", scanner.Text())
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	env := func() string {
		body, err := os.ReadFile(filepath.Join(dir, "env"))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	contains(t, env(), "OFFLOAD_LINE=second\n")
	excludes(t, env(), "OFFLOAD_DONE")
	// The next window opens with two seconds of the command left.
	// It must notice the final write and close without using all ten.
	start := time.Now()
	signal("finish")
	tail, err := shellStep(t, dir, steps[4].Run).CombinedOutput()
	if err != nil || time.Since(start) >= 10*time.Second {
		t.Fatalf("second window after %s: %s (%v)", time.Since(start), tail, err)
	}
	if err := command.Wait(); err == nil || command.ProcessState.ExitCode() != 7 || log.String() != "::error::first\n"+second+"\npartial\nlast" {
		t.Fatalf("command: %v, log %q", err, log.String())
	}
	position, replay, _ := strings.Cut(string(tail), "\n")
	open, body, _ := strings.Cut(replay, "\n")
	token, ok := strings.CutPrefix(open, "::stop-commands::")
	// Two records preceded this window, including the ::error:: command.
	if position != "offload-from 2 1" || !ok || token == "" || body != "partial\nlast\n::"+token+"::no-newline\n" {
		t.Fatalf("second window: %q", tail)
	}
	contains(t, env(), "OFFLOAD_LINE=last\n", "OFFLOAD_DONE=1\n")
}

// The Piece starts at 5s, after the scripted discovery and queue in actions.
// The first step after the command is number 5, even when its name changes.
type windowRun struct {
	*actions
	windows              []windowLog
	rest                 string
	omit                 func(int) bool
	cancelled            bool
	lastWindowConclusion string
}

type windowLog struct {
	duration time.Duration
	body     string
}

func (w *windowRun) RoundTrip(req *http.Request) (*http.Response, error) {
	t := w.r.t
	elapsed := w.clock.Now().Sub(w.start) - 5*time.Second
	path := strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example")
	if elapsed < 0 || path == "/actions/runs" {
		return w.actions.RoundTrip(req)
	}
	var duration time.Duration
	for _, window := range w.windows {
		duration += window.duration
	}
	if elapsed > duration+time.Minute {
		t.Fatal("still following one minute after completion")
	}
	status, conclusion := "in_progress", ""
	if elapsed >= duration {
		status, conclusion = "completed", "success"
		if w.cancelled {
			conclusion = "cancelled"
		} else if w.exit != 0 {
			conclusion = "failure"
		}
	}
	switch path {
	case "/actions/runs/24":
		return response(200, fmt.Sprintf(`{"id":24,"status":%q}`, status)), nil
	case "/actions/runs/24/jobs":
		var steps []string
		add := func(number int, name, status, result string) {
			if w.omit != nil && w.omit(number) {
				return
			}
			steps = append(steps, fmt.Sprintf(`{"number":%d,"name":%q,"status":%q,"conclusion":%q}`, number, name, status, result))
		}
		add(4, "offload", status, conclusion)
		var end time.Duration
		for i, window := range w.windows {
			end += window.duration
			if elapsed < end {
				add(5+i, "Output", "in_progress", "")
				break
			}
			result := "success"
			if i == len(w.windows)-1 && w.lastWindowConclusion != "" {
				result = w.lastWindowConclusion
			}
			add(5+i, "offload", "completed", result)
		}
		if status == "completed" {
			for i := len(w.windows); i < 124; i++ {
				add(5+i, "offload", "completed", "skipped")
			}
			add(129, "wait", "completed", conclusion)
			if w.rest != "" {
				add(130, "rest", "completed", "success")
			} else {
				add(130, "rest", "completed", "skipped")
			}
			add(131, "Post Run actions/checkout@v4", "completed", "success")
			// The numbers identify the order even if the last poll's
			// list comes back in a different order.
			slices.Reverse(steps)
		}
		return response(200, fmt.Sprintf(`{"jobs":[{"id":56,"status":%q,"conclusion":%q,"steps":[%s]}]}`,
			status, conclusion, strings.Join(steps, ","))), nil
	case "/check-runs/56/annotations":
		return response(200, fmt.Sprintf(`[{"annotation_level":"failure","message":"Process completed with exit code %d."}]`, w.exit)), nil
	}
	var number int
	if _, err := fmt.Sscanf(path, "/actions/jobs/56/steps/%d/logs", &number); err == nil {
		var end time.Duration
		for i, window := range w.windows {
			end += window.duration
			if number == 5+i && elapsed >= end {
				return response(200, window.body), nil
			}
		}
		if number == 130 && status == "completed" && w.rest != "" {
			return response(200, w.rest), nil
		}
	}
	t.Fatalf("unexpected request at %s: %s", elapsed, path)
	return nil, nil
}

const stamp = "2027-01-15T08:00:00.1234567Z "

func windowBody(lines string) string {
	return stamp + "##[group]Run bash\n" + stamp + "##[endgroup]\n" +
		stamp + "::stop-commands::***\n" + lines + stamp + "::***::\n"
}

func windowAt(from int, lines string) string {
	resume := "::***::\n"
	if lines != "" && !strings.HasSuffix(lines, "\n") {
		lines += "\n"
		resume = "::***::no-newline\n"
	}
	return stamp + fmt.Sprintf("offload-from %d\n", from) + stamp + "::stop-commands::***\n" + lines + stamp + resume
}

type outputClock struct {
	*testClock
	beforeWait func()
}

func (c outputClock) Wait(ctx context.Context, d time.Duration) error {
	c.beforeWait()
	return c.testClock.Wait(ctx, d)
}

func TestFinishedWindowsReachRedirectedStdoutDuringThePiece(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowBody(stamp + "first\n")},
		{10 * time.Second, windowBody(stamp + "second\n")},
		{10 * time.Second, windowBody(stamp + "third\n")},
	}, rest: windowAt(3, stamp+"remainder\n")}
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var stderr bytes.Buffer
	var first, second time.Duration
	// Inspect the file before time advances beyond each poll.
	clock := outputClock{w.clock, func() {
		body, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		elapsed := w.clock.Now().Sub(w.start) - 5*time.Second
		if first == 0 && string(body) == "first\n" {
			first = elapsed
		}
		if second == 0 && string(body) == "first\nsecond\n" {
			second = elapsed
		}
	}}
	code := run([]string{"--", "./slow"}, r.dir, out, &stderr, w, clock)
	body, err := os.ReadFile(out.Name())
	if err != nil || code != 0 || string(body) != "first\nsecond\nthird\nremainder\n" {
		t.Fatalf("got %d, stdout %q (%v), stderr %q", code, body, err, stderr.String())
	}
	if first < 10*time.Second || first > 15*time.Second || second < 20*time.Second || second > 25*time.Second {
		t.Errorf("stdout after first and second window seen at %s and %s", first, second)
	}
	contains(t, stderr.String(), "started after", "exit 0 after")
}

func TestWindowBurstPreservesCommandDataAndFinalFragment(t *testing.T) {
	r := newRepo(t)
	var log, want strings.Builder
	log.WriteString("\ufeff" + stamp + "##[group]Run show-window\r\n" + stamp + "  shell: bash\r\n" + stamp + "##[endgroup]\r\n" + stamp + "::stop-commands::***\n")
	const block = 2 * 1024 * 1024
	start := 0
	for n := 1; n <= 50000; n++ {
		if log.Len()-start >= block {
			start = log.Len()
			log.WriteString("\ufeff")
		}
		line := fmt.Sprintf("%05d %s\n", n, strings.Repeat("x", 75))
		log.WriteString(stamp + line)
		want.WriteString(line)
	}
	for _, line := range []string{"", "\ufeff" + stamp + "real BOM", "##[group]log", "##[endgroup]", "::stop-commands::***", "::***::", "::error::once", "##[error]Process completed with exit code 9."} {
		log.WriteString(stamp + line + "\n")
		want.WriteString(line + "\n")
	}
	const fragment = "\x1b[32mlast\x1b[0m"
	log.WriteString(stamp + fragment + "\n" + stamp + "::***::no-newline\n")
	want.WriteString(fragment)
	w := &windowRun{actions: newActions(r), windows: []windowLog{{10 * time.Second, log.String()}}}
	got := invoke(r.dir, w, w.clock, "--", "./burst")
	if got.code != 0 || got.out != want.String() {
		t.Fatalf("got %d, %d bytes, tail %q, stderr %s", got.code, len(got.out), got.out[max(0, len(got.out)-120):], got.err)
	}
}

func windowDuration(i int) time.Duration {
	if i < 6 {
		return 10 * time.Second
	}
	if i < 24 {
		return 30 * time.Second
	}
	return time.Minute
}

func TestQuietPieceShowsOutputAfterTenMinutes(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r)}
	for i := range 24 {
		w.windows = append(w.windows, windowLog{windowDuration(i), windowAt(0, "")})
	}
	w.windows = append(w.windows, windowLog{time.Minute, windowBody(stamp + "awake\n")}, windowLog{time.Minute, windowBody("")})
	var out, stderr bytes.Buffer
	var readAt time.Duration
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/steps/29/logs") {
			readAt = w.clock.Now().Sub(w.start) - 5*time.Second
		}
		return w.RoundTrip(req)
	})
	code := run([]string{"--", "./quiet"}, r.dir, &out, &stderr, transport, w.clock)
	if code != 0 || out.String() != "awake\n" || readAt < 11*time.Minute || readAt > 11*time.Minute+8*time.Second {
		t.Fatalf("at %s: %d, stdout %q, stderr %q", readAt, code, out.String(), stderr.String())
	}
}

func TestHourFollowingOneActivePieceStaysBelowThousandRequests(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r)}
	w.exit = 7
	var want strings.Builder
	for i := range 74 {
		line := fmt.Sprintf("window %d\n", i+1)
		want.WriteString(line)
		w.windows = append(w.windows, windowLog{windowDuration(i), windowAt(i, stamp+line)})
	}
	requests := 0
	retried := make(map[string]bool)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		path := req.URL.Path
		if !retried[path] {
			switch {
			case strings.HasSuffix(path, "/logs"):
				retried[path] = true
				return response(404, ""), nil
			case strings.HasSuffix(path, "/24/jobs"), strings.HasSuffix(path, "/annotations"):
				retried[path] = true
				return response(503, ""), nil
			}
		}
		return w.RoundTrip(req)
	})
	got := invoke(r.dir, transport, w.clock, "--", "./long")
	t.Logf("%d API requests including %d retries over %s", requests, len(retried), w.clock.Now().Sub(w.start))
	if got.code != 7 || got.out != want.String() || len(retried) != 76 || requests >= 1000 {
		t.Fatalf("got %d, stdout %q, stderr %q", got.code, got.out, got.err)
	}
}

func TestTwoSecondPieceDoesNotWaitForTheFirstWindow(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{2 * time.Second, windowBody(stamp + "ready\n")},
	}}
	got := invoke(r.dir, w, w.clock, "--", "sh", "-c", "sleep 2; echo ready")
	elapsed := w.clock.Now().Sub(w.start) - 5*time.Second
	if got.code != 0 || got.out != "ready\n" || elapsed < 2*time.Second || elapsed >= 10*time.Second {
		t.Fatalf("at %s: %+v", elapsed, got)
	}
}

func TestHelpExplainsWhenOutputAppears(t *testing.T) {
	got := invoke(t.TempDir(), nil, &testClock{}, "--help")
	help := strings.Join(strings.Fields(got.out), " ")
	contains(t, help, "while the command runs", "10 seconds", "30 seconds", "60 seconds", "13", "14 seconds", "median", "first 10 minutes", "over a minute", "buffer", "terminal")
	contains(t, help, "retries", "output may be incomplete", "stderr", "order or masking")
	excludes(t, got.out, "After the run, stdout")
}

func TestRunnerReplaysShellSignalDiagnosticInOrder(t *testing.T) {
	steps := pushedSteps(t, "sh", "-c", "echo before; kill -KILL $$")
	dir := t.TempDir()
	cmd := shellStep(t, dir, steps[1].Run+"\n"+steps[2].Run)
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 137 ||
		!bytes.HasPrefix(out, []byte("before\n")) || bytes.Count(out, []byte("Killed")) != 1 {
		t.Errorf("command: %q (%v)", out, err)
	}
	replay, err := shellStep(t, dir, steps[3].Run).CombinedOutput()
	// The position and stop marker precede the two lines, then the resume marker follows.
	lines := strings.Split(strings.TrimSuffix(string(replay), "\n"), "\n")
	if err != nil || len(lines) != 5 || strings.Join(lines[2:4], "\n")+"\n" != string(out) {
		t.Fatalf("replay: %q (%v), command: %q", replay, err, out)
	}
}
