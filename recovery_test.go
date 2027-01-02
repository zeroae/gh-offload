package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestUnreadableWindowWaitsForTheFinishedCommandAndShowsOnlyUnseenLines(t *testing.T) {
	steps := pushedSteps(t, "true")
	const first = "::debug::detail\nstart\n"
	const second = "::add-mask::***\nsame\n"
	const prefix = first + second
	const ordinary = "same\n\x1b[31mred\x1b[0m\n"
	const lookalike = "::***::\n"
	for _, tc := range []struct {
		name, missing, next, want string
		warn                      bool
	}{
		{"ordinary gap", ordinary, lookalike + "later\n", prefix + ordinary + lookalike + "later\nlast", false},
		{"unverified trailing command", ordinary + lookalike, "later\n", prefix + "later\nlast", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := replayWindows(t, steps, first, second, tc.missing, tc.next, "last")
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), windows: []windowLog{
				{10 * time.Second, windows[0]}, {10 * time.Second, windows[1]},
				{10 * time.Second, ""},
				{10 * time.Second, windows[3]}, {30 * time.Second, windows[4]},
			}}
			var out, stderr bytes.Buffer
			attempts := 0
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/7/logs"):
					attempts++
					if attempts > 15 {
						t.Fatal("window retries never stopped")
					}
					return response(404, ""), nil
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					if w.clock.Now().Sub(w.start) < 75*time.Second || out.String() != prefix {
						t.Fatalf("at %s before command recovery, stdout %q", w.clock.Now().Sub(w.start), out.String())
					}
					return response(200, stamp+"##[group]Run test\n"+stamp+"##[endgroup]\n"+
						stamp+"start\n"+stamp+"same\n"+stamp+"same\n\ufeff"+stamp+"\x1b[31mred\x1b[0m\n"+
						stamp+"::***::\n"+stamp+"later\n"+stamp+"last"), nil
				}
				return w.RoundTrip(req)
			})
			code := run([]string{"--", "./test"}, r.dir, &out, &stderr, transport, w.clock)
			if code != 0 || out.String() != tc.want || attempts < 2 || strings.Contains(stderr.String(), "output may be incomplete") != tc.warn {
				t.Fatalf("after %d attempts, exit %d, output matches %t", attempts, code, out.String() == tc.want)
			}
			contains(t, stderr.String(), "exit 0 after")
			if r.remote("for-each-ref", "refs/heads/offload/") != "" {
				t.Fatal("left the completed Offload branch behind")
			}
		})
	}
}

func TestGapKeepsLaterWindowsAndTheirFinalFragment(t *testing.T) {
	for _, tc := range []struct {
		name, command, recovered string
		code                     int
	}{
		{"missing log", "", "", 0},
		{"missing command", "", "", 125},
		{"short", "first\nsecond\n", "second\n", 0},
		{"hidden", "first\nsecond\nsame\nsame\n", "second\n", 0},
		{"overlap", "first\nsecond\nthird\nsame\nsame\n", "second\nthird\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), windows: []windowLog{
				{10 * time.Second, windowAt(0, stamp+"first\n")},
				{10 * time.Second, ""},
				{10 * time.Second, ""},
				{10 * time.Second, windowAt(3, stamp+"same\n")},
				{10 * time.Second, windowAt(4, stamp+"same")},
			}}
			if tc.name == "hidden" {
				// A third record, ::debug::, was only in the missing window.
				w.windows[3].body = strings.Replace(w.windows[3].body, "offload-from 3", "offload-from 3 1", 1)
			}
			w.omit = func(n int) bool { return n == 4 && tc.name == "missing command" }
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/6/logs"), strings.HasSuffix(req.URL.Path, "/steps/7/logs"):
					return response(404, ""), nil
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					if tc.name == "missing command" || w.clock.Now().Sub(w.start) < 55*time.Second {
						t.Fatal("read command log without a conclusion")
					}
					if tc.command != "" {
						return response(200, tc.command), nil
					}
					return response(404, ""), nil
				}
				return w.RoundTrip(req)
			})
			got := invoke(r.dir, transport, w.clock, "--", "./test")
			if got.out != "first\n"+tc.recovered+"same\nsame" || got.code != tc.code {
				t.Fatalf("got %d, stdout %q", got.code, got.out)
			}
			if tc.name == "overlap" {
				excludes(t, got.err, "output may be incomplete")
			} else {
				contains(t, got.err, "output may be incomplete")
			}
		})
	}
}

func TestTransientWindowFailuresResumeDuringThePiece(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowBody(stamp + "same\n" + stamp + "same\n")},
		{30 * time.Second, windowBody(stamp + "done\n")},
	}}
	var out, stderr bytes.Buffer
	var resume, shown time.Time
	failedPolls := 0
	reads := 0
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		now := w.clock.Now()
		if now.Before(resume) {
			t.Fatalf("request before Retry-After elapsed at %s", now.Sub(w.start))
		}
		if failedPolls < 2 && strings.HasSuffix(req.URL.Path, "/24/jobs") && now.Sub(w.start) >= 8*time.Second {
			failedPolls++
			if failedPolls == 1 {
				return response(200, `{"jobs":[{"id":99,"status":"completed"}`), nil
			}
			return response(503, ""), nil
		}
		if strings.HasSuffix(req.URL.Path, "/steps/5/logs") {
			reads++
			if out.Len() != 0 {
				t.Errorf("partial read reached stdout: %q", out.String())
			}
			switch reads {
			case 1, 2:
				return response(404, ""), nil
			case 3:
				resume = now.Add(5 * time.Second)
				res := response(429, "")
				res.Header = http.Header{"Retry-After": {"5"}}
				return res, nil
			case 4:
				res := response(200, stamp+"::stop-commands::***\n"+stamp+"same\n"+stamp+"sa")
				res.Body = io.NopCloser(io.MultiReader(res.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
				return res, nil
			}
		}
		return w.RoundTrip(req)
	})
	clock := outputClock{w.clock, func() {
		if shown.IsZero() && out.String() == "same\nsame\n" {
			shown = w.clock.Now()
		}
	}}
	code := run([]string{"--", "./test"}, r.dir, &out, &stderr, transport, clock)
	excludes(t, stderr.String(), "output may be incomplete")
	if failedPolls != 2 || reads != 5 || shown.Before(resume) || shown.After(resume.Add(3*time.Second)) ||
		code != 0 || out.String() != "same\nsame\ndone\n" {
		t.Fatalf("after %d attempts, resumed at %s, got %d, stdout %q, stderr %q", reads, shown.Sub(w.start), code, out.String(), stderr.String())
	}
}

func TestMissingWindowMetadataHoldsLaterOutput(t *testing.T) {
	for _, missing := range []string{"temporary", "middle", "last", "remainder"} {
		t.Run(missing, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), windows: []windowLog{
				{10 * time.Second, windowAt(0, stamp+"first\n")},
				{10 * time.Second, windowAt(1, stamp+"second\n")},
				{10 * time.Second, windowAt(2, stamp+"third\n")},
				{30 * time.Second, windowAt(3, stamp+"fourth\n")},
			}, rest: windowAt(4, stamp+"rest\n")}
			var out, stderr bytes.Buffer
			w.omit = func(number int) bool {
				switch missing {
				case "temporary":
					return number == 6 && w.clock.Now().Sub(w.start) < 39*time.Second
				case "middle":
					return number == 6
				case "last":
					return number == 8
				default:
					return number == 130
				}
			}
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/steps/4/logs") {
					if missing == "temporary" || w.clock.Now().Sub(w.start) < 65*time.Second {
						t.Fatal("unnecessary or premature command log request")
					}
					return response(200, stamp+"first\n"+stamp+"second\n"+stamp+"third\n"+stamp+"fourth\n"+stamp+"rest\n"), nil
				}
				if missing == "temporary" && w.clock.Now().Sub(w.start) < 39*time.Second && strings.HasSuffix(req.URL.Path, "/steps/7/logs") {
					t.Fatal("read past the unresolved gap")
				}
				return w.RoundTrip(req)
			})
			code := run([]string{"--", "./test"}, r.dir, &out, &stderr, transport, w.clock)
			if code != 0 || out.String() != "first\nsecond\nthird\nfourth\nrest\n" {
				t.Fatalf("got %d, stdout %q, stderr %q", code, out.String(), stderr.String())
			}
		})
	}
}

func interruptedPiece(t *testing.T, command, rest, annotations string) result {
	t.Helper()
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), cancelled: true, rest: rest, lastWindowConclusion: "cancelled"}
	for range 4 {
		w.windows = append(w.windows, windowLog{10 * time.Second, windowBody("")})
	}
	w.windows = append(w.windows,
		windowLog{10 * time.Second, windowAt(0, stamp+"first\n")},
		windowLog{10 * time.Second, stamp + "::stop-commands::***\n" + stamp + "same\n" + stamp + "##[error]The operation was canceled.\n"})
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/annotations"):
			return response(200, annotations), nil
		case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
			if w.clock.Now().Sub(w.start) < 65*time.Second {
				t.Fatal("read running command log")
			}
			if command == "" {
				return response(404, ""), nil
			}
			return response(200, command+stamp+"##[error]The operation was canceled.\n"), nil
		}
		return w.RoundTrip(req)
	})
	got := invoke(r.dir, transport, w.clock, "--timeout", "1", "--", "./slow")
	if r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatal("left completed branch behind")
	}
	return got
}

func TestTimeoutKeepsCutWindowAndRemainderWithoutTheCommandLog(t *testing.T) {
	got := interruptedPiece(t, "", windowAt(3, stamp+"same\n"+stamp+"after\n"), timeoutAnnotations)
	if got.code != 124 || got.out != "first\nsame\nsame\nafter\n" {
		t.Fatalf("got %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "timed out (1m limit, 124)")
	contains(t, got.err, "step log", "output")
}

// If a window was killed while printing a chunk, the saved position can
// still be at the start of that chunk. The final step repeats it, followed
// by new lines, some of which may also be in the cancelled command log.
func TestFinalStepReportsWhereItContinuesAfterACutWrite(t *testing.T) {
	steps := pushedSteps(t, "true")
	dir := t.TempDir()
	if out, err := shellStep(t, dir, steps[1].Run).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %s (%v)", out, err)
	}
	script := `d=$RUNNER_TEMP/offload
printf 'first\nsame\nsame\nsame\nlast' > "$d/log"
echo '6 1' > "$d/pos"
# Cancellation killed the background process before it could signal done.
` + steps[len(steps)-1].Run
	raw, err := shellStep(t, dir, script).Output()
	if err != nil {
		t.Fatal(err)
	}
	rest := stamp + strings.ReplaceAll(strings.TrimSuffix(string(raw), "\n"), "\n", "\n"+stamp) + "\n"
	got := interruptedPiece(t, stamp+"first\n"+stamp+"same\n"+stamp+"same\n", rest, timeoutAnnotations)
	if got.code != 124 || got.out != "first\nsame\nsame\nsame\nlast" {
		t.Fatalf("got %+v", got)
	}
}

func TestInterruptedCommandFillsOnlyTheGapBeforeTheFinalStep(t *testing.T) {
	for _, tc := range []struct {
		annotations string
		code        int
		last        string
	}{
		{timeoutAnnotations, 124, "timed out (1m limit, 124)"},
		{`[{"annotation_level":"failure","message":"The run was canceled by @example."}]`, 130, "cancelled on GitHub (130)"},
		{`[{"annotation_level":"failure","message":"The operation was canceled."}]`, 125, "no result, command did not finish"},
	} {
		t.Run(tc.last, func(t *testing.T) {
			// Line four is in both logs. Line five was only recorded by rest.
			cmd := stamp + "first\n" + stamp + "same\n" + stamp + "missing\n" + stamp + "same\n"
			rest := windowAt(3, stamp+"same\n"+stamp+"same\n")
			got := interruptedPiece(t, cmd, rest, tc.annotations)
			if got.code != tc.code || got.out != "first\nsame\nmissing\nsame\nsame\n" {
				t.Fatalf("got %+v", got)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], tc.last)
			excludes(t, got.err, "output may be incomplete", "exit 124", "exit 125", "exit 130")
		})
	}
}

func TestTimeoutExplainsMissingLinesWhenTheCommandLogEndsEarly(t *testing.T) {
	rest := windowAt(4, stamp+"after\n")
	got := interruptedPiece(t, stamp+"first\n"+stamp+"same\n"+stamp+"third\n", rest, timeoutAnnotations)
	if got.code != 124 || got.out != "first\nsame\nthird\nafter\n" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "output may be incomplete", "timed out (1m limit, 124)")
}

func TestGapPreservesTheCommandResult(t *testing.T) {
	const failure = `{"annotation_level":"failure","message":"Process completed with exit code 7."}`
	for _, tc := range []struct {
		name       string
		exit       int
		notes      string
		missingLog bool
		code       int
		last       string
	}{
		{"success", 0, "", true, 0, "exit 0 after"},
		{"annotated failure", 7, "", true, 7, "exit 7 after"},
		{"actual 124", 124, "", false, 124, "exit 124 after"},
		{"actual 125", 125, "", false, 125, "exit 125 after"},
		{"actual 130", 130, "", false, 130, "exit 130 after"},
		{"missing evidence", 7, "[]", false, 125, "no result, GitHub reported failure without an exit code annotation"},
		{"conflict", 7, "[" + failure + `,{"annotation_level":"failure","message":"Process completed with exit code 8."}]`, false, 125, "no result, GitHub's failure annotations have invalid or conflicting exit codes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), windows: []windowLog{
				{10 * time.Second, windowAt(0, stamp+"first\n")},
				{10 * time.Second, ""},
			}}
			w.exit = tc.exit
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/6/logs"):
					return response(404, ""), nil
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					if tc.missingLog {
						return response(404, ""), nil
					}
					return response(200, stamp+"first\n"+stamp+"last\n"+stamp+"##[error]Process completed with exit code 3.\n"), nil
				case strings.HasSuffix(req.URL.Path, "/annotations") && tc.notes != "":
					return response(200, tc.notes), nil
				}
				return w.RoundTrip(req)
			})
			got := invoke(r.dir, transport, w.clock, "--", "./test")
			want := "first\nlast\n"
			if tc.missingLog {
				want = "first\n"
				contains(t, got.err, "output may be incomplete", "step log")
			}
			if got.out != want || got.code != tc.code {
				t.Fatalf("got %+v", got)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], tc.last)
			if r.remote("for-each-ref", "refs/heads/offload/") != "" {
				t.Fatal("left the completed Offload branch behind")
			}
		})
	}
}

type cutWriter struct {
	written bytes.Buffer
	err     error
}

func (w *cutWriter) Write(data []byte) (int, error) {
	n, _ := w.written.Write(data[:min(3, len(data))])
	return n, w.err
}

func TestPartialLocalWriteDoesNotReplayOrCancel(t *testing.T) {
	for _, writeErr := range []error{io.ErrClosedPipe, nil} {
		r := newRepo(t)
		w := &windowRun{actions: newActions(r), windows: []windowLog{
			{10 * time.Second, windowAt(0, stamp+"first\n")},
			{10 * time.Second, windowBody(stamp + "next\n")},
		}}
		out := &cutWriter{err: writeErr}
		var stderr bytes.Buffer
		transport := roundTrip(func(req *http.Request) (*http.Response, error) {
			if out.written.Len() > 0 || req.Method == http.MethodPost {
				t.Fatal("requested more output or cancelled after a local write failed")
			}
			return w.RoundTrip(req)
		})
		code := run([]string{"--", "./test"}, r.dir, out, &stderr, transport, w.clock)
		if code != 125 || out.written.String() != "fir" || r.remote("for-each-ref", "refs/heads/offload/") == "" {
			t.Fatalf("got %d, stdout %q, stderr %q", code, out.written.String(), stderr.String())
		}
		contains(t, stderr.String(), "no result")
		excludes(t, stderr.String(), "cancel")
	}
}

func TestRepeatedPollAndLogFailuresStayWithinHourlyRequestLimit(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r)}
	for i := range 75 {
		w.windows = append(w.windows, windowLog{windowDuration(i), windowAt(i, stamp+"same\n")})
	}
	w.exit = 7
	var times []time.Time
	var busiest int
	counts := map[string]int{}
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		now := w.clock.Now()
		for len(times) > 0 && now.Sub(times[0]) >= time.Hour {
			times = times[1:]
		}
		times = append(times, now)
		busiest = max(busiest, len(times))
		path := req.URL.Path
		counts[path]++
		if strings.HasSuffix(path, "/24/jobs") && counts[path]%2 == 1 {
			return response(503, ""), nil
		}
		if strings.HasSuffix(path, "/logs") && counts[path] <= 2 {
			return response(404, ""), nil
		}
		return w.RoundTrip(req)
	})
	got := invoke(r.dir, transport, w.clock, "--", "./test")
	t.Logf("peak %d requests in an hour over %s", busiest, w.clock.Now().Sub(w.start))
	if busiest >= 1000 || got.code != 7 || got.out != strings.Repeat("same\n", 75) {
		t.Fatalf("got %d, %d lines, stderr %q", got.code, strings.Count(got.out, "\n"), got.err)
	}
}

func TestMissingCommandMetadataCannotTurnAWindowNamedOffloadIntoSuccess(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowAt(0, stamp+"first\n")},
		{10 * time.Second, windowAt(1, stamp+"second\n")},
	}}
	w.exit = 7
	// Even the first poll lacks both the preparation and command steps.
	w.omit = func(number int) bool { return number == 4 }
	got := invoke(r.dir, w, w.clock, "--", "./test")
	if got.code != 125 || got.out != "first\nsecond\n" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "no result")
	excludes(t, got.err, "exit 0")
}

func TestSkippedWindowsAloneDoNotProveFullCoverage(t *testing.T) {
	const tail = "before cancellation\n"
	// The command log omits add-mask but keeps the suspended debug command.
	const first = "::stop-commands::***\n::debug::literal\n::***::\nfirst\n"
	const shown = "::add-mask::***\n" + first + "second\n"
	const stop = "::stop-commands::***\n"
	const suspended = stop + "::debug::literal\n"
	const fragment = "::debug::d\nfirst\nsaved"
	steps := pushedSteps(t, "true")
	literals := replayWindows(t, steps, "::stop-commands::syntheticResume\n::debug::literal\n")[0]
	final := replayWindows(t, steps, fragment)[0]
	const legacy = "##[stop-commands]***\n"
	legacyWindow := replayWindows(t, steps, "##[stop-commands]syntheticResume\n::debug::literal\n")[0]
	const group = "one\n::group::Build\n"
	const literal = "one\n::unknown::literal\n"
	for _, tc := range []struct {
		name, body, conclusion, command, want string
		warn                                  bool
	}{
		{"all skipped", "", "", stamp + tail, tail, false},
		{"between windows", windowAt(0, stamp+"shown\n"), "success", "shown\n" + stamp + tail, "shown\n" + tail, false},
		{"before stop marker", stamp + "##[endgroup]\n" + stamp + "##[error]The operation was canceled.\n", "cancelled", stamp + tail, tail, false},
		{"short command log", windowAt(0, shown), "success", first, shown, true},
		{"matching command log", windowAt(0, shown), "success", first + "second\n", shown, false},
		{"consumed command", windowAt(0, "::set-output name=x::y\nfirst\n"), "success", "first\n", "::set-output name=x::y\nfirst\n", false},
		{"missing literal", literals, "success", stop, suspended, true},
		{"matching literal", literals, "success", suspended, suspended, false},
		{"short legacy suspension", legacyWindow, "success", legacy, legacy + "::debug::literal\n", true},
		{"complete legacy suspension", legacyWindow, "success", legacy + "::debug::literal\n", legacy + "::debug::literal\n", false},
		{"short group", windowAt(0, group), "success", "one\n", group, true},
		{"complete group", windowAt(0, group), "success", "one\n##[group]Build\n", group, false},
		{"short unknown", windowAt(0, literal), "success", "one\n", literal, true},
		{"complete unknown", windowAt(0, literal), "success", literal, literal, false},
		{"framed fragment", final, "cancelled", "first\nsaved\n", fragment, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), cancelled: true, lastWindowConclusion: tc.conclusion}
			if tc.body != "" {
				w.windows = []windowLog{{10 * time.Second, tc.body}}
			}
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					return response(200, tc.command+stamp+"##[error]The operation was canceled.\n"), nil
				case strings.HasSuffix(req.URL.Path, "/annotations"):
					return response(200, `[{"annotation_level":"failure","message":"The run was canceled by @example."}]`), nil
				}
				return w.RoundTrip(req)
			})
			got := invoke(r.dir, transport, w.clock, "--", "./test")
			if elapsed := w.clock.Now().Sub(w.start); elapsed > 18*time.Second || got.code != 130 || got.out != tc.want {
				t.Fatalf("after %s got %+v", elapsed, got)
			}
			if strings.Contains(got.err, "output may be incomplete") != tc.warn {
				t.Errorf("want incomplete output warning %t, got %q", tc.warn, got.err)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], "cancelled on GitHub (130)")
		})
	}
}

func TestBrokenWindowDownloadsKeepCompleteLinesWhenRecoveryIsUnavailable(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowBody(stamp + "same\n")},
		{10 * time.Second, ""},
	}}
	reads := 0
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/steps/6/logs"):
			reads++
			data := stamp + "::stop-commands::***\n" + stamp + "same\n" + stamp + "never finished"
			if reads > 1 {
				data = stamp + "::stop-commands::***\n" + stamp + "s"
			}
			res := response(200, data)
			res.Body = io.NopCloser(io.MultiReader(res.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
			return res, nil
		case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
			return response(404, ""), nil
		}
		return w.RoundTrip(req)
	})
	got := invoke(r.dir, transport, w.clock, "--", "./test")
	if reads < 2 || got.code != 0 || got.out != "same\nsame\n" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "output may be incomplete", "exit 0 after")
}

func TestInterruptedWindowKeepsCompleteLinesAcrossShorterRetries(t *testing.T) {
	const first = stamp + "offload-from 0\n" + stamp + "::stop-commands::***\n" + stamp + "first\n"
	const saved = first + stamp + "saved\n"
	const partial = saved + stamp + "::"
	const complete = saved + stamp + "::***::no-newline\n"
	const cancelled = `[{"annotation_level":"failure","message":"The run was canceled by @example."}]`
	for _, tc := range []struct {
		name, conclusion, broken, retry, annotations, command, want string
		code                                                        int
	}{
		{"missing log", "cancelled", partial, stamp + "##[endgroup]\n", timeoutAnnotations, "", "first\nsaved\n", 124},
		{"overlap", "failure", partial, first + stamp + "sa", cancelled, "first\nsaved\n::more\n", "first\nsaved\n::more\n", 130},
		{"final fragment", "cancelled", partial, complete, cancelled, "first\nsaved\n", "first\nsaved", 130},
		{"marker on first read", "cancelled", complete, saved, cancelled, "first\nsaved\n", "first\nsaved", 130},
		{"marker without fallback", "cancelled", complete, saved, timeoutAnnotations, "", "first\nsaved", 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), cancelled: true, lastWindowConclusion: tc.conclusion,
				windows: []windowLog{{time.Minute, tc.retry}}}
			var out, stderr bytes.Buffer
			reads := 0
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/5/logs"):
					reads++
					if reads == 1 {
						res := response(200, tc.broken)
						res.Body = io.NopCloser(io.MultiReader(res.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
						return res, nil
					}
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					if !strings.HasPrefix(out.String(), "first\nsaved") {
						t.Fatalf("before command recovery, stdout %q", out.String())
					}
					if tc.command == "" {
						return response(404, ""), nil
					}
					return response(200, tc.command), nil
				case strings.HasSuffix(req.URL.Path, "/annotations"):
					return response(200, tc.annotations), nil
				}
				return w.RoundTrip(req)
			})
			code := run([]string{"--timeout", "1", "--", "./slow"}, r.dir, &out, &stderr, transport, w.clock)
			if reads != 2 || code != tc.code || out.String() != tc.want {
				t.Fatalf("after %d window reads got %d, stdout %q, stderr %q", reads, code, out.String(), stderr.String())
			}
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			if tc.command == "" {
				contains(t, stderr.String(), "output may be incomplete")
				contains(t, lines[len(lines)-1], "timed out (1m limit, 124)")
			} else {
				excludes(t, stderr.String(), "output may be incomplete")
				contains(t, lines[len(lines)-1], "cancelled on GitHub (130)")
			}
		})
	}
}

func TestFinalWindowAfterMissingMetadataKeepsTheLastFragment(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowAt(0, stamp+"first\n")},
		{10 * time.Second, windowBody(stamp + "same\n")},
	}, rest: windowAt(2, stamp+"same")}
	w.omit = func(n int) bool { return n == 6 }
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/steps/4/logs") {
			return response(200, stamp+"first\n"+stamp+"same\n"+stamp+"same\n"), nil
		}
		return w.RoundTrip(req)
	})
	got := invoke(r.dir, transport, w.clock, "--", "./test")
	if got.code != 0 || got.out != "first\nsame\nsame" {
		t.Fatalf("got %+v", got)
	}
}

func TestRemainderDoesNotWaitForPostJobCleanup(t *testing.T) {
	r := newRepo(t)
	w := &windowRun{actions: newActions(r), windows: []windowLog{
		{10 * time.Second, windowAt(0, stamp+"first\n")},
	}, rest: windowAt(1, stamp+"rest\n")}
	var out, stderr bytes.Buffer
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/24/jobs") && w.clock.Now().Sub(w.start) >= 25*time.Second && out.String() != "first\nrest\n" {
			t.Fatalf("ten seconds after rest, stdout %q", out.String())
		}
		if strings.HasSuffix(req.URL.Path, "/runs/24") && w.clock.Now().Sub(w.start) < 30*time.Second {
			return response(200, `{"id":24,"status":"in_progress"}`), nil
		}
		return w.RoundTrip(req)
	})
	code := run([]string{"--", "./test"}, r.dir, &out, &stderr, transport, w.clock)
	if code != 0 || out.String() != "first\nrest\n" {
		t.Fatalf("got %d, stdout %q, stderr %q", code, out.String(), stderr.String())
	}
}

func TestBrokenDownloadAtLiteralResumeStillNeedsRecovery(t *testing.T) {
	for _, tc := range []struct{ name, prefix, suffix, tail string }{
		{"first record", "", "", ""},
		{"last window", "one\n", "", ""},
		{"middle window", "one\n", "", "end\n"},
		{"fragment last", "one\n", "no-newline", ""},
		{"fragment middle", "one\n", "no-newline", "end\n"},
	} {
		tail := tc.tail
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			w := &windowRun{actions: newActions(r), windows: []windowLog{{10 * time.Second, ""}}}
			if tail != "" {
				later := strings.Replace(windowAt(3, tail), "offload-from 3", "offload-from 3 1", 1)
				w.windows = append(w.windows, windowLog{10 * time.Second, later})
			}
			output := tc.prefix + "::***::" + tc.suffix + "\ntwo\n"
			reads, fallback := 0, 0
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/steps/5/logs"):
					reads++
					if reads == 1 {
						// The literal looks like the masked closing marker.
						res := response(200, "offload-from 0\n::stop-commands::***\n"+tc.prefix+"::***::"+tc.suffix+"\ntw")
						res.Body = io.NopCloser(io.MultiReader(res.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
						return res, nil
					}
					return response(404, ""), nil
				case strings.HasSuffix(req.URL.Path, "/steps/4/logs"):
					fallback++
					return response(200, output+tail), nil
				}
				return w.RoundTrip(req)
			})
			got := invoke(r.dir, transport, w.clock, "--", "./test")
			if reads < 2 || reads > 6 || fallback != 1 || got.code != 0 || got.out != output+tail {
				t.Fatalf("window reads %d, command reads %d, exit %d, output matches %t", reads, fallback, got.code, got.out == output+tail)
			}
			excludes(t, got.err, "output may be incomplete")
		})
	}
}
