package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

type gitRepo struct {
	dir   string
	index string
}

func (g gitRepo) command(args ...string) *exec.Cmd {
	settings := []string{
		"--no-replace-objects", "-c", "core.hooksPath=/dev/null",
		// Even a temporary index would otherwise write sharedindex.* in .git.
		"-c", "core.splitIndex=false",
		// Check attributes and pointer blobs ourselves, without running LFS.
		"-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false",
	}
	cmd := exec.Command("git", append(settings, args...)...)
	cmd.Dir = g.dir
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	if g.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+g.index)
	}
	return cmd
}

func (g gitRepo) git(args ...string) (string, error) { return g.input("", args...) }

func (g gitRepo) input(data string, args ...string) (string, error) {
	cmd := g.command(args...)
	cmd.Stdin = strings.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// With several tips, merge-base compares HEAD with a hypothetical merge of
// those tips. A newer commit held only by another remote cannot qualify.
func (g gitRepo) originParent() (string, error) {
	tips, err := g.git("for-each-ref", "--format=%(objectname)", "refs/remotes/origin/")
	if err != nil || tips == "" {
		return "", err
	}
	_, err = g.git("rev-parse", "--verify", "--quiet", "HEAD")
	var parent string
	if err == nil {
		parent, err = g.git(append([]string{"merge-base", "HEAD"}, strings.Fields(tips)...)...)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return parent, err
}

type blob struct {
	path, oid string
	size      int64
}

// Stream the small blobs and changed files through one process. A repository
// with thousands of small files still needs just one cat-file invocation.
func (g gitRepo) readBlobs(files []blob, visit func(blob, string)) error {
	if len(files) == 0 {
		return nil
	}
	var ids strings.Builder
	for _, f := range files {
		ids.WriteString(f.oid + "\n")
	}
	cmd := g.command("cat-file", "--batch")
	cmd.Stdin = strings.NewReader(ids.String())
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(out)
	for _, f := range files {
		header, err := r.ReadString('\n')
		if err != nil || header != fmt.Sprintf("%s blob %d\n", f.oid, f.size) {
			out.Close()
			cmd.Wait()
			return fmt.Errorf("cannot read %q from the Snapshot", f.path)
		}
		data := make([]byte, f.size+1) // plus the record separator
		if _, err := io.ReadFull(r, data); err != nil {
			out.Close()
			cmd.Wait()
			return err
		}
		visit(f, string(data[:f.size]))
	}
	return cmd.Wait()
}
