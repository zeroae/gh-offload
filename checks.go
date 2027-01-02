package main

import (
	"context"
	"fmt"
	goscanner "go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/betterleaks/betterleaks/config"
	"github.com/betterleaks/betterleaks/detect"
)

var secretName = regexp.MustCompile(`(?i)(^\.env(?:\..+)?$|\.env$|\.(?:pem|key|p12|pfx)$|^id_(?:rsa|dsa|ecdsa|ed25519)$|^(?:credentials|secrets?)(?:\.json|\.ya?ml)?$|^\.(?:netrc|npmrc|pypirc)$)`)

// Use only the embedded rules. Never verify a candidate against a service.
var scanner = sync.OnceValues(func() (*detect.Detector, error) {
	cfg, err := config.Default()
	if err != nil {
		return nil, err
	}
	d := detect.NewDetectorContext(context.Background(), cfg, detect.ValidationOptions{Enabled: false})
	// The library also accepts legacy markers and substrings. Keep the
	// exception to the requested marker on the matching source line.
	d.IgnoreGitleaksAllow = true
	return d, nil
})

var marker = regexp.MustCompile(`\bbetterleaks:allow\b`)

// Scan the whole source so a comment delimiter in a multiline raw
// string cannot exempt a finding. Use physical lines even with //line.
func goAllowLines(body string) map[int]bool {
	allowed := map[int]bool{}
	file := token.NewFileSet().AddFile("", -1, len(body))
	var scan goscanner.Scanner
	scan.Init(file, []byte(body), func(token.Position, string) {}, goscanner.ScanComments)
	for {
		pos, kind, literal := scan.Scan()
		if kind == token.EOF {
			return allowed
		}
		if kind == token.COMMENT {
			line := file.PositionFor(pos, false).Line
			for text := range strings.SplitSeq(literal, "\n") {
				if marker.MatchString(text) {
					allowed[line] = true
				}
				line++
			}
		}
	}
}

// Recognize a limited set of comment forms. Unknown formats have no
// exceptions. Stop at syntax that can introduce data we can't skip safely.
type commentSyntax struct {
	line, alternate string
	open, close     string
	space, prose    bool
	escapes         bool
	stop            string // possible starts of unsupported literals
	raw             string // raw or alternative quote opener
	nested          string // interpolation inside a quoted value
}

func commentsFor(ext string) commentSyntax {
	switch ext {
	case "", ".sh", ".bash", ".zsh":
		return commentSyntax{line: "#", space: true, stop: "<`", nested: "`"}
	case ".py", ".python":
		return commentSyntax{line: "#", escapes: true, nested: "{"}
	case ".yaml", ".yml":
		return commentSyntax{line: "#", space: true, prose: true, stop: "|>`"}
	case ".ini":
		return commentSyntax{line: "#", alternate: ";", space: true, stop: "`"}
	case ".js", ".ts", ".javascript":
		return commentSyntax{line: "//", escapes: true, open: "/*", close: "*/", stop: "/<"}
	case ".c", ".h":
		return commentSyntax{line: "//", escapes: true, open: "/*", close: "*/", raw: `R"`}
	case ".java":
		return commentSyntax{line: "//", escapes: true, open: "/*", close: "*/"}
	case ".css":
		return commentSyntax{open: "/*", close: "*/"}
	case ".sql":
		return commentSyntax{line: "--", open: "/*", close: "*/", stop: "$[", raw: "q'"}
	case ".lua":
		return commentSyntax{line: "--", escapes: true, stop: "["}
	case ".md", ".markdown", ".html":
		return commentSyntax{open: "<!--", close: "-->", prose: true, stop: "<~"}
	case ".txt":
		return commentSyntax{line: "#", alternate: "//", space: true, prose: true}
	}
	return commentSyntax{}
}

func (s commentSyntax) startsLineComment(text string, i int) bool {
	if s.space && i > 0 && text[i-1] != ' ' && text[i-1] != '\t' {
		return false
	}
	return (s.line != "" && strings.HasPrefix(text[i:], s.line)) ||
		(s.alternate != "" && strings.HasPrefix(text[i:], s.alternate))
}

// In prose and YAML, punctuation in a plain label can look like a quote.
// Accept a quoted value only as a complete field, optionally with a comment.
var fieldPrefix = regexp.MustCompile(`^[ \t]*(?:-[ \t]+)?(?:[a-zA-Z0-9_][a-zA-Z0-9_./-]*:[ \t]+)?$`)

func (s commentSyntax) endsField(after string) bool {
	rest := strings.TrimLeft(after, " \t")
	if rest == "" || rest == after {
		return rest == ""
	}
	return s.startsLineComment(rest, 0) || s.open != "" && strings.HasPrefix(rest, s.open)
}

var contraction = regexp.MustCompile(`(?i)(?:^|[ \t])[a-z]+'(?:s|t|re|m|d|ve|ll)\b`)

// A closing quote can be on a later line. Only treat apostrophes as
// punctuation if every one in the file is part of a prose contraction.
func onlyContractions(body string) bool {
	for text := range strings.SplitSeq(body, "\n") {
		if strings.Contains(text, "'") && (strings.Count(text, "'") != 1 || !contraction.MatchString(text)) {
			return false
		}
	}
	return true
}

func allowLines(path, body string) map[int]bool {
	if path == workflowPath || !strings.Contains(body, "betterleaks:allow") {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".go" {
		return goAllowLines(body)
	}

	allowed := map[int]bool{}
	syntax := commentsFor(ext)
	apostrophes := syntax.prose && onlyContractions(body)
	fenced := false
	line := 0
	for raw := range strings.Lines(body) {
		line++
		// Keep the detector's LF line numbers. Other breaks can end a
		// comment before a quote that would otherwise go unnoticed.
		text := strings.TrimSuffix(raw, "\r\n")
		text = strings.TrimSuffix(text, "\n")
		if strings.ContainsAny(text, "\r\v\f\x1c\x1d\x1e\u0085\u2028\u2029") {
			return allowed
		}
		// Java translates Unicode escapes before recognizing comments and quotes.
		if strings.Contains(text, `\u`) && syntax == commentsFor(".java") {
			return allowed
		}
		if syntax == (commentSyntax{}) {
			return allowed // An unsupported fence may contain literal backticks.
		}
		if ext == ".md" || ext == ".markdown" {
			// Use the example's syntax inside a labeled Markdown fence.
			trimmed := strings.TrimLeft(text, " ")
			if lang, ok := strings.CutPrefix(trimmed, "```"); ok {
				if len(text)-len(trimmed) > 3 {
					return allowed // Indented code, not a fence.
				}
				lang = strings.Trim(lang, " \t")
				if fenced && lang == "" {
					syntax = commentsFor(ext)
				} else if !fenced && lang != "" {
					syntax = commentsFor("." + lang)
				} else {
					return allowed
				}
				fenced = !fenced
				continue
			}
		}
		var quote byte
		for i := 0; i < len(text); i++ {
			c, rest := text[i], text[i:]
			if c == '\\' && quote != 0 && syntax.escapes {
				i++
				continue
			}
			if c == '\\' || strings.HasPrefix(rest, "${") || strings.HasPrefix(rest, "$(") {
				return allowed // Escapes and nested expressions vary by dialect.
			}
			if quote != 0 {
				if syntax.nested != "" && strings.HasPrefix(rest, syntax.nested) {
					return allowed
				}
				if c == quote {
					if syntax.prose && !syntax.endsField(text[i+1:]) {
						return allowed
					}
					quote = 0
				}
				continue
			}
			if syntax.line == "--" && strings.HasPrefix(rest, "--") && len(rest) > 2 {
				if strings.Trim(text, " \t-") == "" {
					break // A divider cannot hide a quote.
				}
				if rest[2] == '[' || syntax == commentsFor(".sql") && !strings.ContainsRune(" \t", rune(rest[2])) {
					return allowed // Could be a Lua long comment or SQL subtraction.
				}
			}
			block := syntax.open != "" && strings.HasPrefix(rest, syntax.open)
			if block || syntax.startsLineComment(text, i) {
				// Quotes in a standalone line comment cannot open a value.
				if !block && strings.Trim(text[:i], " \t") == "" && !marker.MatchString(rest) {
					if strings.HasSuffix(strings.TrimRight(rest, " \t"), "\\") {
						return allowed // Possible line continuation.
					}
					break
				}
				// Only accept trailing comments. A quote in the apparent
				// comment could be the end of the value containing it.
				if strings.ContainsAny(rest, "'\"`") {
					return allowed
				}
				comment := rest
				if block {
					body, after, closed := strings.Cut(rest[len(syntax.open):], syntax.close)
					if !closed || strings.TrimSpace(after) != "" || strings.Contains(body, syntax.open) {
						return allowed
					}
					comment = body
				}
				if marker.MatchString(comment) {
					allowed[line] = true
				}
				break
			}
			if n := len(syntax.raw); n > 0 && len(rest) >= n && strings.EqualFold(rest[:n], syntax.raw) {
				return allowed
			}
			if strings.ContainsRune(syntax.stop, rune(c)) {
				return allowed
			}
			if c == '\'' && syntax.prose && apostrophes {
				continue
			}
			if c == '\'' || c == '"' || c == '`' {
				if syntax.prose && !fieldPrefix.MatchString(text[:i]) {
					return allowed
				}
				// Repeated quotes can escape, concatenate or open a literal.
				if strings.HasPrefix(rest, "``") || len(rest) >= 3 && rest[1] == c && rest[2] == c {
					return allowed
				}
				quote = c
			}
		}
		// A stray quote may be punctuation. Never guess where it
		// closes on a later line and resume scanning in quoted data.
		if quote != 0 {
			return allowed
		}
	}
	return allowed
}

func (s *snapshot) check(g gitRepo, o options, untracked map[string]bool) ([]string, error) {
	d, err := scanner()
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	if s.parent != "" {
		diff, err := g.git("diff-tree", "-r", "-z", "--name-only", "--diff-filter=d", "--no-renames", s.parent, s.tree)
		if err != nil {
			return nil, err
		}
		for path := range strings.SplitSeq(diff, "\x00") {
			changed[path] = true
		}
	}
	var problems []string
	if !o.allow[workflowPath] {
		problems = append(problems, checkInputs(d, o)...)
	}
	check := func(path string) bool { return !o.allow[path] && (s.parent == "" || changed[path]) }
	files, issues, err := g.checkFiles(s.tree, "", check)
	s.files = len(files)
	for _, f := range files {
		if untracked[f.path] {
			s.untracked++
		}
	}
	return append(problems, issues...), err
}

// All trees must be free of LFS files. Only the Snapshot's own new or
// changed files go through the size and secret checks.
func (g gitRepo) checkFiles(tree, prefix string, check func(string) bool) ([]blob, []string, error) {
	d, err := scanner()
	if err != nil {
		return nil, nil, err
	}
	paths, err := g.git("ls-tree", "-r", "-z", "-l", "--full-tree", tree)
	if err != nil {
		return nil, nil, err
	}
	var files []blob
	var names strings.Builder
	for entry := range strings.SplitSeq(paths, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if fields[1] != "blob" {
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, blob{path, fields[2], size})
		names.WriteString(path + "\x00")
	}
	lfs, err := g.lfsPaths(tree, names.String())
	if err != nil {
		return nil, nil, err
	}
	var problems []string
	var read []blob
	for _, f := range files {
		if lfs[f.path] {
			problems = append(problems, lfsProblem(filepath.Join(prefix, f.path)))
			continue
		}
		if check(f.path) {
			if secretName.MatchString(filepath.Base(f.path)) {
				problems = append(problems, f.path+" looks like it holds a secret."+fileRemedy(f.path))
			}
			if f.size > 10*1024*1024 {
				problems = append(problems, f.path+" is over 10 MB."+fileRemedy(f.path))
				continue
			}
		} else if f.size >= 1024 { // Only LFS pointers can matter here.
			continue
		}
		read = append(read, f)
	}
	err = g.readBlobs(read, func(f blob, body string) {
		if lfsPointer.MatchString(body) {
			problems = append(problems, lfsProblem(filepath.Join(prefix, f.path)))
		} else if check(f.path) {
			findings := d.DetectString(body)
			if len(findings) == 0 {
				return
			}
			allowed := allowLines(f.path, body)
			for _, finding := range findings {
				if finding.StartLine == finding.EndLine && allowed[finding.StartLine] {
					continue
				}
				problems = append(problems, fmt.Sprintf("%s looks like it holds a secret (line %d).%s", f.path, finding.StartLine, fileRemedy(f.path)))
			}
		}
	})
	return files, problems, err
}

func fileRemedy(path string) string {
	if path == workflowPath {
		return "\n  Change the command, environment or working directory, or send it with --allow " + workflowPath
	}
	option := "--allow "
	if strings.HasPrefix(path, "--") {
		option = "--allow="
	}
	return "\n  Ignore the file in git, or send it with " + option + quote(path)
}

var lfsPointer = regexp.MustCompile(`^version https://(?:git-lfs\.github\.com|hawser\.github\.com)/spec/v1\r?\n(?:.*\n)*?oid sha256:[0-9a-fA-F]{64}\r?\nsize [0-9]+(?:\r?\n|$)`)

func lfsProblem(path string) string {
	return path + " uses Git LFS. Remove it from the Snapshot or run locally."
}

func (g gitRepo) lfsPaths(tree, names string) (map[string]bool, error) {
	// --cached still honors info/attributes, which can mask the rules
	// that travel with the files. Read the exact tree from
	// an empty Git directory, without workstation attribute overrides.
	tmp, err := g.scratch()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	objects, err := g.git("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	format, err := g.git("rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	if _, err := g.git("init", "--quiet", "--bare", "--template=", "--object-format="+format, tmp); err != nil {
		return nil, err
	}
	// Load the tree into the isolated index so Git before 2.40 can
	// check it without check-attr --source.
	g.index = filepath.Join(tmp, "index")
	read := g.command("--git-dir="+tmp, "read-tree", tree)
	read.Env = append(read.Env, "GIT_ATTR_NOSYSTEM=1", "GIT_OBJECT_DIRECTORY="+objects)
	if err := read.Run(); err != nil {
		return nil, fmt.Errorf("cannot load Git LFS attributes: %w", err)
	}
	cmd := g.command("--git-dir="+tmp, "-c", "core.attributesFile=/dev/null", "check-attr", "--cached", "-z", "--stdin", "filter")
	cmd.Env = read.Env
	cmd.Stdin = strings.NewReader(names)
	result, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot check Git LFS attributes: %w", err)
	}
	lfs := map[string]bool{}
	fields := strings.Split(string(result), "\x00")
	for len(fields) >= 3 {
		if fields[2] == "lfs" {
			lfs[fields[0]] = true
		}
		fields = fields[3:]
	}
	return lfs, nil
}

func checkInputs(d *detect.Detector, o options) []string {
	var problems []string
	const issue = " looks like it holds a secret.\n  Remove the value, or send it with --allow " + workflowPath
	for i, value := range o.command {
		if len(d.DetectString(value)) > 0 {
			problems = append(problems, fmt.Sprintf("command argument %d%s", i+1, issue))
		}
	}
	for _, assignment := range o.env {
		name, _, _ := strings.Cut(assignment, "=")
		if len(d.DetectString(assignment)) > 0 {
			problems = append(problems, "--env "+name+issue)
		}
	}
	return problems
}
