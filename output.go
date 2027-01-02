package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"regexp"
	"strconv"
	"strings"
)

// The 124 timed windows are followed by wait and one final window.
const restOffset = windowCount + 2

// Actions consumes these in the command log. Inside stop-commands the
// same records are literal output and count toward window positions.
var hiddenCommand = regexp.MustCompile(`(?im)^[ \t]*::(?:debug|add-mask)::`)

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
	f.hidden += len(hiddenCommand.FindAllIndex(lines, -1))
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
	ended := command.Conclusion == "success" || command.Conclusion == "failure" ||
		command.Conclusion == "cancelled" || command.Conclusion == "timed_out"
	if !f.completed && (!ended || rest.Status != "completed") {
		return nil
	}
	if command.Conclusion == "skipped" {
		return nil
	}
	if !ended {
		command = jobStep{} // Never probe a running or missing command.
	}
	if err := f.finishOutput(p, command); err != nil {
		return err
	}
	f.lastWindow = f.commandNumber + restOffset
	return nil
}

// Open the command log on the first gap. Pull only up to the next
// window's position (-1 for EOF), sharing one stream across gaps.
func (f *follower) commandLog(id int64, command jobStep) (fill func(int) error, closeLog func()) {
	var logErr error
	next, stop := iter.Pull(func(yield func(string) bool) {
		if command.Number == 0 {
			logErr = errors.New("missing command conclusion")
			return
		}
		logErr = f.streamStep(id, command, func(line string) error {
			if !yield(line) {
				return io.EOF
			}
			return nil
		})
	})
	index := 0
	fill = func(until int) error {
		for until < 0 || f.shown < until {
			line, ok := next()
			if !ok {
				if err := f.api.ctx.Err(); err != nil {
					return err
				}
				if logErr != nil || f.shown < until {
					fmt.Fprintln(f.stderr, "  output may be incomplete: cannot recover missing lines from the command step log")
					f.shown = max(f.shown, until)
				}
				break
			}
			index++
			if index+f.hidden > f.shown {
				if err := f.writeOutput([]byte(line)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return fill, stop
}

// Prefer the replay windows, which know the final line ending. A cut
// write may overlap the next window if its position was not saved.
func (f *follower) finishOutput(p job, command jobStep) error {
	fill, closeLog := f.commandLog(p.ID, command)
	defer closeLog()
	interrupted := command.Conclusion == "cancelled" || command.Conclusion == "timed_out"
	gap, last := f.gap, f.lastWindow
	for _, s := range p.Steps {
		offset := s.Number - f.commandNumber
		if s.Number <= last || offset > restOffset || offset == restOffset-1 {
			continue
		}
		final := offset == restOffset
		if final {
			last++ // wait has no output
		}
		gap = gap || s.Number != last+1
		last = s.Number
		if s.Status != "completed" {
			gap = true
			continue
		}
		if s.Conclusion == "skipped" {
			// Cancellation can skip the remainder between timed windows.
			gap = gap || final && interrupted
			continue
		}
		window := f.readWindow(p.ID, s)
		if err := f.api.ctx.Err(); err != nil {
			return err
		}
		if window.positioned {
			// A missing window can itself contain records the runner hid.
			if window.hidden > f.hidden {
				fmt.Fprintln(f.stderr, "  output may be incomplete: the command log omitted workflow commands")
				f.shown += window.hidden - f.hidden
				f.hidden = window.hidden
			}
			if err := fill(window.from); err != nil {
				return err
			}
			for i := window.from; i < f.shown && len(window.lines) > 0; i++ {
				_, window.lines, _ = bytes.Cut(window.lines, []byte("\n"))
			}
		} else if gap && len(window.lines) > 0 {
			// Without a position we can only use one source for the suffix.
			before := f.shown
			if err := fill(-1); err != nil {
				return err
			}
			if f.shown > before && !interrupted {
				return nil
			}
		}
		if err := f.writeOutput(window.lines); err != nil {
			return err
		}
		gap = window.cut
		if final && gap && interrupted {
			fmt.Fprintln(f.stderr, "  output may be incomplete: could not read the final window")
		}
	}
	if (gap || last < f.commandNumber+restOffset) && (command.Number != 0 || last > f.commandNumber) {
		return fill(-1)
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
	hidden     int
	positioned bool
}

// Compare whole records as replayed. A complete retry may tell us
// the last newline in a broken download was only framing.
func (w outputWindow) replaySize() int {
	n := len(w.lines)
	if n > 0 && w.lines[n-1] != '\n' {
		n++
	}
	return n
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
		// An interrupted shell can stop before either marker. End retries
		// on a finished download without losing a longer prefix.
		if readErr == nil && step.Conclusion != "success" {
			if err != nil || window.replaySize() < best.replaySize() {
				best.cut = true
			} else {
				best = window
			}
			return nil
		}
		if err != nil {
			return err
		}
		if readErr == nil && !window.cut {
			best = window
			return nil
		}
		if window.replaySize() > best.replaySize() {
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
		position, hidden, hasHidden := strings.Cut(strings.TrimSpace(at), " ")
		n, err := strconv.Atoi(position)
		if err != nil || n < 0 {
			return outputWindow{}, errors.New("invalid output window position")
		}
		if hasHidden {
			window.hidden, err = strconv.Atoi(hidden)
			if err != nil || window.hidden < 0 || window.hidden > n {
				return outputWindow{}, errors.New("invalid hidden record count")
			}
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
