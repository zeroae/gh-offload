package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"

	"github.com/mattn/go-shellwords"
)

type gitRepo struct {
	ctx   context.Context
	dir   string
	index string
}

// Even when TMPDIR is in the working tree, concurrent Snapshots must
// never stage one another's scratch files.
func (g gitRepo) scratch() (string, error) {
	dir, err := g.git("rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, "gh-offload-*")
}

func (g gitRepo) command(args ...string) *exec.Cmd {
	settings := []string{
		"--no-replace-objects", "-c", "core.hooksPath=/dev/null",
		// Even a temporary index would otherwise write sharedindex.* in .git.
		"-c", "core.splitIndex=false",
		// Check attributes and pointer blobs ourselves, without running LFS.
		"-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false",
	}
	cmd := exec.CommandContext(g.ctx, "git", append(settings, args...)...)
	cmd.Dir = g.dir
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=false", "SSH_ASKPASS_REQUIRE=never", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "LC_ALL=C")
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
		// Never echo stderr. It can include credentials and filter output.
		var exit *exec.ExitError
		if args[0] == "add" && errors.As(err, &exit) {
			if exit.ExitCode() == 129 {
				return "", errors.New("git add --sparse requires Git 2.34 or later. Check git --version and upgrade Git")
			}
			for line := range strings.Lines(string(exit.Stderr)) {
				match := addFailure.FindStringSubmatch(line)
				if match == nil || !filepath.IsLocal(match[1]) || strings.Contains(match[1], "://") {
					continue
				}
				if _, statErr := os.Lstat(filepath.Join(g.dir, match[1])); statErr == nil {
					return "", fmt.Errorf("git add failed for %q: %s. Check file permissions and Git filters", match[1], match[2])
				}
			}
		}
		return "", fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

var addFailure = regexp.MustCompile(`^(?:error: open\("|fatal: )(.+?)(?:"\))?: (Permission denied|clean filter|Input/output error)`)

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

// Keep the command readable from a run even after branch deletion, without
// putting a GitHub skip directive such as [skip ci] in the commit message.
func (g gitRepo) send(s snapshot, url, id string, command []string) (string, error) {
	version := "(devel)"
	if build, ok := debug.ReadBuildInfo(); ok && build.Main.Version != "" {
		version = build.Main.Version
	}
	argv, err := json.Marshal(command)
	if err != nil {
		return "", err
	}
	message := fmt.Sprintf("offload %s\n\ngh-offload %s\nargv %s\n", id, version, base64.StdEncoding.EncodeToString(argv))
	args := []string{"commit-tree", s.tree}
	if s.parent != "" {
		args = append(args, "-p", s.parent)
	}
	sha, err := g.input(message, args...)
	if err != nil {
		return "", err
	}
	return sha, g.push(url, id, sha, "")
}

var missingWorkflowScope = regexp.MustCompile("(?i)without [`'\"]?workflow[`'\"]? scope")

func pushRemote(url string) string { return "remote." + url + ".url=" + url }

// Git treats GIT_SSH_COMMAND and core.sshCommand as shell input, but
// GIT_SSH is a single path. Keep ordinary key options without evaluating
// shell expressions. OpenSSH uses the first value for each option.
func (g gitRepo) batchSSH() (string, error) {
	command := os.Getenv("GIT_SSH_COMMAND")
	if command == "" {
		var err error
		command, err = g.git("config", "--default=", "--get", "core.sshCommand")
		if err != nil {
			return "", err
		}
	}
	if command == "" {
		path := os.Getenv("GIT_SSH")
		if path == "" {
			path = "ssh"
		}
		return quote(path) + " -o BatchMode=yes", nil
	}
	parser := &shellwords.Parser{}
	args, err := parser.Parse(command)
	if err != nil || parser.Position >= 0 || len(args) == 0 || strings.ContainsAny(command, "\r\n") {
		return "", errors.New("use a simple SSH command and key options in GIT_SSH_COMMAND or core.sshCommand")
	}
	return shellCommand(slices.Insert(args, 1, "-o", "BatchMode=yes")), nil
}

// An empty expected object means the branch must not already exist.
func (g gitRepo) push(url, id, sha, expected string) error {
	// The user can edit Git configuration while preparing or following.
	ssh, err := g.checkPushURL(url)
	if err != nil {
		return err
	}
	ref := "refs/heads/offload/" + id
	// Since Git 2.56 a URL push can borrow origin's fetch refspec and
	// update local refs. Give the URL its own command-only remote with
	// no fetch refspec, both when creating and when deleting the branch.
	cmd := g.command("-c", pushRemote(url),
		"push", "--quiet", "--no-verify", "--no-follow-tags", "--recurse-submodules=no",
		"--force-with-lease="+ref+":"+expected, url, sha+":"+ref)
	if ssh {
		command, err := g.batchSSH()
		if err != nil {
			return err
		}
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+command)
	}
	// Start still checks the interrupt context. Once the push starts,
	// let Git report whether it landed, even on a terminal-wide Ctrl-C.
	// Killing Git could hide a branch the server has already accepted.
	cmd.Cancel = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	_, err = cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if missingWorkflowScope.Match(exit.Stderr) {
			return errors.New("GitHub refused the push without workflow scope. Run gh auth refresh -s workflow")
		}
		if strings.Contains(string(exit.Stderr), "rejected") {
			return fmt.Errorf("origin rejected %s. Check branch rules and push permissions", ref)
		}
	}
	if err != nil {
		return fmt.Errorf("git push to origin failed for %s. Check network, credentials and write access", ref)
	}
	return nil
}
