package main

import (
	"context"
	"fmt"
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

var allowLine = regexp.MustCompile(`(?:^|[ \t])(?:#|//|--|/\*|<!--)[ \t]*betterleaks:allow\b`)

func allowComment(path, line string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json", ".jsonl", ".ndjson":
		return false
	}
	match := allowLine.FindStringIndex(line)
	if match == nil {
		return false
	}
	// A comment delimiter inside a quoted value is ordinary data.
	var quote byte
	for i := 0; i < match[0]; i++ {
		if quote != 0 {
			if line[i] == '\\' {
				i++
			} else if line[i] == quote {
				quote = 0
			}
		} else if line[i] == '"' || line[i] == '\'' || line[i] == '`' {
			quote = line[i]
		}
	}
	return quote == 0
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
			for _, finding := range d.DetectString(body) {
				if f.path != workflowPath && finding.StartLine == finding.EndLine && allowComment(f.path, finding.Line) {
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
