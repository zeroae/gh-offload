package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (r *repo) addModule(path, name string, src *repo) *repo {
	r.t.Helper()
	r.git("submodule", "add", "--name", name, src.bare, path)
	m := &repo{t: r.t, dir: filepath.Join(r.dir, path), bare: src.bare}
	m.git("config", "user.name", "Test")
	m.git("config", "user.email", "test@example.org")
	return m
}

func TestSubmoduleEditsAreReportedAlongsideOtherRefusals(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	outer.commit("add nested module")
	outer.write("staged", "change")
	outer.git("add", "staged")
	inner.write("untracked", "change")
	inner.git("config", "status.showUntrackedFiles", "no")
	r.write(".env", "local")

	before, outerBefore, innerBefore := r.userState(), outer.userState(), inner.userState()
	msg := r.refused("--", "true")
	contains(t, msg, "lib has edits", "lib/nested has edits", "Commit", "stash", "--allow .env")
	r.checkUserState(before)
	outer.checkUserState(outerBefore)
	inner.checkUserState(innerBefore)
}

func TestSubmoduleLFSFilesCannotBeAllowed(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	for _, m := range []*repo{inner, outer} {
		m.write(".gitattributes", "*.data filter=lfs\n")
		m.write("large.data", "raw file")
		m.write("pointer", "version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("d", 64)+"\nsize 1500\n")
		m.commit("LFS files")
	}
	msg := r.refused("--allow", "lib/large.data", "--allow", "lib/nested/pointer", "--", "true")
	for _, path := range []string{"lib/large.data", "lib/pointer", "lib/nested/large.data", "lib/nested/pointer"} {
		contains(t, msg, path+" uses Git LFS. Remove")
	}
	excludes(t, msg, "--allow")
}

// Provide the mappings to a real Git on PATH so a fetch can ignore all
// workstation configuration (including our global config) and stay offline.
func offlineModules(t *testing.T, redirects map[string]string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nexport GIT_ALLOW_PROTOCOL=file:http\nexec '" + gitPath + "'"
	for from, to := range redirects {
		script += " -c 'url." + strings.ReplaceAll(to, "'", "'\\''") + ".insteadOf=" + from + "'"
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script+" \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestSubmoduleCommitsMissingFromPublicRemotes(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	inner.write("not-pushed", "local")
	inner.commit("local commit")
	outer.git("config", "submodule.inner.url", "https://modules.example/inner.git")
	outer.commit("local nested checkout")
	r.git("config", "submodule.outer.url", "https://modules.example/outer.git")
	offlineModules(t, map[string]string{
		"https://modules.example/outer.git": "file://" + outer.bare,
		"https://modules.example/inner.git": "file://" + inner.bare,
	})
	msg := r.refused("--", "true")
	contains(t, msg, "lib", "lib/nested", "Push", "commit")
	for _, m := range []*repo{outer, inner} {
		contains(t, msg, m.git("rev-parse", "HEAD")[:12]+" is missing from its remote")
		if m.remote("rev-list", "--count", "--all") != "1" {
			t.Error("offload pushed a submodule commit")
		}
	}
	excludes(t, msg, "has edits", "private")
}

func TestSubmoduleLoginRefusedEvenWithLocalAccess(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	outer.commit("nested")
	inner.write("edit", "change")

	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("submodule fetch used a workstation credential")
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer denied.Close()
	offlineModules(t, map[string]string{"https://modules.example/": denied.URL + "/"})
	r.git("config", "submodule.outer.url", "https://user:local-only@modules.example/outer.git")
	outer.git("config", "submodule.inner.url", "https://modules.example/inner.git")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraHeader")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: Basic bG9jYWw6b25seQ==")
	t.Setenv("GIT_ASKPASS", "echo")
	t.Setenv("HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".netrc"), []byte("machine 127.0.0.1 login user password local-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := r.refused("--", "true")
	contains(t, msg, "lib is private or unavailable", "lib/nested is private or unavailable", "public", "lib/nested has edits")
	excludes(t, msg, "missing from its remote", "local-only")
}

func TestRunnerReproducesOnlyCheckedOutSubmodules(t *testing.T) {
	r := newRepo(t)
	const path = "lib's ${{ github.actor }}"
	outer := r.addModule(path, "library", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	inner.write("version", "old")
	inner.commit("old release")
	oldInner := strings.TrimSpace(inner.git("rev-parse", "HEAD"))
	inner.write("version", "latest")
	inner.commit("latest release")
	inner.git("push", "origin", "main")
	for _, parent := range []*repo{r, outer} {
		parent.addModule("empty", "unused", newRepo(t))
		parent.git("submodule", "deinit", "-f", "--", "empty")
	}
	// Neither .gitmodules file contains the locally configured address.
	r.git("config", "submodule.library.url", "https://user:local-only@modules.example/library.git")
	outer.git("config", "submodule.inner.url", "https://modules.example/inner.git")
	outer.commit("pin latest nested release")
	oldOuter := strings.TrimSpace(outer.git("rev-parse", "HEAD"))
	outer.write("version", "latest")
	outer.commit("latest library")
	outer.git("push", "origin", "main")
	r.commit("pin latest library")
	outer.git("checkout", "--detach", oldOuter)
	inner.git("checkout", "--detach", oldInner)
	offlineModules(t, map[string]string{
		"https://modules.example/library.git": "file://" + outer.bare,
		"https://modules.example/inner.git":   "file://" + inner.bare,
	})

	before, outerBefore, innerBefore := r.userState(), outer.userState(), inner.userState()
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "echo", "hello")
	if got.code != 0 || got.out != "hello\n" {
		t.Fatalf("got %+v", got)
	}
	r.checkUserState(before)
	outer.checkUserState(outerBefore)
	inner.checkUserState(innerBefore)
	if sha := r.remote("rev-parse", a.sha+":"+path); sha != oldOuter {
		t.Errorf("Snapshot has %s, want %s", sha, oldOuter)
	}
	runner := runSubmoduleStep(t, r, a.sha)
	for dir, want := range map[string]string{path: oldOuter, path + "/nested": oldInner} {
		if sha := strings.TrimSpace(git(t, runner, "-C", dir, "rev-parse", "HEAD")); sha != want {
			t.Errorf("runner has %s for %s, want %s", sha, dir, want)
		}
	}
	for _, dir := range []string{"empty", path + "/empty"} {
		if entries, err := os.ReadDir(filepath.Join(runner, dir)); err != nil || len(entries) != 0 {
			t.Errorf("expected empty %s, got %v (%v)", dir, entries, err)
		}
	}
	contains(t, git(t, runner, "config", "submodule.library.url"), "https://modules.example/library.git")
	contains(t, git(t, runner, "-C", path, "config", "submodule.inner.url"), "https://modules.example/inner.git")
}

// Run the pushed checkout script in a fresh clone, with only the runner's
// expression escape expanded. The Offload branch has already been deleted.
func runSubmoduleStep(t *testing.T, r *repo, sha string) string {
	t.Helper()
	body := r.remote("show", sha+":.github/workflows/gh-offload.yml")
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ Uses, Name, Run string }
		}
	}
	if err := json.Unmarshal([]byte(body), &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["piece"].Steps
	if len(steps) != 3 || !strings.HasPrefix(steps[0].Uses, "actions/checkout@") || steps[1].Name != "submodules" || steps[2].Name != "offload" {
		t.Fatalf("expected submodule checkout before the command, got %v", steps)
	}
	const escape = "${{ '${{' }}"
	excludes(t, strings.ReplaceAll(steps[1].Run, escape, ""), "${{", "local-only")
	runner := filepath.Join(t.TempDir(), "runner")
	r.git("clone", "--local", "--no-checkout", r.bare, runner)
	git(t, runner, "checkout", "--detach", sha)
	cmd := exec.Command("bash", "-e", "-c", strings.ReplaceAll(steps[1].Run, escape, "${{"))
	cmd.Dir = runner
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("submodule checkout: %v\n%s", err, out)
	}
	return runner
}

func TestSubmoduleAddressesUseHTTPSAtEveryLevel(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	outer.git("config", "--unset", "submodule.inner.url")
	outer.git("config", "--file", ".gitmodules", "submodule.inner.url", "../inner.git")
	outer.commit("relative nested module")
	outer.git("push", "origin", "main")
	r.git("config", "submodule.outer.url", "git@modules.example:owner/outer.git")
	helper := r.addModule("tools", "helper", newRepo(t))
	r.git("config", "submodule.helper.url", "ssh://git@modules.example/owner/tools.git")
	sibling := r.addModule("sibling", "sibling", newRepo(t))
	r.git("config", "submodule.sibling.url", "../sibling.git")
	offlineModules(t, map[string]string{
		"https://modules.example/owner/outer.git": "file://" + outer.bare,
		"https://modules.example/owner/inner.git": "file://" + inner.bare,
		"https://modules.example/owner/tools.git": "file://" + helper.bare,
		"https://github.com/zeroae/sibling.git":   "file://" + sibling.bare,
	})
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "echo", "hello")
	if got.code != 0 {
		t.Fatalf("got %+v", got)
	}
	runner := runSubmoduleStep(t, r, a.sha)
	for path, want := range map[string]string{
		"lib":        "https://modules.example/owner/outer.git",
		"lib/nested": "https://modules.example/owner/inner.git",
		"tools":      "https://modules.example/owner/tools.git",
		"sibling":    "https://github.com/zeroae/sibling.git",
	} {
		if address := strings.TrimSpace(git(t, runner, "-C", path, "config", "remote.origin.url")); address != want {
			t.Errorf("runner used %q for %s, want %q", address, path, want)
		}
	}
}

func TestSubmoduleCheckoutFailureReportsGitErrorAndNoResult(t *testing.T) {
	r := newRepo(t)
	lib := r.addModule("lib", "library", newRepo(t))
	r.git("config", "submodule.library.url", "https://modules.example/lib.git")
	offlineModules(t, map[string]string{"https://modules.example/lib.git": "file://" + lib.bare})
	a := newActions(r)
	a.exit = 128
	const gitError = "fatal: remote error: upload-pack: not our ref"
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/24/jobs") && a.clock.Now().Sub(a.start) >= 12*time.Second:
			return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"failure","steps":[
				{"name":"Run actions/checkout@v4","number":2,"conclusion":"success"},
				{"name":"submodules","number":3,"conclusion":"failure"},
				{"name":"offload","number":4,"conclusion":"skipped"}]}]}`), nil
		case strings.HasSuffix(req.URL.Path, "/56/steps/3/logs"):
			const ts = "2027-01-15T08:00:01.1234567Z "
			return response(200, ts+"##[group]Run set -e\n"+ts+"##[endgroup]\n"+ts+gitError+"\n"+ts+"##[error]Process completed with exit code 128.\n"), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "true")
	if got.code != 125 || got.out != "" {
		t.Fatalf("checkout failure, got %+v", got)
	}
	contains(t, got.err, gitError)
	excludes(t, got.err, "##[", "exit code 128", "exit 128")
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "no result", "did not start", "submodules")
	if r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Error("completed branch left behind")
	}
}

func TestHelpExplainsSubmoduleRules(t *testing.T) {
	got := invoke(t.TempDir(), nil, &testClock{}, "--help")
	contains(t, got.out, "checked-out submodules", "nested", "stay empty", "HTTPS", "without credentials",
		"edits", "private", "unpushed commits", "Git LFS", "125")
}

func TestSubmoduleRepositoryGoneIsNotAMissingCommit(t *testing.T) {
	r := newRepo(t)
	r.addModule("lib", "library", newRepo(t))
	r.git("config", "submodule.library.url", "https://modules.example/gone.git")
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	offlineModules(t, map[string]string{"https://modules.example/": gone.URL + "/"})
	msg := r.refused("--", "true")
	contains(t, msg, "lib is private or unavailable", "public submodule")
	excludes(t, msg, "missing from its remote")
}

func TestUnreadableSubmoduleCommitDoesNotHideOtherRefusals(t *testing.T) {
	r := newRepo(t)
	outer := r.addModule("lib", "outer", newRepo(t))
	inner := outer.addModule("nested", "inner", newRepo(t))
	outer.commit("nested")
	inner.git("checkout", "--orphan", "unborn")
	outer.write("edit", "local")
	r.write("dev.env", "local")
	msg := r.refused("--", "true")
	contains(t, msg, "lib/nested", "check out a commit", "lib has edits", "--allow dev.env")
}

func TestHiddenSubmoduleEditsCannotBeReproduced(t *testing.T) {
	r := newRepo(t)
	m := r.addModule("lib", "outer", newRepo(t))
	setTime := m.racyTimestamp()
	m.write("source", "base")
	setTime("source")
	m.write("other", "unchanged")
	m.commit("base")
	m.git("update-index", "--assume-unchanged", "source")
	m.git("update-index", "--skip-worktree", "other")
	setTime(strings.TrimSpace(m.git("rev-parse", "--path-format=relative", "--git-path", "index")))
	m.write("source", "edit")
	setTime("source")
	before := m.userState()
	contains(t, r.refused("--", "true"), "lib has edits", "stash")
	m.checkUserState(before)
}

func TestHiddenSubmoduleDeletion(t *testing.T) {
	r := newRepo(t)
	m := r.addModule("lib", "outer", newRepo(t))
	m.write("source", "base")
	m.commit("base")
	m.git("update-index", "--skip-worktree", "source")
	if err := os.Remove(filepath.Join(m.dir, "source")); err != nil {
		t.Fatal(err)
	}
	contains(t, r.refused("--", "true"), "lib has edits", "stash")
}
