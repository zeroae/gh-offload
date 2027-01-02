package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"regexp"
	"strconv"
	"strings"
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

const stopCommand = "::stop-commands::"

// Only the replay knows which records were in the source. Keep the
// ordinary output as one digest and retain possible commands in runs.
// Both are local evidence from GitHub's already masked replay.
type outputCursor struct {
	outputPosition
	ordinary maphash.Hash
	blocks   []commandBlock
	marker   string
	rendered bool
}

type commandBlock struct {
	after int
	lines []string
}

func (p *outputCursor) add(lines []byte) {
	for line := range bytes.Lines(lines) {
		p.records++
		if commandCandidate.Match(line) {
			if p.trailing == 0 {
				p.blocks = append(p.blocks, commandBlock{after: p.records - 1 - p.commands})
			}
			block := &p.blocks[len(p.blocks)-1]
			block.lines = append(block.lines, strings.TrimSuffix(string(line), "\n"))
			p.commands++
			p.trailing++
		} else {
			p.trailing = 0
			p.ordinary.Write(bytes.TrimSuffix(line, []byte("\n")))
			p.ordinary.WriteByte('\n')
		}
	}
}

// The enclosing ordinary records determine the range. Check for
// contradictory evidence inside it, such as a different literal or an
// unrelated diagnostic. No tag establishes a position or a record count.
func (b commandBlock) check(log []string) (rendered, ok bool) {
	seen := make(map[string]bool, len(b.lines))
	for _, line := range b.lines {
		seen[line] = true
	}
	for i, raw := range log {
		line := strings.TrimSuffix(raw, "\n")
		if seen[line] {
			continue
		}
		rendered = true
		if i > 0 && !commandCandidate.MatchString(line) {
			continue // possible continuation, never replayed
		}
		tag, _, found := strings.Cut(line, "]")
		if !found || !strings.HasPrefix(tag, "##[") {
			return false, false
		}
		// Only a tag present in this block can belong to its rendering.
		label := "::" + strings.ToLower(tag[3:])
		found = false
		for _, shown := range b.lines {
			text := strings.ToLower(strings.TrimSpace(shown))
			if strings.HasPrefix(text, label+"::") || strings.HasPrefix(text, label+" ") {
				found = true
				break
			}
		}
		if !found {
			return false, false
		}
	}
	return rendered, true
}

// Verify the complete ordinary prefix from its known start. A known
// right boundary also bounds untagged continuations of the last block.
// Never search ahead for a matching literal among repeated records.
func (p *outputCursor) match(log []string, limit int) (int, bool) {
	var ordinary maphash.Hash
	ordinary.SetSeed(p.ordinary.Seed())
	offset, n := 0, 0
	consume := func(until int) bool {
		for n < until {
			if offset >= len(log) || commandCandidate.MatchString(log[offset]) {
				return false
			}
			ordinary.WriteString(strings.TrimSuffix(log[offset], "\n"))
			ordinary.WriteByte('\n')
			offset++
			n++
		}
		return true
	}
	literals := p.records - p.commands
	for i, block := range p.blocks {
		if !consume(block.after) {
			return 0, false
		}
		start := offset
		switch {
		case limit >= 0 && i == len(p.blocks)-1:
			offset = limit - (literals - n)
		case n == literals:
			// At an open end the displayed records must actually be
			// present, including literals during either suspension form.
			for _, line := range block.lines {
				if offset == len(log) || strings.TrimSuffix(log[offset], "\n") != line &&
					!(len(block.lines) == 1 && offset+1 == len(log)) {
					return 0, false
				}
				offset++
			}
		default:
			for offset < len(log) && commandCandidate.MatchString(log[offset]) {
				offset++
			}
		}
		if offset < start || offset > len(log) || n == literals && offset == start {
			return 0, false
		}
		changed, ok := block.check(log[start:offset])
		if !ok {
			return 0, false
		}
		p.rendered = p.rendered || changed
	}
	if !consume(literals) || ordinary.Sum64() != p.ordinary.Sum64() {
		return 0, false
	}
	return offset, true
}

func (f *follower) writeWindow(window outputWindow) error {
	lines := window.lines
	if window.cut && window.marker != "" {
		f.position.marker = window.marker
	} else if len(lines) > 0 {
		f.position.marker = ""
	}
	if err := f.writeOutput(lines); err != nil {
		return err
	}
	f.position.add(lines)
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
		if err := f.writeWindow(window); err != nil {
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

// Each positioned window bounds the preceding gap. Keep it until the
// corresponding range of the command log has been checked on both sides.
// A missing count of -1 means the remainder, with no known end position.
type outputGap struct {
	missing, commands, trailing int
	lines                       []byte
	count, right                int
	marker                      string
}

// Prefer replay, which knows the last line ending. A cut write can
// overlap the next window if the runner didn't save its position.
func (f *follower) finishOutput(p job, command jobStep) error {
	interrupted := command.Conclusion == "cancelled" || command.Conclusion == "timed_out"
	gap, last := f.gap, f.lastWindow
	pos := f.position.outputPosition
	var gaps []outputGap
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
			gap = gap || final && interrupted
			continue
		}
		window := f.readWindow(p.ID, s)
		if err := f.api.ctx.Err(); err != nil {
			return err
		}
		g := outputGap{right: -1}
		if window.positioned {
			from := window.from
			if from.records > pos.records {
				g.missing = from.records - pos.records
				g.commands = from.commands - pos.commands
				g.trailing = min(from.trailing, g.missing)
				pos = from
			}
			for i := from.records; i < pos.records && len(window.lines) > 0; i++ {
				_, window.lines, _ = bytes.Cut(window.lines, []byte("\n"))
			}
		} else if gap && len(window.lines) > 0 {
			// An unpositioned replay cannot be spliced into a gap.
			continue
		}
		if len(gaps) == 0 && g.missing == 0 {
			if err := f.writeWindow(window); err != nil {
				return err
			}
			pos = f.position.outputPosition
		} else if g.missing > 0 || len(window.lines) > 0 {
			g.lines = window.lines
			if window.cut {
				g.marker = window.marker
			}
			for line := range bytes.Lines(g.lines) {
				g.count++
				pos.records++
				if commandCandidate.Match(line) {
					pos.commands++
				}
			}
			gaps = append(gaps, g)
		}
		gap = window.cut
	}
	if (gap || last < f.commandNumber+restOffset) && (command.Number != 0 || last > f.commandNumber) {
		gaps = append(gaps, outputGap{missing: -1, right: -1})
	}
	if len(gaps) == 0 {
		return nil
	}
	return f.recoverOutput(p.ID, command, gaps)
}

// A cancelled command log can end before the last replay does.
// Compare all available overlap and never look ahead for a match.
func matchesWindow(log []string, start int, lines []byte) bool {
	if start < 0 || start > len(log) {
		return false
	}
	for line := range bytes.Lines(lines) {
		if start == len(log) {
			break
		}
		if strings.TrimSuffix(log[start], "\n") != strings.TrimSuffix(string(line), "\n") {
			return false
		}
		start++
	}
	return true
}

// Agreement on length alone is insufficient: an omission and an
// expansion can cancel. Check both counts and the trailing run against
// the source. A tagged rendering is not proof of literal replay.
func (g outputGap) literal(log []string, preceding string) bool {
	if len(log) != g.missing {
		return false
	}
	candidates, trailing := 0, 0
	next, _, _ := bytes.Cut(g.lines, []byte("\n"))
	for i, line := range log {
		if commandCandidate.MatchString(line) {
			// A later command might have changed masking. The command
			// log alone cannot establish what the replay would show.
			if line != preceding && strings.TrimSuffix(line, "\n") != string(next) &&
				(i != 0 || g.commands != 1 || strings.HasPrefix(line, "##[")) {
				return false
			}
			candidates++
			trailing++
		} else {
			trailing = 0
		}
	}
	return candidates == g.commands && trailing == g.trailing
}

// Verify the whole interval before releasing any part. A terminal gap
// has no source count to distinguish a tag or a continuation from data.
func (g outputGap) verified(log []string, left, right int, prefix *outputCursor) ([]string, bool) {
	lines := log[left:min(right, len(log))]
	if g.missing < 0 || g.commands == 0 {
		for i, line := range lines {
			if commandCandidate.MatchString(line) && !(i == 0 && strings.TrimSuffix(line, "\n") == prefix.marker) {
				return nil, false
			}
		}
		return lines, right <= len(log)
	}
	if g.commands < 0 || g.commands > g.missing || g.trailing > g.commands {
		return nil, false
	}
	var preceding string
	if prefix.trailing > 0 {
		last := prefix.blocks[len(prefix.blocks)-1].lines
		preceding = last[len(last)-1] + "\n"
	}
	if g.literal(lines, preceding) {
		return lines, true
	}
	// A missing command might have rendered any number of records.
	// With no trailing candidates, the last source record was ordinary.
	if g.right >= 0 && g.trailing == 0 && len(lines) > 0 && !commandCandidate.MatchString(lines[len(lines)-1]) {
		return lines[len(lines)-1:], false
	}
	return nil, false
}

// Work backwards through exact replay and ordinary gaps. Stop at the
// first unknown rendering. A cancelled log may end before the replay.
func boundGaps(log []string, gaps []outputGap) int {
	end := len(log)
	for i := len(gaps) - 1; i >= 0; i-- {
		g := &gaps[i]
		end -= g.count
		if g.missing < 0 || !matchesWindow(log, end, g.lines) {
			return -1
		}
		g.right = end
		if g.commands != 0 {
			return -1
		}
		end -= g.missing
	}
	return end
}

func (f *follower) recoverOutput(id int64, command jobStep, gaps []outputGap) error {
	var log []string
	var readErr error
	if command.Number == 0 {
		readErr = errors.New("missing command conclusion")
	} else {
		readErr = f.streamStep(id, command, func(line string) error {
			log = append(log, line)
			return nil
		})
	}
	if err := f.api.ctx.Err(); err != nil {
		return err
	}
	limit := -1
	if readErr == nil {
		limit = boundGaps(log, gaps)
	}
	prefix := &f.position
	left, aligned := prefix.match(log, limit)

	warn := readErr != nil
	for i, g := range gaps {
		right := g.right
		if g.missing < 0 {
			right = len(log)
		} else if aligned && (g.commands == 0 || right < 0) {
			right = left + g.missing
		}
		end := right + g.count
		matched := matchesWindow(log, right, g.lines)
		visible := outputCursor{marker: g.marker}
		visible.add(g.lines)
		if !matched && right >= 0 && right < len(log) {
			length, ok := visible.match(log[right:], -1)
			if ok {
				matched, end = true, right+length
			}
		}
		if prefix.rendered && g.right < 0 && left < len(log) {
			// An ordinary-looking line can be a continuation of a
			// rendered command. A repeated word cannot re-anchor it.
			aligned, matched = false, false
		}
		if g.missing != 0 {
			ok := aligned && right >= left && (right > len(log) || matched)
			var lines []string
			if f.commandNumber == 3 && g.missing < 0 && f.lastWindow == 3 {
				// Older jobs with no replay have only the command log.
				lines = log
			} else if ok {
				lines, ok = g.verified(log, left, right, prefix)
			}
			if !ok && g.commands > 0 && g.right < 0 {
				// A continuation can look exactly like this window.
				// Only an independent bound can establish its end.
				matched = matched && i+1 < len(gaps) && gaps[i+1].right >= 0 &&
					gaps[i+1].commands == 0 && end == gaps[i+1].right-gaps[i+1].missing
			}
			warn = warn || !ok
			if prefix.records > 0 && (len(lines) > 0 || len(g.lines) > 0) && strings.HasSuffix(prefix.marker, "no-newline") {
				if err := f.writeOutput([]byte("\n")); err != nil {
					return err
				}
			}
			for _, line := range lines {
				if err := f.writeOutput([]byte(line)); err != nil {
					return err
				}
			}
		}
		if err := f.writeOutput(g.lines); err != nil {
			return err
		}
		prefix = &visible
		aligned = matched && end <= len(log)
		left = end
	}
	if warn {
		fmt.Fprintln(f.stderr, "  output may be incomplete: cannot verify missing lines in the command step log")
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
	marker     string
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
	window.marker = last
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
