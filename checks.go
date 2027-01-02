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

// Outside Go, recognize common trailing comments conservatively. A
// backtick string can span lines. A delimiter in quoted data is literal.
func allowLines(path, body string) map[int]bool {
	ext := strings.ToLower(filepath.Ext(path))
	if path == workflowPath || !strings.Contains(body, "betterleaks:allow") {
		return nil
	}
	switch ext {
	case ".go":
		return goAllowLines(body)
	case ".json", ".jsonl", ".ndjson":
		return nil
	}
	hashOnly := ext == ".sh" || ext == ".bash" || ext == ".zsh" || ext == ".py"
	prose := ext == ".md" || ext == ".markdown" || ext == ".txt"
	allowed := map[int]bool{}
	var quote byte
	line := 0
	for text := range strings.SplitSeq(body, "\n") {
		line++
		for i := 0; i < len(text); i++ {
			c := text[i]
			if quote != 0 {
				if c == '\\' {
					i++
				} else if c == quote {
					quote = 0
				}
				continue
			}
			// Allow contractions like don't, but keep short string prefixes like b' and fr'.
			if c == '\'' && i >= 3 && i+1 < len(text) && isLetter(text[i+1]) &&
				isLetter(text[i-3]) && isLetter(text[i-2]) && isLetter(text[i-1]) {
				continue
			}
			if c == '\'' || c == '"' || c == '`' {
				quote = c
				continue
			}
			if i > 0 && !strings.ContainsRune(" \t;'\"`)]}", rune(text[i-1])) {
				continue
			}
			if hashOnly && c != '#' {
				continue
			}
			rest := text[i:]
			switch {
			case c == '#', c == ';' && ext == ".ini", strings.HasPrefix(rest, "//"):
			case (ext == ".sql" || ext == ".lua") && strings.HasPrefix(rest, "--"):
			case strings.HasPrefix(rest, "/*"):
				rest, _, _ = strings.Cut(rest, "*/")
			case strings.HasPrefix(rest, "<!--"):
				rest, _, _ = strings.Cut(rest, "-->")
			default:
				continue
			}
			allowed[line] = marker.MatchString(rest)
			break
		}
		if prose || quote != '`' {
			quote = 0
		}
	}
	return allowed
}

func isLetter(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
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
