package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Empty entries stand for window logs which stay unavailable.
func followWorkflowOutput(t *testing.T, exit int, log string, windows ...string) result {
	t.Helper()
	r := newRepo(t)
	w := &windowRun{actions: newActions(r)}
	w.exit = exit
	for _, body := range windows {
		w.windows = append(w.windows, windowLog{10 * time.Second, body})
	}
	read := false
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/steps/4/logs") {
			if read || log == "" {
				t.Fatal("unexpected command log request")
			}
			read = true
			return response(200, log), nil
		}
		for i, body := range windows {
			if body == "" && strings.HasSuffix(req.URL.Path, fmt.Sprintf("/steps/%d/logs", 5+i)) {
				return response(404, ""), nil
			}
		}
		return w.RoundTrip(req)
	})
	return invoke(r.dir, transport, w.clock, "--", "./test")
}

func TestWorkflowCommandsBeforeMissingWindow(t *testing.T) {
	for _, command := range []string{
		"::debug file=a::x", "  ::AdD-MaSk key=value::***", "::add-matcher::matcher.json", "##[debug file=a]detail",
		"::remove-matcher owner=x::", "\u00a0::debug file=a::x",
	} {
		t.Run(command, func(t *testing.T) {
			got := followWorkflowOutput(t, 0, "one\none\ntwo\n", windowAt(0, command+"\none\n"), "")
			if got.code != 0 || got.out != command+"\none\none\ntwo\n" {
				t.Fatalf("got %+v", got)
			}
			excludes(t, got.err, "output may be incomplete")
		})
	}
}

// Feed the positions printed by the generated script straight to the
// follower. Each chunk ends a window, even if we later lose its log.
func replayWindows(t *testing.T, steps []runnerStep, chunks ...string) []string {
	t.Helper()
	dir := t.TempDir()
	if out, err := shellStep(t, dir, steps[1].Run).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %q (%v)", out, err)
	}
	var windows []string
	for i, chunk := range chunks {
		finish := ""
		if i == len(chunks)-1 {
			finish = `touch "$d/done"`
		}
		cmd := shellStep(t, dir, `d=$RUNNER_TEMP/offload
cat >> "$d/log"
`+finish+`
bash "$d/show-window" 0`)
		cmd.Stdin = strings.NewReader(chunk)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%q (%v)", raw, err)
		}
		body := string(raw)
		header, _, _ := strings.Cut(body, "\n")
		excludes(t, header, "syntheticResume")
		windows = append(windows, strings.ReplaceAll(body, "syntheticResume", "***"))
	}
	return windows
}

func TestMissingWindowAfterConsumedCommand(t *testing.T) {
	steps := pushedSteps(t, "true")
	for _, command := range []string{
		"\u00a0::debug file=a::x", "::remove-matcher owner=x::", "::echo::off",
		"::set-output name=x::y", "::save-state name=x::y", "note: ##[debug] is legacy",
	} {
		t.Run(command, func(t *testing.T) {
			prefix := command + "\none\n"
			windows := replayWindows(t, steps, prefix, "two\n", "three\n")
			got := followWorkflowOutput(t, 0, "one\ntwo\nthree\n", windows[0], "", windows[2])
			if got.code != 0 || got.out != prefix+"two\nthree\n" {
				t.Fatalf("got %+v", got)
			}
			excludes(t, got.err, "output may be incomplete")
		})
	}
}

func TestConsumedCommandInMissingWindow(t *testing.T) {
	steps := pushedSteps(t, "true")
	for _, tc := range []struct{ missing, next, log string }{
		{"\u00a0::debug file=a::x\ntwo\n", "three\n", "one\ntwo\nthree\n"},
		{"two\n::remove-matcher owner=x::\n", "three\n", "one\ntwo\nthree\n"},
		{"::echo::off\n", "", "one\n"},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			windows := replayWindows(t, steps, "one\n", tc.missing, tc.next)
			got := followWorkflowOutput(t, 0, tc.log, windows[0], "", windows[2])
			if got.code != 0 || got.out != tc.log || strings.Count(got.err, "output may be incomplete") != 1 {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestSuspendedWorkflowCommandsSpanMissingWindow(t *testing.T) {
	steps := pushedSteps(t, "true")
	const token = "syntheticResume"
	const first = "::debug file=a::x\n::stop-commands::" + token + "\n"
	const second = "::debug::literal\none\n::debug::literal\n"
	const missing = "::debug::literal\none\n::add-matcher::literal\n"
	const resumed = "::add-matcher::literal\n::" + token + "::\n::add-matcher::matcher.json\nthree\n"
	masked := func(s string) string { return strings.ReplaceAll(s, token, "***") }
	windows := replayWindows(t, steps, first, second, missing, resumed, "four\n")
	want := masked(first + second + missing + resumed + "four\n")
	// Repeated literals straddle both ends of a gap. After resuming, a
	// successful matcher is absent from the command log before another gap.
	for _, log := range []string{"", "::stop-commands::***\n" + second + missing + "::add-matcher::literal\n::***::\nthree\nfour\n"} {
		if log != "" {
			windows[2], windows[4] = "", ""
		}
		got := followWorkflowOutput(t, 0, log, windows...)
		if got.code != 0 || got.out != want {
			t.Fatalf("got %+v", got)
		}
		excludes(t, got.err, "output may be incomplete")
	}
}

func TestMissingWindowAfterRewrittenCommand(t *testing.T) {
	steps := pushedSteps(t, "true")
	for _, tc := range []struct{ command, logged string }{
		{"::group::Build", "##[group]Build"},
		{"::warning::w", "##[warning]w"},
		{"::error file=a::e", "##[error]e"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			prefix := "::debug::d\n" + tc.command + "\none\n"
			windows := replayWindows(t, steps, prefix, "two\n", "three\n")
			log := "##[group]Run test\n##[endgroup]\n" + tc.logged + "\none\ntwo\nthree\n"
			got := followWorkflowOutput(t, 0, log, windows[0], "", windows[2])
			if got.code != 0 || got.out != prefix+"two\nthree\n" {
				t.Fatalf("got %+v", got)
			}
			excludes(t, got.err, "output may be incomplete")
		})
	}
}

func TestCannotAlignWorkflowCommandLogKeepsLaterWindows(t *testing.T) {
	// A failure installing the matcher adds diagnostics to the command log.
	const matcher = "::add-matcher::matcher.json\n"
	const diagnostic = "##[error]Unable to process command '::add-matcher::matcher.json' successfully.\n"
	later := strings.Replace(windowAt(3, "later"), "offload-from 3", "offload-from 3 1", 1)
	for _, prefix := range []string{matcher + "one\n", "one\n" + matcher} {
		log := strings.Replace(prefix, matcher, diagnostic, 1) + "two\nlater\n"
		got := followWorkflowOutput(t, 7, log, windowAt(0, prefix), "", later)
		if got.code != 7 || got.out != prefix+"later" {
			t.Fatalf("got %+v", got)
		}
		contains(t, got.err, "output may be incomplete", "exit 7 after")
	}
}

func TestUnverifiedPrefixKeepsLaterWindows(t *testing.T) {
	steps := pushedSteps(t, "true")
	const set = "::set-env name=A::b\n"
	const errors = "##[error]Unable to process command '::set-env name=A::b' successfully.\n##[error]The set-env command is disabled.\n"
	for _, tc := range []struct{ name, window, logged string }{
		{"extra diagnostics", set + "one\n", errors + "one\n"},
		{"diagnostics at boundary", "one\n" + set, "one\n" + errors},
		{"matching last line", "first\none\n", "different\none\n"},
		{"different masking", "***\n::add-mask::***\none\n", "syntheticValue\none\n"},
		{"unexpected rewrite at boundary", "one\n::set-output name=x::y\n", "one\n##[warning]The set-output command is deprecated.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := replayWindows(t, steps, tc.window, "two\n", "three\n")
			got := followWorkflowOutput(t, 7, tc.logged+"two\nthree\n", windows[0], "", windows[2])
			if got.code != 7 || got.out != tc.window+"three\n" {
				t.Fatalf("got %+v", got)
			}
			contains(t, got.err, "output may be incomplete", "exit 7 after")
			excludes(t, got.err, "syntheticValue")
		})
	}
}

func TestRepeatedLiteralRecordsInMissingWindow(t *testing.T) {
	steps := pushedSteps(t, "true")
	for _, tc := range []struct{ line, next string }{
		{"path::to::test\n", "path::to::test\n"},
		{"##[unknown] note: ##[debug] is legacy\n", "three\n"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			windows := replayWindows(t, steps, "one\n"+tc.line, tc.line+tc.line, tc.next)
			log := "one\n" + strings.Repeat(tc.line, 3) + tc.next
			got := followWorkflowOutput(t, 0, log, windows[0], "", windows[2])
			if got.code != 0 || got.out != log {
				t.Fatalf("got %+v", got)
			}
			excludes(t, got.err, "output may be incomplete")
		})
	}
}

func TestLiteralWorkflowCommandInMissingWindow(t *testing.T) {
	const stop = "::stop-commands::***\n"
	const tail = "::***::\nafter\n"
	const log = stop + "::debug file=a::literal\none\n" + tail
	got := followWorkflowOutput(t, 0, log, windowAt(0, stop), "", windowAt(3, tail))
	if got.code != 0 || got.out != log {
		t.Fatalf("got %+v", got)
	}
	excludes(t, got.err, "output may be incomplete")
}
