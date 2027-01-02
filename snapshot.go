package main

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type snapshot struct {
	tree, parent     string
	omitted          []string
	files, untracked int
	commandNumber    int
}

// Stage the working tree in a private copy. Only Git objects go into the
// repository. The caller can use the same immutable tree after checking it.
func (g gitRepo) snapshot(o options) (snapshot, []string, error) {
	prefix, err := g.git("rev-parse", "--show-prefix")
	if err != nil {
		return snapshot{}, nil, err
	}
	g.dir, err = g.git("rev-parse", "--show-toplevel")
	if err != nil {
		return snapshot{}, nil, err
	}
	tmp, err := g.scratch()
	if err != nil {
		return snapshot{}, nil, err
	}
	defer os.RemoveAll(tmp)
	stamp, err := g.copyIndex(tmp)
	if err != nil {
		return snapshot{}, nil, err
	}

	untracked := map[string]bool{}
	paths, configErr := g.modulePaths()
	var problems []string
	if configErr != nil {
		problems = append(problems, ".gitmodules cannot be read. Check the submodule configuration.")
	}
	omitted, err := g.stage(untracked, stamp, paths)
	if err != nil {
		return snapshot{}, problems, err
	}
	var modules []submodule
	if len(paths) > 0 {
		modules, problems = g.checkSubmodules(".", "")
	}
	dir := strings.TrimSuffix(prefix, "/")
	var createDir bool
	if dir != "" {
		files, err := g.git("ls-files", "-z", "--", ":(top,literal)"+dir)
		if err != nil {
			return snapshot{}, problems, err
		}
		createDir = files == ""
	}
	workflow, commandNumber, limits, err := o.workflow(dir, createDir, modules)
	problems = append(problems, limits...)
	if err != nil {
		return snapshot{}, problems, err
	}
	oid, err := g.input(string(workflow), "hash-object", "-w", "--stdin")
	if err != nil {
		return snapshot{}, problems, err
	}
	if _, err := g.git("update-index", "--add", "--cacheinfo", "100644,"+oid+","+workflowPath); err != nil {
		return snapshot{}, problems, err
	}
	tree, err := g.git("write-tree")
	if err != nil {
		return snapshot{}, problems, err
	}
	parent, err := g.originParent()
	if err != nil {
		return snapshot{}, problems, err
	}
	s := snapshot{tree: tree, parent: parent, omitted: omitted, commandNumber: commandNumber}
	issues, err := s.check(g, o, untracked)
	return s, append(problems, issues...), err
}

// Git compares an entry's mtime with the index timestamp to decide
// whether a same-size edit might have raced the last index write.
func (g *gitRepo) copyIndex(tmp string) (time.Time, error) {
	index, err := g.git("rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return time.Time{}, err
	}
	g.index = filepath.Join(tmp, "index")
	src, err := os.Open(index)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return time.Time{}, err
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return time.Time{}, err
	}
	if err := os.WriteFile(g.index, data, 0600); err != nil {
		return time.Time{}, err
	}
	stamp := info.ModTime()
	return stamp, os.Chtimes(g.index, stamp, stamp)
}

func (g gitRepo) stage(untracked map[string]bool, stamp time.Time, modules map[string]string) ([]string, error) {
	// Without --directory, Git lists an untracked repository or worktree
	// with a trailing slash even when it has no commit to stage.
	others, err := g.git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	nested := map[string]bool{}
	for name := range strings.SplitSeq(others, "\x00") {
		if path, ok := strings.CutSuffix(name, "/"); ok {
			nested[path] = true
		} else if name != "" && name != workflowPath {
			untracked[name] = true
		}
	}
	// A previously staged repository is a gitlink. A directory may
	// also have become a separate repository after its files were staged.
	tracked, sparse, err := g.tracked()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var remove strings.Builder
	hidden := map[string]bool{}
	for row := range strings.SplitSeq(tracked, "\x00") {
		meta, path, ok := strings.Cut(row, "\t")
		if !ok {
			continue
		}
		if g.hiddenEditCandidate(meta, path, sparse) {
			hidden[path] = true
		}
		if strings.HasPrefix(meta[2:], "160000 ") && modules[path] == "" {
			nested[path] = true
		}
		for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
			if !seen[dir] {
				seen[dir] = true
				if _, err := os.Lstat(filepath.Join(g.dir, dir, ".git")); err == nil {
					nested[dir] = true
				}
			}
			if nested[dir] {
				remove.WriteString(path + "\x00")
				delete(hidden, path)
				break
			}
		}
		if nested[path] {
			remove.WriteString(path + "\x00")
			delete(hidden, path)
		}
	}
	if remove.Len() > 0 {
		if _, err := g.input(remove.String(), "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return nil, err
		}
		if err := os.Chtimes(g.index, stamp, stamp); err != nil {
			return nil, err
		}
	}
	omitted := slices.Sorted(maps.Keys(nested))
	var paths strings.Builder
	paths.WriteString(":(top)\x00")
	for _, path := range omitted {
		paths.WriteString(":(exclude,top,literal)" + path + "\x00")
	}
	if _, err = g.input(paths.String(), "add", "--all", "--sparse", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return nil, err
	}
	if len(hidden) > 0 {
		// After staging, clear the flags only on our copy so Git can tell
		// which of the hidden paths actually differ from the staged files.
		if err := g.reveal(hidden, stamp); err != nil {
			return nil, err
		}
		diff, err := g.git("diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z")
		if err != nil {
			return nil, err
		}
		for path := range strings.SplitSeq(diff, "\x00") {
			if hidden[path] {
				omitted = append(omitted, path)
			}
		}
	}
	return omitted, nil
}

func (g gitRepo) modulePaths() (map[string]string, error) {
	if _, err := os.Stat(filepath.Join(g.dir, ".gitmodules")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	settings, err := g.git("config", "-z", "--file", ".gitmodules", "--list")
	if err != nil {
		return nil, err
	}
	modules := map[string]string{}
	for entry := range strings.SplitSeq(settings, "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		if strings.HasPrefix(key, "submodule.") && strings.HasSuffix(key, ".path") {
			modules[filepath.Clean(value)] = strings.TrimSuffix(key, ".path")
		}
	}
	return modules, nil
}

func (g gitRepo) tracked() (string, bool, error) {
	value, err := g.git("config", "--bool", "--default=false", "core.sparseCheckout")
	if err != nil {
		return "", false, err
	}
	files, err := g.git("ls-files", "--stage", "-v", "-z")
	return files, value == "true", err
}

func (g gitRepo) hiddenEditCandidate(meta, path string, sparse bool) bool {
	if meta[0] == 'S' || meta[0] == 's' {
		if !sparse {
			return true
		}
		// Absent skip-worktree entries are normal in a sparse checkout.
		_, err := os.Lstat(filepath.Join(g.dir, path))
		return !errors.Is(err, os.ErrNotExist)
	}
	return meta[0] >= 'a' && meta[0] <= 'z'
}

// Only call on a private index.
func (g gitRepo) reveal(hidden map[string]bool, stamp time.Time) error {
	names := strings.Join(slices.Sorted(maps.Keys(hidden)), "\x00") + "\x00"
	for _, flag := range []string{"--no-skip-worktree", "--no-assume-unchanged"} {
		if _, err := g.input(names, "update-index", flag, "-z", "--stdin"); err != nil {
			return err
		}
	}
	// update-index rewrites the timestamp used for racy stat checks.
	if !stamp.IsZero() {
		return os.Chtimes(g.index, stamp, stamp)
	}
	return nil
}
