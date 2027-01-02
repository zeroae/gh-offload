package main

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type submodule struct {
	parent, key, url, path, sha string
}

// Walk Git's gitlinks, not directories named by an arbitrary .gitmodules
// entry. An uninitialized submodule has no .git file or directory.
func (g gitRepo) checkSubmodules(prefix, base string) ([]submodule, []string) {
	modules, err := g.modulePaths()
	if err != nil {
		return nil, []string{filepath.Join(prefix, ".gitmodules") + " cannot be read. Check the submodule configuration."}
	}
	if len(modules) == 0 {
		return nil, nil
	}
	if prefix == "." {
		origin, _ := g.git("config", "--get", "remote.origin.url")
		base = submoduleURL(origin, "")
	}
	tracked, err := g.git("ls-files", "--stage", "-z")
	if err != nil {
		return nil, []string{prefix + " cannot be checked for submodules. Check the Git index."}
	}
	var checked []submodule
	var problems []string
	for entry := range strings.SplitSeq(tracked, "\x00") {
		meta, rel, ok := strings.Cut(entry, "\t")
		if !ok || modules[rel] == "" || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		path := filepath.Join(prefix, rel)
		child := gitRepo{ctx: g.ctx, dir: filepath.Join(g.dir, rel)}
		if _, err := os.Stat(filepath.Join(child.dir, ".git")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			problems = append(problems, path+" cannot be read. Check the submodule permissions.")
			continue
		}
		// Check nested edits at their own paths. A different checked-out
		// commit alone isn't a dirty working tree.
		status, err := child.moduleStatus()
		if err != nil {
			problems = append(problems, path+" cannot be checked for edits. Check the submodule working tree.")
		} else if status != "" {
			problems = append(problems, path+" has edits. Commit and push them, or stash them before offloading.")
		}
		sha, err := child.git("rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			problems = append(problems, path+" has no readable HEAD. Use git switch or git checkout to check out a commit.")
			continue
		}
		key := modules[rel] + ".url"
		address, err := g.git("config", "--get", key)
		if err != nil {
			address, _ = g.git("config", "--file", ".gitmodules", "--get", key)
		}
		address = submoduleURL(address, base)
		if address == "" {
			problems = append(problems, path+" has no usable submodule URL. Set its URL to a public HTTPS repository.")
		} else if issue := g.verifyCommit(address, sha); issue != "" {
			problems = append(problems, path+" "+issue)
		} else {
			checked = append(checked, submodule{prefix, key, address, path, sha})
		}
		_, lfs, err := child.checkFiles(sha, path, func(string) bool { return false })
		if err != nil {
			problems = append(problems, path+" cannot be checked for Git LFS files. Check the submodule files and attributes.")
		}
		problems = append(problems, lfs...)
		children, nested := child.checkSubmodules(path, address)
		checked = append(checked, children...)
		problems = append(problems, nested...)
	}
	return checked, problems
}

func (g gitRepo) moduleStatus() (string, error) {
	tracked, sparse, err := g.tracked()
	if err != nil {
		return "", err
	}
	hidden := map[string]bool{}
	for row := range strings.SplitSeq(tracked, "\x00") {
		if meta, path, ok := strings.Cut(row, "\t"); ok && g.hiddenEditCandidate(meta, path, sparse) {
			hidden[path] = true
		}
	}
	if len(hidden) > 0 {
		tmp, err := g.scratch()
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		stamp, err := g.copyIndex(tmp)
		if err != nil {
			return "", err
		}
		if err := g.reveal(hidden, stamp); err != nil {
			return "", err
		}
	}
	return g.git("status", "--porcelain", "--ignore-submodules=all", "--untracked-files=all")
}

// Git treats the parent repository itself as a directory, so ../other
// names a sibling. Resolve against the address verified for that parent.
func submoduleURL(address, base string) string {
	if !strings.Contains(address, "://") {
		if host, path, ok := strings.Cut(address, ":"); ok && strings.Contains(host, "@") {
			address = "ssh://" + host + "/" + path
		}
	}
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(address, "./") || strings.HasPrefix(address, "../") {
		parent, err := url.Parse(strings.TrimSuffix(base, "/") + "/")
		if err != nil {
			return ""
		}
		u = parent.ResolveReference(u)
	}
	if u.Hostname() == "" || u.Path == "" {
		return ""
	}
	switch u.Scheme {
	case "ssh":
		u.Host = u.Hostname()
	case "https", "http", "git":
	default:
		return ""
	}
	u.Scheme, u.User, u.RawQuery, u.Fragment, u.ForceQuery = "https", nil, "", "", false
	return u.String()
}

// Start each fetch in an empty object store. Local commits, URL rewrites,
// credential helpers, HTTP headers and ~/.netrc must not help it succeed.
func (g gitRepo) verifyCommit(address, sha string) string {
	tmp, err := g.scratch()
	if err != nil {
		return "cannot be checked. Check the temporary directory."
	}
	defer os.RemoveAll(tmp)
	fetch := gitRepo{ctx: g.ctx, dir: tmp}
	for _, args := range [][]string{
		{"init", "--quiet", "--bare"},
		{"fetch", "--quiet", "--depth=1", "--filter=blob:none", "--no-tags", address, sha},
	} {
		cmd := fetch.command(args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
		if out, err := cmd.CombinedOutput(); err != nil {
			message := strings.ToLower(string(out))
			switch {
			case strings.Contains(message, "not our ref"):
				return "commit " + sha[:12] + " is missing from its remote. Push the commit or check out a published commit."
			case strings.Contains(message, "authentication failed"), strings.Contains(message, "could not read username"),
				strings.Contains(message, "error: 403"), strings.Contains(message, "error: 401"),
				strings.Contains(message, "repository") && strings.Contains(message, "not found"):
				return "is private or unavailable. Use a public submodule or run locally."
			}
			return "could not be fetched without credentials. Check the repository URL and network, or run locally."
		}
	}
	return ""
}

// A nested checkout can differ from its parent's gitlink. Fetch the
// checked commit directly so neither that pin nor .gitmodules decides
// what lands on the runner.
func submoduleScript(modules []submodule) string {
	var script strings.Builder
	script.WriteString(`set -e
export GIT_TERMINAL_PROMPT=0
checkout() {
  git -C "$1" config "$2" "$3"
  git init -q -- "$4"
  git -C "$4" remote add origin "$3"
  git -C "$4" fetch -q --depth=1 --no-tags origin "$5"
  git -C "$4" checkout -q --detach "$5"
}
`)
	for _, m := range modules {
		script.WriteString(shellCommand([]string{"checkout", m.parent, m.key, m.url, m.path, m.sha}) + "\n")
	}
	return script.String()
}
