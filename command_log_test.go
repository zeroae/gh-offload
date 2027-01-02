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

func TestSuspendedWorkflowCommandsSpanMissingWindow(t *testing.T) {
	steps := pushedSteps(t, "true")
	dir := t.TempDir()
	if out, err := shellStep(t, dir, steps[1].Run).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %q (%v)", out, err)
	}
	const token = "syntheticResume"
	const first = "::debug file=a::x\n::stop-commands::" + token + "\n"
	const second = "::debug::literal\none\n::debug::literal\n"
	const missing = "::debug::literal\none\n::add-matcher::literal\n"
	const resumed = "::add-matcher::literal\n::" + token + "::\n::add-matcher::matcher.json\nthree\n"
	masked := func(s string) string { return strings.ReplaceAll(s, token, "***") }
	var windows []string
	for _, chunk := range []string{first, second, missing, resumed, "four\n"} {
		cmd := shellStep(t, dir, `d=$RUNNER_TEMP/offload
cat >> "$d/log"
bash "$d/show-window" 0`)
		cmd.Stdin = strings.NewReader(chunk)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%q (%v)", raw, err)
		}
		body := string(raw)
		header, _, _ := strings.Cut(body, "\n")
		excludes(t, header, token)
		windows = append(windows, masked(body))
	}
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
