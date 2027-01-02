package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// The 124 timed windows are followed by wait and one final window.
const restOffset = windowCount + 2

// Count output records, including a final fragment. Matching by content
// would lose real repetitions when switching from windows to the command.
func (f *follower) writeOutput(lines []byte) error {
	if err := f.api.ctx.Err(); err != nil || len(lines) == 0 {
		return err
	}
	n, err := f.stdout.Write(lines)
	if err != nil {
		return err
	}
	if n != len(lines) {
		return io.ErrShortWrite
	}
	f.shown += bytes.Count(lines, []byte("\n"))
	if lines[n-1] != '\n' {
		f.shown++
	}
	return nil
}

// Window names are command output. Only the step numbers relative to
// the background command identify the windows, wait and final remainder.
func (f *follower) showWindows(p job) error {
	if f.lastWindow == f.commandNumber+restOffset {
		return nil
	}
	var command, rest jobStep
	for _, s := range p.Steps {
		// Before windows, the command could immediately follow checkout.
		if s.Number == 3 && s.Name == "offload" {
			f.commandNumber, f.lastWindow = s.Number, s.Number
		}
		if s.Number == f.commandNumber && s.Name == "offload" {
			command = s
		}
		if s.Number == f.commandNumber+restOffset {
			rest = s
			break
		}
		// A poll can omit a step. Wait for the next poll to fill the
		// hole before showing anything beyond it.
		if f.gap || s.Number != f.lastWindow+1 || s.Number > f.commandNumber+windowCount {
			continue
		}
		if s.Conclusion == "skipped" {
			// Only skip the unused windows after a real one.
			f.gap = f.lastWindow == f.commandNumber
			f.lastWindow = s.Number
			continue
		}
		if s.Status != "completed" {
			continue
		}
		window := f.readWindow(p.ID, s)
		if err := f.writeOutput(window.lines); err != nil {
			return err
		}
		f.gap = window.cut
		f.lastWindow = s.Number
	}
	// The command and final window can finish before the run ends.
	if !f.completed && rest.Status != "completed" {
		return nil
	}
	switch command.Conclusion {
	case "success", "failure", "cancelled", "timed_out":
		if err := f.finishOutput(p.ID, command, rest); err != nil {
			return err
		}
		f.lastWindow = f.commandNumber + restOffset
	}
	return nil
}

// The step after wait can include lines printed after GitHub closed
// the cancelled command's log. Keep them even if a window was cut.
func (f *follower) finishOutput(id int64, command, rest jobStep) error {
	interrupted := command.Conclusion == "cancelled" || command.Conclusion == "timed_out"
	gap := f.gap || f.lastWindow < command.Number+windowCount
	var tail outputWindow
	switch {
	case rest.Conclusion == "skipped":
		// The command finished in an earlier window.
	case rest.Status != "completed":
		gap = true
	default:
		tail = f.readWindow(id, rest)
		if err := f.api.ctx.Err(); err != nil {
			return err
		}
		if tail.cut {
			gap = true
			if interrupted {
				fmt.Fprintln(f.stderr, "  output may be incomplete: could not read the final window")
			}
		} else if tail.positioned {
			gap = tail.from > f.shown
		}
	}
	if gap {
		if err := f.fillGap(id, command, tail); err != nil {
			return err
		}
		// Without a position, only a cancelled command can have more
		// output after its own log ends.
		if !tail.positioned && !interrupted {
			return nil
		}
	}
	// The last window can start before the end of the command log,
	// or before the end of a chunk the interrupted window printed.
	if tail.positioned {
		for i := tail.from; i < f.shown && len(tail.lines) > 0; i++ {
			_, tail.lines, _ = bytes.Cut(tail.lines, []byte("\n"))
		}
	}
	return f.writeOutput(tail.lines)
}

// Stream only the missing records. A complete final window knows
// whether the last line had a newline, even if GitHub supplied one.
func (f *follower) fillGap(id int64, command jobStep, tail outputWindow) error {
	var writeErr error
	index := 0
	err := f.streamStep(id, command, func(line string) error {
		index++
		if index <= f.shown || tail.positioned && !tail.cut && index > tail.from {
			return nil
		}
		writeErr = f.writeOutput([]byte(line))
		return writeErr
	})
	if writeErr != nil {
		return writeErr
	}
	if err != nil {
		if f.api.ctx.Err() != nil {
			return f.api.ctx.Err()
		}
		fmt.Fprintln(f.stderr, "  output may be incomplete: cannot read the command step log")
	} else if tail.positioned && f.shown < tail.from {
		fmt.Fprintln(f.stderr, "  output may be incomplete: the command log ends before the final window")
	}
	return nil
}

func (f *follower) streamStep(id int64, step jobStep, emit func(string) error) error {
	log, err := f.api.stepLog(id, step.Number, nil)
	if err != nil {
		return err
	}
	defer log.Close()
	return readLog(log, step.Conclusion != "success", emit)
}

type outputWindow struct {
	lines      []byte
	cut        bool
	from       int
	positioned bool
}

// A failed download can be retried until we commit any bytes to stdout.
// If every attempt breaks, retain the longest prefix of whole lines.
func (f *follower) readWindow(id int64, step jobStep) outputWindow {
	var best outputWindow
	_, err := f.api.stepLog(id, step.Number, func(log io.Reader) error {
		var body bytes.Buffer
		readErr := readLog(log, step.Conclusion != "success", func(line string) error {
			_, err := body.WriteString(line)
			return err
		})
		window, err := parseWindow(body.Bytes())
		// A cancelled shell can stop before it prints either marker.
		if readErr == nil && step.Conclusion != "success" {
			best = window
			best.cut = window.cut || err != nil
			return nil
		}
		if err != nil {
			return err
		}
		if readErr == nil && !window.cut {
			best = window
			return nil
		}
		if len(window.lines) > len(best.lines) {
			best = window
		}
		if readErr != nil {
			return readErr
		}
		return errors.New("missing output window resume marker")
	})
	if err != nil {
		best.cut = true
	}
	return best
}

func parseWindow(body []byte) (outputWindow, error) {
	var window outputWindow
	open, lines, ok := bytes.Cut(body, []byte("\n"))
	if at, found := strings.CutPrefix(string(open), "offload-from "); found {
		n, err := strconv.Atoi(strings.TrimSpace(at))
		if err != nil || n < 0 {
			return outputWindow{}, errors.New("invalid output window position")
		}
		window.from, window.positioned = n, true
		open, lines, ok = bytes.Cut(lines, []byte("\n"))
	}
	token, stop := bytes.CutPrefix(bytes.TrimSuffix(open, []byte("\r")), []byte("::stop-commands::"))
	if !ok || !stop || len(token) == 0 {
		return outputWindow{}, errors.New("missing output window stop marker")
	}
	// The runner can mask both tokens as "***". Only the final line
	// closes the window, even when the command printed the same text.
	complete := lines[:bytes.LastIndexByte(lines, '\n')+1]
	lines = bytes.TrimSuffix(lines, []byte("\n"))
	at := bytes.LastIndexByte(lines, '\n') + 1
	resume := "::" + string(token) + "::"
	last := strings.TrimSuffix(string(lines[at:]), "\r")
	lines = lines[:at]
	switch last {
	case resume:
	case resume + "no-newline":
		lines = bytes.TrimSuffix(lines, []byte("\n"))
	default:
		window.lines, window.cut = complete, true
		return window, nil
	}
	window.lines = lines
	return window, nil
}

// The runner prefixes the first timestamp of each 2 MiB block with a BOM.
var timestamp = regexp.MustCompile(`^\x{FEFF}?\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z `)

func readLog(body io.Reader, failed bool, emit func(string) error) error {
	r := bufio.NewReader(body)
	header := false
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if len(line) == 0 {
			return nil
		}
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
			if writeErr := emit(line); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}
