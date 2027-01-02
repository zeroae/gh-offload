package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"iter"
	"regexp"
	"strconv"
	"strings"
)

// The 124 timed windows are followed by wait and one final window.
const restOffset = windowCount + 2

// The runner may consume these commands or log them literally while
// processing is suspended. Count candidates in both sources, just as
// show-window does, without trying to identify a masked resume token.
const commandNames = `(debug|add-mask|add-matcher)`

var workflowCommand = regexp.MustCompile(`(?i)^[[:space:]]*::` + commandNames + `( .*)?::|##\[` + commandNames + `( [^]]*)?\]`)

type outputPosition struct {
	records, commands, trailing int
}

func (p outputPosition) ordinary() int { return p.records - p.commands }

// Verify that the ordinary prefix agrees before appending to it. A
// failed matcher, for example, can add runner diagnostics to one log.
// Only the already masked log records enter this in-memory check.
type outputCursor struct {
	outputPosition
	prefix maphash.Hash
}

func (p *outputCursor) advance(line []byte) {
	p.records++
	if workflowCommand.Match(line) {
		p.commands++
		p.trailing++
	} else {
		p.trailing = 0
		p.prefix.Write(line)
	}
}

// Stop and resume records appear in both logs. Between them, adjacent
// literal commands can straddle a window boundary, even with no ordinary
// record in between. Count their positions relative to the last one.
func (p outputPosition) after(other outputPosition) bool {
	a, b := p.ordinary(), other.ordinary()
	return a > b || a == b && p.trailing > other.trailing
}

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
	for line := range bytes.Lines(lines) {
		f.position.advance(line)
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
// window's position (nil for EOF), sharing one stream across gaps.
func (f *follower) commandLog(id int64, command jobStep) (fill func(*outputPosition) error, closeLog func()) {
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
	var index outputCursor
	index.prefix.SetSeed(f.position.prefix.Seed())
	var pending string
	fill = func(until *outputPosition) error {
		// The total record count is also a hard limit when an older
		// marker supplies no separate count of potential commands.
		for until == nil || f.position.records < until.records && until.after(f.position.outputPosition) {
			if pending == "" {
				line, ok := next()
				if !ok {
					if err := f.api.ctx.Err(); err != nil {
						return err
					}
					if logErr != nil || index.ordinary() < f.position.ordinary() ||
						until != nil && f.position.records < until.records {
						fmt.Fprintln(f.stderr, "  output may be incomplete: cannot recover missing lines from the command step log")
					}
					break
				}
				index.advance([]byte(line))
				pending = line
			}
			// The last command(s) in the gap may have been consumed.
			// Keep the first record beyond them for the next gap.
			if until != nil && index.after(*until) {
				break
			}
			// An error processing a command right at the boundary
			// can follow an otherwise identical ordinary prefix.
			unseen := index.after(f.position.outputPosition)
			mismatch := f.position.commands > 0 && index.trailing == 0 &&
				index.ordinary() == f.position.ordinary() && index.prefix.Sum64() != f.position.prefix.Sum64()
			atCommand := f.position.trailing > 0 || until != nil && until.commands > f.position.commands
			if mismatch || unseen && atCommand && strings.HasPrefix(pending, "##[error]Unable to process command") {
				fmt.Fprintln(f.stderr, "  output may be incomplete: workflow commands left the command log out of alignment")
				stop()
				pending = ""
				break
			}
			if unseen {
				if err := f.writeOutput([]byte(pending)); err != nil {
					return err
				}
			}
			pending = ""
		}
		if until != nil && f.position.records < until.records {
			if until.commands > f.position.commands {
				fmt.Fprintln(f.stderr, "  output may be incomplete: the command log omitted workflow commands")
			}
			f.position.outputPosition = *until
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
			if err := fill(&window.from); err != nil {
				return err
			}
			for i := window.from.records; i < f.position.records && len(window.lines) > 0; i++ {
				_, window.lines, _ = bytes.Cut(window.lines, []byte("\n"))
			}
		} else if gap && len(window.lines) > 0 {
			// Without a position we can only use one source for the suffix.
			before := f.position.records
			if err := fill(nil); err != nil {
				return err
			}
			if f.position.records > before && !interrupted {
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
		return fill(nil)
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
	from       outputPosition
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
	best := outputWindow{cut: true}
	f.api.stepLog(id, step.Number, func(log io.Reader) error {
		var body bytes.Buffer
		readErr := readLog(log, step.Conclusion != "success", func(line string) error {
			_, err := body.WriteString(line)
			return err
		})
		window, err := parseWindow(body.Bytes())
		// A read can fail after the closing marker. At equal lengths
		// only a framed copy tells us whether to keep the last newline.
		if n, saved := window.replaySize(), best.replaySize(); err == nil &&
			(n > saved || n == saved && (best.cut || !window.cut)) {
			best = window
		}
		// An interrupted shell can stop before either marker. End retries
		// on a finished download without losing a longer prefix.
		if readErr == nil && step.Conclusion != "success" {
			return nil
		}
		if err != nil {
			return err
		}
		if readErr != nil {
			return readErr
		}
		if window.cut {
			return errors.New("missing output window resume marker")
		}
		return nil
	})
	return best
}

func parseWindow(body []byte) (outputWindow, error) {
	var window outputWindow
	open, lines, ok := bytes.Cut(body, []byte("\n"))
	if at, found := strings.CutPrefix(string(open), "offload-from "); found {
		fields := strings.Fields(at)
		counts := []*int{&window.from.records, &window.from.commands, &window.from.trailing}
		if len(fields) < 1 || len(fields) > len(counts) {
			return outputWindow{}, errors.New("invalid output window position")
		}
		for i, field := range fields {
			n, err := strconv.Atoi(field)
			if err != nil || n < 0 || i > 0 && n > *counts[i-1] {
				return outputWindow{}, errors.New("invalid output window position")
			}
			*counts[i] = n
		}
		window.positioned = true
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
