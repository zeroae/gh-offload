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
	"unicode"
)

// The 124 timed windows are followed by wait and one final window.
const restOffset = windowCount + 2

// show-window counts records that could be workflow commands, even
// while processing is suspended. A gap can lose any number of these.
// Neither side needs a list of commands enabled by a particular runner.
// As in show-window's C locale, [:graph:] covers only printable ASCII
// other than space. This allows Unicode whitespace before a command.
var commandCandidate = regexp.MustCompile(`^[^[:graph:]]*::.*::|##\[`)

type outputPosition struct {
	records, commands, trailing int
}

type outputCursor struct {
	outputPosition
	resume string
	prefix replayPrefix
}

// Keep one digest for all literal records and the positions of possible
// omissions. Use only the masked records received from GitHub. No digest
// or command text is published in a window position.
type replayPrefix struct {
	literals int
	digest   maphash.Hash
	commands []replayCommand
}

type replayCommand struct {
	after              int
	literal, rewritten uint64
}

func (p *outputCursor) advance(line string, replay bool) {
	p.records++
	line = strings.TrimSuffix(line, "\n")
	if commandCandidate.MatchString(line) {
		p.commands++
		p.trailing++
	} else {
		p.trailing = 0
	}
	// Stop, resume and everything in between must appear literally.
	// Compare the token as masked by GitHub in both logs.
	trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
	if p.resume != "" {
		if trimmed == p.resume {
			p.resume = ""
		}
	} else if len(trimmed) >= len(stopCommand) && strings.EqualFold(trimmed[:len(stopCommand)], stopCommand) {
		p.resume = "::" + trimmed[len(stopCommand):] + "::"
	} else if replay && p.trailing > 0 && p.prefix.command(line, trimmed) {
		return
	}
	if replay {
		p.prefix.literals++
		p.prefix.digest.WriteString(line)
		p.prefix.digest.WriteByte('\n')
	}
}

const stopCommand = "::stop-commands::"

// The runner can echo a command, consume it, or turn e.g. ::group::X
// into ##[group]X. Require the same tag and payload for a rewrite.
func (p *replayPrefix) command(line, trimmed string) bool {
	rewritten := line
	if body, ok := strings.CutPrefix(trimmed, "::"); ok && strings.Contains(body, "::") {
		header, data, _ := strings.Cut(body, "::")
		name, _, _ := strings.Cut(header, " ")
		rewritten = "##[" + strings.ToLower(name) + "]" + data
	} else if _, body, ok := strings.Cut(line, "##["); !ok || !strings.Contains(body, "]") {
		return false
	}
	seed := p.digest.Seed()
	p.commands = append(p.commands, replayCommand{p.literals, maphash.String(seed, line), maphash.String(seed, rewritten)})
	return true
}

// Consume the displayed prefix from its known start. Never search ahead
// for a matching line: adjacent identical records are independent output.
func (p *replayPrefix) matches(peek func() string, consume func()) bool {
	var digest maphash.Hash
	digest.SetSeed(p.digest.Seed())
	for i := 0; i <= p.literals; i++ {
		for len(p.commands) > 0 && p.commands[0].after == i {
			command := p.commands[0]
			p.commands = p.commands[1:]
			sum := maphash.String(digest.Seed(), strings.TrimSuffix(peek(), "\n"))
			if sum == command.literal || sum == command.rewritten {
				consume()
			} else if i == p.literals && peek() == "" {
				// A missing trailing record could have been literal output,
				// including during either form of command suspension.
				return false
			} else if i == p.literals && len(p.commands) == 0 && strings.HasPrefix(peek(), "##[") {
				// An unexpected diagnostic after the last displayed
				// command might be its rewrite, not part of the gap.
				return false
			}
		}
		if i == p.literals {
			break
		}
		line := peek()
		if line == "" {
			return false
		}
		// GitHub frames even an unterminated final record with a newline.
		digest.WriteString(strings.TrimSuffix(line, "\n"))
		digest.WriteByte('\n')
		consume()
	}
	return digest.Sum64() == p.digest.Sum64()
}

func (f *follower) writeWindow(lines []byte) error {
	if err := f.writeOutput(lines); err != nil {
		return err
	}
	for line := range bytes.Lines(lines) {
		f.position.advance(string(line), true)
	}
	return nil
}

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
		if err := f.writeWindow(window.lines); err != nil {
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
func (f *follower) commandLog(id int64, command jobStep) (fill func(*outputWindow) error, closeLog func()) {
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
	var pending string
	peek := func() string {
		if pending == "" {
			pending, _ = next()
		}
		return pending
	}
	consume := func() { pending = "" }
	failed := false
	fill = func(window *outputWindow) error {
		p := &f.position
		// A later positioned window remains usable even when the
		// command log is missing, truncated or cannot be aligned.
		if window != nil {
			if window.from.records <= p.records {
				return nil
			}
			defer func() { p.outputPosition = window.from }()
		}
		if failed {
			return nil
		}
		fail := func(reason string) error {
			failed = true
			stop()
			if err := f.api.ctx.Err(); err != nil {
				return err
			}
			fmt.Fprintln(f.stderr, "  output may be incomplete:", reason)
			return nil
		}
		const missing = "cannot recover missing lines from the command step log"
		const mismatch = "workflow commands left the command log out of alignment"
		if !p.prefix.matches(peek, consume) {
			if logErr != nil {
				return fail(missing)
			}
			return fail(mismatch)
		}
		p.prefix = replayPrefix{}
		for window == nil || p.records < window.from.records {
			line := peek()
			if line == "" {
				if logErr != nil || window != nil {
					return fail(missing)
				}
				break
			}
			if window != nil && !window.inGap(p, line) {
				if commandCandidate.MatchString(line) {
					// This could be a command from either side of the
					// boundary. No later gap can safely reuse the cursor.
					return fail(mismatch)
				}
				fmt.Fprintln(f.stderr, "  output may be incomplete: the command log omitted workflow commands")
				break
			}
			if p.resume == "" && (p.trailing > 0 || window != nil && window.from.commands > p.commands) &&
				strings.HasPrefix(line, "##[error]Unable to process command") {
				return fail(mismatch)
			}
			if err := f.writeOutput([]byte(line)); err != nil {
				return err
			}
			p.advance(line, false)
			consume()
		}
		return nil
	}
	return fill, stop
}

// The window position bounds how many records may be absent. Once all
// ordinary records are accounted for, only trailing candidates can still
// belong to the gap. During suspension they are literal. Otherwise a
// following ordinary record separates them from the next window.
func (w *outputWindow) inGap(p *outputCursor, line string) bool {
	if w.from.records-p.records > w.from.commands-p.commands {
		return true
	}
	if w.from.trailing <= p.trailing || !commandCandidate.MatchString(line) {
		return false
	}
	first, _, _ := bytes.Cut(w.lines, []byte("\n"))
	return p.resume != "" || len(w.lines) > 0 && !commandCandidate.Match(first)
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
			if err := fill(&window); err != nil {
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
		if err := f.writeWindow(window.lines); err != nil {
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
	complete := false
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
			complete = readErr == nil && !window.cut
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
	// A literal can look like a closing marker at a broken read boundary.
	// Keep its framing evidence, but only a complete download proves coverage.
	best.cut = !complete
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
	token, stop := bytes.CutPrefix(bytes.TrimSuffix(open, []byte("\r")), []byte(stopCommand))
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
