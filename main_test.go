package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const originURL = "https://github.com/zeroae/example.git"

type repo struct {
	t         *testing.T
	dir, bare string
	transport http.RoundTripper
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	tmp := t.TempDir()
	r := &repo{t: t, dir: filepath.Join(tmp, "work"), bare: filepath.Join(tmp, "remote.git")}
	git(t, tmp, "init", "-b", "main", r.dir)
	r.git("config", "user.name", "Test")
	r.git("config", "user.email", "test@example.org")
	r.git("commit", "--allow-empty", "-m", "base")
	r.git("clone", "--bare", ".", r.bare)
	r.git("config", "url."+r.bare+".insteadOf", originURL)
	r.git("remote", "add", "origin", originURL)
	r.git("fetch", "origin")
	r.transport = repositoryResponse(t, true)
	return r
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	return git(r.t, r.dir, args...)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func repositoryResponse(t *testing.T, private bool) http.RoundTripper {
	return roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.URL.String() != "https://api.github.com/repos/zeroae/example" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			return nil, fmt.Errorf("unexpected request")
		}
		body := fmt.Sprintf(`{"full_name":"zeroae/example","private":%t}`, private)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time        { return c.now }
func (c *testClock) Sleep(d time.Duration) { c.now = c.now.Add(d) }

func (c *testClock) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.Sleep(d)
	return nil
}

func (r *repo) refused(args ...string) string {
	r.t.Helper()
	before := git(r.t, r.bare, "for-each-ref")
	objects := git(r.t, r.bare, "count-objects", "-v")
	var stdout, stderr bytes.Buffer
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	status := run(args, r.dir, &stdout, &stderr, r.transport, clock)
	if status != 125 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "refused, nothing was sent") {
		r.t.Errorf("want refusal with status 125 and empty stdout, got %d, stdout %q, stderr %q", status, stdout.String(), stderr.String())
	}
	if after := git(r.t, r.bare, "for-each-ref"); after != before {
		r.t.Error("remote refs changed")
	}
	if git(r.t, r.bare, "count-objects", "-v") != objects {
		r.t.Error("remote objects changed")
	}
	return stderr.String()
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("missing %q in %q", s, got)
		}
	}
}

func TestPublicOrigin(t *testing.T) {
	r := newRepo(t)
	r.transport = repositoryResponse(t, false)
	contains(t, r.refused("--", "true"), "origin", "public", "private zeroae")
}

func TestOutsideOrigin(t *testing.T) {
	r := newRepo(t)
	r.git("remote", "set-url", "origin", "git@github.com:another/example.git")
	contains(t, r.refused("--", "true"), "origin", "outside zeroae", "private zeroae")
}

func TestDifferentPushDestination(t *testing.T) {
	r := newRepo(t)
	r.git("remote", "set-url", "--push", "origin", "git@github.com:another/example.git")
	contains(t, r.refused("--", "true"), "origin", "push URL", "private zeroae")
}

func (r *repo) write(path, contents string) {
	r.t.Helper()
	name := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(contents), 0644); err != nil {
		r.t.Fatal(err)
	}
}

func TestSecretNamesEvenWithAnUnsafeDestination(t *testing.T) {
	r := newRepo(t)
	r.transport = repositoryResponse(t, false)
	r.write(".env", "PORT=3000")
	r.write("config/dev.env", "")
	r.write("keys/id_rsa", "")
	r.write(".gitignore", "ignored.pem")
	r.write("ignored.pem", "")
	msg := r.refused("--", "true")
	contains(t, msg, "public", ".env looks like it holds a secret", "--allow .env", "--allow config/dev.env", "--allow keys/id_rsa", "Ignore the file")
	if strings.Contains(msg, "ignored.pem") {
		t.Errorf("reported ignored file in %q", msg)
	}
}

func (r *repo) commit(message string) {
	r.t.Helper()
	r.git("add", "--all")
	r.git("commit", "-m", message)
}

func excludes(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, s := range unwanted {
		if strings.Contains(got, s) {
			t.Errorf("unexpected %q in %q", s, got)
		}
	}
}

func TestOnlyChangesSinceNewestOriginAncestor(t *testing.T) {
	r := newRepo(t)
	r.write(".env.old", "already on origin")
	r.write(".env.changed", "original")
	r.commit("topic")
	r.git("push", "origin", "HEAD:refs/heads/topic")
	r.write(".env.local", "local only")
	r.write(".env.removed", "removed before the Snapshot")
	r.commit("only on another remote")
	second := filepath.Join(t.TempDir(), "second.git")
	r.git("init", "--bare", second)
	r.git("remote", "add", "second", second)
	r.git("push", "second", "HEAD:refs/heads/main")
	r.git("rm", ".env.removed")
	r.git("commit", "-m", "remove local secret")
	r.write(".env.changed", "new contents")
	msg := r.refused("--", "true")
	contains(t, msg, "--allow .env.local", "--allow .env.changed")
	excludes(t, msg, ".env.old", ".env.removed")
}

func TestRootSnapshotIncludesCommittedFiles(t *testing.T) {
	r := newRepo(t)
	r.write(".env", "only here")
	r.commit("local")
	r.git("update-ref", "-d", "refs/remotes/origin/main")
	contains(t, r.refused("--", "true"), "--allow .env")
	r.git("fetch", "origin")
	r.git("checkout", "--orphan", "new")
	contains(t, r.refused("--", "true"), "--allow .env")
}

// Synthetic input in a recognized token format. Never print a match.
var testToken = "ghp_" + strings.Repeat("Ab12Cd34Ef56", 3)

func TestSecretInSnapshotContents(t *testing.T) {
	r := newRepo(t)
	r.write("config.txt", "old\n"+testToken)
	r.git("add", "config.txt")
	r.write("config.txt", "ordinary\n")
	r.write("settings.txt", "ordinary\n\n"+testToken+"\n")
	msg := r.refused("--", "true")
	contains(t, msg, "settings.txt looks like it holds a secret", "line 3", "--allow settings.txt")
	excludes(t, msg, "config.txt", testToken)
}

func TestAllowOneLineAndOneFile(t *testing.T) {
	r := newRepo(t)
	r.write("allowed/.env", testToken)
	r.write("other/.env", "")
	r.write("notes.txt", testToken+" # betterleaks:allow\n"+testToken+"\n")
	msg := r.refused("--allow", "allowed/.env", "--", "true")
	contains(t, msg, "--allow other/.env", "notes.txt looks like it holds a secret (line 2)")
	excludes(t, msg, "allowed/.env", "line 1", testToken)
}

func TestLargeFileExceptionIsExact(t *testing.T) {
	r := newRepo(t)
	data := strings.Repeat("x", 10*1024*1024+1)
	r.write("logs/one.bin", data)
	r.write("logs/two.bin", data)
	r.write(".env", testToken)
	msg := r.refused("--allow", "logs/one.bin", "--allow", ".env", "--", "true")
	contains(t, msg, "logs/two.bin", "10 MB", "--allow logs/two.bin")
	excludes(t, msg, "logs/one.bin", ".env", testToken)
}

func TestLFSIsAlwaysRefused(t *testing.T) {
	r := newRepo(t)
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 1024\n"
	r.write("already.data", "no pointer")
	r.write("pointer", pointer)
	r.write(".gitattributes", "*.data filter=lfs diff=lfs merge=lfs -text\n")
	r.commit("LFS files")
	r.git("push", "origin", "main")
	r.write("fresh.data", "untracked")
	r.write("allowed", pointer)
	msg := r.refused("--allow", "already.data", "--allow", "allowed", "--", "true")
	contains(t, msg, "already.data", "pointer", "fresh.data", "allowed", "Git LFS", "Remove")
	excludes(t, msg, "--allow")
}

func TestNestedRepositoriesAreOmittedBeforeStaging(t *testing.T) {
	r := newRepo(t)
	r.git("init", "unborn")
	r.write("unborn/.env", "")
	r.git("worktree", "add", "--detach", "nested/tree", "HEAD")
	r.write("nested/tree/secret.key", "")
	r.git("clone", r.bare, "checkout")
	r.write("checkout/dev.env", "")
	r.write("outside.env", "")
	msg := r.refused("--", "true")
	contains(t, msg, "--allow outside.env")
	excludes(t, msg, "unborn/.env", "nested/tree/secret.key", "checkout/dev.env")
	for line := range strings.Lines(msg) {
		if strings.Contains(line, "left out") {
			contains(t, line, "unborn", "nested/tree", "checkout")
			return
		}
	}
	t.Errorf("missing one-line notice in %q", msg)
}

func TestStagedNestedRepositoryIsNotASubmodule(t *testing.T) {
	r := newRepo(t)
	r.git("clone", r.bare, "standalone")
	r.git("add", "standalone")
	r.git("update-index", "--assume-unchanged", "standalone")
	r.write("converted/secret.key", "")
	r.git("add", "converted")
	r.git("update-index", "--skip-worktree", "converted/secret.key")
	r.git("init", "converted")
	r.write("outside.env", "")
	msg := r.refused("--", "true")
	contains(t, msg, "--allow outside.env", "left out", "standalone", "converted")
	excludes(t, msg, "converted/secret.key")
}

type userState struct {
	git   map[string]string
	files map[string][sha256.Size]byte
}

func (r *repo) userState() userState {
	r.t.Helper()
	state := userState{
		git: map[string]string{
			"branch": r.git("rev-parse", "--abbrev-ref", "HEAD"),
			"HEAD":   r.git("rev-parse", "HEAD"),
			"index":  "",
			"stash":  r.git("stash", "list", "--format=%H"),
			"refs":   r.git("for-each-ref"),
			"status": r.git("status", "--porcelain=v2"),
			"config": r.git("config", "--local", "--list", "-z"),
		},
		files: make(map[string][sha256.Size]byte),
	}
	index := strings.TrimSuffix(r.git("rev-parse", "--git-path", "index"), "\n")
	for name := range strings.SplitSeq(index+"\x00"+r.git("ls-files", "-co", "-z"), "\x00") {
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.dir, path)
		}
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			continue // Gitlinks have a separate working tree.
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			r.t.Fatal(err)
		}
		if name == index {
			state.git["index"] = fmt.Sprintf("%x", sha256.Sum256(data))
		} else {
			state.files[name] = sha256.Sum256(data)
		}
	}
	return state
}

func (r *repo) checkUserState(before userState) {
	r.t.Helper()
	after := r.userState()
	for field, want := range before.git {
		if after.git[field] != want {
			r.t.Errorf("local %s changed", field)
		}
	}
	if !maps.Equal(before.files, after.files) {
		r.t.Error("working tree files changed")
	}
}

func TestHiddenEditsStayLocalAndUserStateIsIntact(t *testing.T) {
	r := newRepo(t)
	for _, path := range []string{"skip", "assume", "no-edit", "partial", "gone"} {
		r.write(path, "base\n")
	}
	r.write(".gitignore", "ignored\n")
	r.commit("local")
	r.write("partial", "save")
	r.git("stash", "push")
	r.git("update-index", "--skip-worktree", "skip")
	r.git("update-index", "--assume-unchanged", "assume", "no-edit")
	r.write("skip", testToken)
	r.write("assume", testToken)
	r.write("partial", "staged")
	r.git("add", "partial")
	r.write("partial", "unstaged")
	r.write("ignored", testToken)
	r.write("untracked.env", "")
	if err := os.Remove(filepath.Join(r.dir, "gone")); err != nil {
		t.Fatal(err)
	}
	r.git("init", "unborn")

	before := r.userState()
	msg := r.refused("--", "true")
	r.checkUserState(before)
	contains(t, msg, "--allow untracked.env")
	excludes(t, msg, "--allow assume", "--allow skip", "ignored", "no-edit", testToken)
	for line := range strings.Lines(msg) {
		if strings.Contains(line, "left out") {
			contains(t, line, "unborn", "skip", "assume")
			return
		}
	}
	t.Errorf("missing one-line notice in %q", msg)
}

func TestEveryCommandAndEnvironmentInputIsChecked(t *testing.T) {
	r := newRepo(t)
	r.write("other.env", "")
	msg := r.refused("--env", "FIRST="+testToken, "--capacity", "spot", "--cpu", "8", "--arch", "arm64", "--timeout", "15",
		"--env", "FIRST=clean", "--env=SECOND="+testToken, "--", "tool", testToken, "--value="+testToken)
	contains(t, msg, "--env FIRST", "--env SECOND", "argument 2", "argument 3", "secret", "--allow .github/workflows/gh-offload.yml", "--allow other.env")
	excludes(t, msg, testToken)
}

func TestGeneratedWorkflowReplacesLocalFileOnlyInSnapshot(t *testing.T) {
	r := newRepo(t)
	r.write(".github/workflows/gh-offload.yml", testToken)
	r.write("other.env", "")
	before := r.userState()
	msg := r.refused("--env", "VALUE=a=b", "--", "true")
	contains(t, msg, "--allow other.env")
	excludes(t, msg, "gh-offload.yml", testToken)
	r.checkUserState(before)
}

func TestAllowWorkflowDoesNotBypassItsLimits(t *testing.T) {
	r := newRepo(t)
	r.write("other.env", "")
	msg := r.refused("--allow", ".github/workflows/gh-offload.yml", "--env", "FIRST="+testToken, "--env", "LONG="+strings.Repeat("x", 500*1024), "--", "echo", testToken, strings.Repeat("'", 6000))
	contains(t, msg, "--allow other.env", "gh-offload.yml", "500 KB", "run", "21,000 characters", "Shorten")
	excludes(t, msg, "--allow .github/workflows", "argument 2", "--env FIRST", testToken)
}

func TestOnlyBetterleaksCommentsExemptTheLine(t *testing.T) {
	r := newRepo(t)
	r.write("sample.txt", testToken+" // betterleaks:allow\n"+testToken+" # gitleaks:allow\n"+testToken+" # betterleaks:allowed\n")
	msg := r.refused("--", "true")
	contains(t, msg, "line 2", "line 3")
	excludes(t, msg, "line 1", testToken)
}

func TestInvalidInputsAreReportedTogether(t *testing.T) {
	r := newRepo(t)
	msg := r.refused("--env", "not-valid="+testToken, "--env", "MISSING", "--allow", "--")
	contains(t, msg, "--env NAME=value", "--allow <path>", "-- <command>")
	if strings.Count(msg, "Invalid --env") != 2 || !strings.Contains(msg, "--env 1") || !strings.Contains(msg, "--env 2") {
		t.Errorf("cannot tell which --env inputs failed in %q", msg)
	}
	excludes(t, msg, testToken)
}

func TestGeneratedWorkflowContentsAreScanned(t *testing.T) {
	r := newRepo(t)
	r.write(".env", "")
	r.dir = filepath.Join(r.dir, testToken)
	if err := os.Mkdir(r.dir, 0755); err != nil {
		t.Fatal(err)
	}
	msg := r.refused("--", "true")
	contains(t, msg, "--allow .env", "--allow .github/workflows/gh-offload.yml", "working directory")
	excludes(t, msg, testToken)
}

func TestRemedyNamesExactlyOnePath(t *testing.T) {
	r := newRepo(t)
	r.write("config/testing only.key", "")
	r.write("config/other.key", "")
	r.write("--local.key", "")
	msg := r.refused("--allow", "config", "--", "true")
	contains(t, msg, "--allow 'config/testing only.key'", "--allow config/other.key", "--allow=--local.key")
}

func TestInternalOrigin(t *testing.T) {
	r := newRepo(t)
	r.transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		body := `{"full_name":"zeroae/example","private":true,"visibility":"internal"}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	contains(t, r.refused("--", "true"), "origin", "private zeroae")
}

func TestSplitIndexStaysIntact(t *testing.T) {
	r := newRepo(t)
	r.write("base", "base")
	r.commit("local")
	r.git("config", "core.splitIndex", "true")
	r.git("update-index", "--split-index")
	r.write(".env", "")
	indexFiles := func() []string {
		files, err := filepath.Glob(filepath.Join(r.dir, ".git", "sharedindex.*"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := indexFiles()
	contains(t, r.refused("--", "true"), "--allow .env")
	if !reflect.DeepEqual(before, indexFiles()) {
		t.Error("changed the shared index files")
	}
}

func TestOriginRewritesMustKeepTheSameRepository(t *testing.T) {
	for _, rewrite := range []string{"insteadOf", "pushInsteadOf"} {
		t.Run(rewrite, func(t *testing.T) {
			r := newRepo(t)
			r.git("config", "--unset", "url."+r.bare+".insteadOf")
			r.git("config", "url.git@github.com:zeroae/other.git."+rewrite, originURL)
			msg := r.refused("--", "true")
			contains(t, msg, "origin", "push URL", "private zeroae")
			excludes(t, msg, "other.git")
		})
	}
	for _, prefix := range []string{"git@github.com:", "ssh://git@ssh.github.com:443/", "https://user@github.com/", "https://user:local-only@github.com/"} {
		r := newRepo(t)
		r.git("config", "--unset", "url."+r.bare+".insteadOf")
		r.git("config", "url."+prefix+".insteadOf", "https://github.com/")
		r.write(".env", "")
		msg := r.refused("--", "true")
		contains(t, msg, "--allow .env")
		excludes(t, msg, "origin", "local-only")
	}
}

func TestSSHPushCannotPrompt(t *testing.T) {
	r := newRepo(t)
	r.git("remote", "set-url", "origin", "git@github.com:zeroae/example.git")
	bin := t.TempDir()
	for _, name := range []string{"ssh", "work-ssh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(`#!/bin/sh
case "$*:$GIT_ASKPASS:$SSH_ASKPASS_REQUIRE" in
  *BatchMode=yes*:false:never) echo "${0##*/} $*" > "$HOME/batch" ;;
esac
exit 1
`), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", bin)
	t.Setenv("GIT_ALLOW_PROTOCOL", "ssh")
	t.Setenv("GIT_ASKPASS", "echo")
	r.git("config", "core.sshCommand", "work-ssh -i 'work key' -o BatchMode=no")
	for _, tc := range []struct{ command, want string }{
		{"", "work-ssh -o BatchMode=yes -i work key -o BatchMode=no"},
		{"ssh -i 'env $(echo key)'", "ssh -o BatchMode=yes -i env $(echo key)"},
	} {
		t.Setenv("GIT_SSH_COMMAND", tc.command)
		got := invoke(r.dir, r.transport, &testClock{}, "--", "true")
		args, err := os.ReadFile(filepath.Join(bin, "batch"))
		if err != nil || got.code != 125 || !strings.HasPrefix(string(args), tc.want) {
			t.Errorf("expected noninteractive SSH failure with %q, got %q, %+v", tc.want, args, got)
		}
	}
}

func TestGitFailureNamesFileWithoutEchoingFilterOutput(t *testing.T) {
	r := newRepo(t)
	r.write(".gitattributes", "broken filter=test\n")
	r.write("broken", "local")
	r.git("config", "filter.test.clean", "echo private-detail >&2; exit 1")
	r.git("config", "filter.test.required", "true")
	msg := r.refused("--", "true")
	contains(t, msg, "broken", "clean filter", "Check")
	excludes(t, msg, "private-detail")
}

func TestDistributedLFSAttributesSurviveLocalOverrides(t *testing.T) {
	r := newRepo(t)
	r.write(".gitattributes", "*.data filter=lfs\n")
	r.write(".git/info/attributes", "*.data -filter\n")
	r.write("blob.data", "looks ordinary")
	contains(t, r.refused("--allow", "blob.data", "--", "true"), "blob.data uses Git LFS")
}

func checkRefusedMarkers(t *testing.T, files map[string]string) {
	t.Helper()
	r := newRepo(t)
	for path, body := range files {
		r.write(path, body)
	}
	msg := r.refused("--", "true")
	for path := range files {
		contains(t, msg, path+" looks like it holds a secret", "--allow "+path)
	}
	excludes(t, msg, testToken)
}

func TestQuotedMarkersAfterWordsCannotExemptFindings(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"function.py": "def sample(): return'" + testToken + " # betterleaks:allow'",
		"function.js": "function sample() { return'" + testToken + " // betterleaks:allow' }",
		"value.sh":    "key=abc'" + testToken + " # betterleaks:allow'",
		"value.sql":   "SELECT _binary'" + testToken + " -- betterleaks:allow'",
		"example.md":  "```python\ndef sample(): return'" + testToken + " # betterleaks:allow'\n```",
		"example.txt": "example'" + testToken + " # betterleaks:allow'",
	})
}

func TestUnmatchedQuotesCannotExposeLaterMarkers(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"size.yaml":  "title: 12\" monitor\nnote: \"" + testToken + " # betterleaks:allow\"",
		"label.ini":  "label = today's\nkey = '" + testToken + " ; betterleaks:allow'",
		"setup.sh":   "true;# it's fine\nkey='" + testToken + " # betterleaks:allow'",
		"disk.txt":   "A 5\" disk\n\"" + testToken + " # betterleaks:allow\"",
		"disk.md":    "A 5\" disk\n\"" + testToken + " <!-- betterleaks:allow -->\"",
		"ticks.yaml": "a: foo `bar\nb: \"baz` " + testToken + " # betterleaks:allow\"",
		"ticks.ini":  "a = foo `bar\nb = \"baz` " + testToken + " # betterleaks:allow\"",
	})
}

func TestStrayQuotesCannotExposeSameLineMarkers(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"markup.js": "const p = <p>Don't</p>; const k = '" + testToken + " // betterleaks:allow';",
		"disk.txt":  `A 5" disk: "` + testToken + ` # betterleaks:allow"`,
		"disk.md":   `A 5" disk: "` + testToken + ` <!-- betterleaks:allow -->"`,
		"size.yaml": `size " disk: "` + testToken + " # betterleaks:allow\n  end\"",
		"ticks.ini": "label = foo `bar \"baz` " + testToken + " # betterleaks:allow\"",
	})
}

func TestAmbiguousQuotedFieldsCannotExemptFindings(t *testing.T) {
	value := "'" + testToken + " # betterleaks:allow\n  end'"
	checkRefusedMarkers(t, map[string]string{
		"key.yaml":   "size:'disk: " + value,
		"dash.yml":   "-'disk: " + value,
		"example.md": "```yaml\nsize:'disk: " + value + "\n```",
		"label.txt":  "size: 'disk: " + value,
	})
}

func TestAmbiguousQuoteRunsCannotExemptFindings(t *testing.T) {
	shell := "key='''a'b''' " + testToken + " # betterleaks:allow'"
	checkRefusedMarkers(t, map[string]string{
		"adjacent.sh":  shell,
		"example.md":   "```sh\n" + shell + "\n```",
		"escaped.sql":  "SELECT '''a' || ''' " + testToken + " -- betterleaks:allow'",
		"escaped.yaml": "a: '''x'\nb: ''' " + testToken + " # betterleaks:allow'",
		"adjacent.c":   `const char *s = """a" """ ` + testToken + ` // betterleaks:allow";`,
		"tokens.css":   `a { content: """a" """ ` + testToken + ` /* betterleaks:allow */"; }`,
	})
}

func TestRawAndAlternativeLiteralsCannotExemptFindings(t *testing.T) {
	header := "const char *s = R\"(key\" " + testToken + " // betterleaks:allow\n)\";"
	query := "SELECT q'[key' " + testToken + " -- betterleaks:allow\n]' FROM sample"
	checkRefusedMarkers(t, map[string]string{
		"data.h":    header,
		"data.sql":  query,
		"header.md": "```c\n" + header + "\n```",
		"query.md":  "```sql\n" + strings.Replace(query, "q'", "NQ'", 1) + "\n```",
	})
}

func TestUnusualLineBreaksCannotHideOpeningQuotes(t *testing.T) {
	template := "const value = `first\n" + testToken + " // betterleaks:allow\nlast`"
	checkRefusedMarkers(t, map[string]string{
		"line.js":      "// note\u2028" + template,
		"paragraph.js": "// note\u2029" + template,
		"return.py":    "# note\rkey = '''first\n" + testToken + " # betterleaks:allow\nlast'''",
		"next.yaml":    "# note\u0085key: 'first\n  " + testToken + " # betterleaks:allow\n  last'",
	})
}

func TestJavaUnicodeEscapesStopLineExceptions(t *testing.T) {
	block := `// note \u000a String value = """
` + testToken + ` // betterleaks:allow
""";`
	checkRefusedMarkers(t, map[string]string{
		"block.java":  block,
		"example.md":  "```java\n" + block + "\n```",
		"quoted.java": `String value = "\u0061 ` + testToken + `"; // betterleaks:allow`,
	})
}

func TestMarkersInsideMultilineValuesCannotExemptFindings(t *testing.T) {
	data := testToken + " # betterleaks:allow"
	checkRefusedMarkers(t, map[string]string{
		"minus.sql":    "SELECT 1\n--'first\n" + testToken + " -- betterleaks:allow\nlast'",
		"doc.py":       "key = '''It's a sample\n" + data + "\n'''",
		"quoted.sh":    "key='first\n" + data + "\nlast'",
		"input.sh":     "cat <<'END'\n" + data + "\nEND",
		"quoted.sql":   "SELECT 'first\n" + testToken + " -- betterleaks:allow\nlast'",
		"literal.sql":  "SELECT $value$\n" + testToken + " -- betterleaks:allow\n$value$",
		"template.js":  "let key = `first\n" + testToken + " // betterleaks:allow\nlast`",
		"literal.yaml": "note: |\n  " + data,
		"quoted.yaml":  "note: \"first\n  " + data + "\n  last\"",
		"example.md":   "```python\nvalue = \"\"\"\n" + data + "\n\"\"\"\n```",
		"quoted.txt":   "sample: 'first\n" + data + "\nlast'",
	})
}

func TestBlockCommentsExemptOnlyTheirOwnLine(t *testing.T) {
	r := newRepo(t)
	r.write("sample.js", "let a = '"+testToken+"'; /* fixture, betterleaks:allow */\n"+
		"/* it's data */ let b = '"+testToken+" // betterleaks:allow'\n")
	r.write("example.md", "It's a fixture: "+testToken+" <!-- betterleaks:allow -->\n"+
		"Here we're using "+testToken+" without a comment\n")
	msg := r.refused("--", "true")
	for _, path := range []string{"sample.js", "example.md"} {
		contains(t, msg, path+" looks like it holds a secret (line 2)", "--allow "+path)
	}
	excludes(t, msg, "line 1", testToken)
}

func TestQuotedShellBackticksCannotExemptFindings(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"backticks.sh": "value=\"`echo \"" + testToken + " # betterleaks:allow\"`\"",
	})
}

func TestUnsupportedFenceCannotRestoreMarkdownComments(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"nested.md": "````sh\n```\n" + testToken + " <!-- betterleaks:allow -->\n````",
	})
}

func TestIndentedFenceCannotChangeCommentSyntax(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"nested.md":   "```sh\n    ```\n" + testToken + " <!-- betterleaks:allow -->\n```",
		"indented.md": "    ```sh\nkey=" + testToken + " # betterleaks:allow\n    ```",
	})
}

func TestAmbiguousCommentSyntaxCannotExemptFindings(t *testing.T) {
	checkRefusedMarkers(t, map[string]string{
		"assignment.txt":  "value=abc's " + testToken + " # betterleaks:allow\n'",
		"multiline.md":    "return's " + testToken + " <!-- betterleaks:allow -->\n'",
		"possessive.txt":  "Users' sample: '" + testToken + " # betterleaks:allow'",
		"apostrophe.md":   "At one o'clock: '" + testToken + " <!-- betterleaks:allow -->'",
		"unlabeled.md":    "```\nvalue = " + testToken + " <!-- betterleaks:allow -->\n```",
		"escape.py":       "key = 'it\\'s " + testToken + " # betterleaks:allow'",
		"mixed.txt":       "It's a quoted value: '" + testToken + " # betterleaks:allow'",
		"mixed.md":        "We're using '" + testToken + " <!-- betterleaks:allow -->'",
		"expression.py":   "value = f'{call(\"example\", '" + testToken + " # betterleaks:allow')}'",
		"unknown.data":    testToken + " # betterleaks:allow",
		"pattern.js":      "let q = /'/; let key = '" + testToken + " // betterleaks:allow'",
		"inline.md":       "``" + testToken + " <!-- betterleaks:allow -->``",
		"substitution.sh": "value=\"$(echo \"" + testToken + " # betterleaks:allow\")\"",
		"expression.js":   "class Sample { #key = '" + testToken + " // betterleaks:allow' }",
		"adjacent.sh":     "key='" + testToken + "'#'betterleaks:allow'",
		"backslash.sh":    "prefix='\\' value='" + testToken + " # betterleaks:allow'",
		"continued.sh":    "key=value\\\n#'" + testToken + " betterleaks:allow'",
		"long.lua":        "key = [=[\n" + testToken + " -- betterleaks:allow\n]=]",
		"fence.md":        "```sh\nkey=abc's " + testToken + " # betterleaks:allow\n'\n```",
		"nested.js":       "let value = `outer ${ `" + testToken + " // betterleaks:allow` }`",
	})
}

func TestAnAllowMarkerInsideDataIsNotAComment(t *testing.T) {
	r := newRepo(t)
	r.write("sample.json", `{"data":"`+testToken+`","note":"# betterleaks:allow"}`)
	r.write("other.txt", testToken+" betterleaks:allow")
	r.write("data.py", "key = b'"+testToken+" # betterleaks:allow'")
	r.write("data.md", "```python\nkey = fr'"+testToken+" # betterleaks:allow'\n```")
	r.write("data.sql", "SELECT N'"+testToken+" -- betterleaks:allow'")
	r.write("deploy.sh", "tool --label 'betterleaks:allow' "+testToken)
	r.write("sample.go", "const value = \""+testToken+" // betterleaks:allow\"")
	r.write("raw.go", "const value = `\n"+testToken+" // betterleaks:allow\n`")
	msg := r.refused("--", "true")
	contains(t, msg, "sample.json", "other.txt", "sample.go", "raw.go", "deploy.sh", "data.py", "data.sql", "data.md")
	excludes(t, msg, testToken)
}

func TestMalformedGitmodulesDoesNotHideOtherRefusals(t *testing.T) {
	r := newRepo(t)
	r.write(".gitmodules", "<<<<<<< HEAD\n=======\n>>>>>>> topic\n")
	r.write(".env", "local")
	msg := r.refused("--", "true")
	contains(t, msg, ".gitmodules", "submodule configuration", "--allow .env")
}

func TestWorkflowRefusesInputsItCannotRepresent(t *testing.T) {
	r := newRepo(t)
	msg := r.refused("--env", "proxy=first", "--env", "PROXY=second", "--env", "NAME=caf\xe9", "--", "echo", "caf\xe9")
	contains(t, msg, "--env", "proxy", "PROXY", "case", "UTF-8", "NAME", "argument 2")
	excludes(t, msg, "first", "second", "caf")
}

func TestUnreadableFileNamesPathAndRemedy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 files")
	}
	r := newRepo(t)
	r.write("protected file", "private-detail")
	if err := os.Chmod(filepath.Join(r.dir, "protected file"), 0); err != nil {
		t.Fatal(err)
	}
	msg := r.refused("--", "true")
	contains(t, msg, "protected file", "Permission denied", "Check file permissions")
	excludes(t, msg, "private-detail")
}

func TestRewriteChangedDuringPreparationCannotRedirectThePush(t *testing.T) {
	r := newRepo(t)
	verify := r.transport
	r.transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		r.git("config", "url.git@github.com:other/example.git.pushInsteadOf", originURL)
		return verify.RoundTrip(req)
	})
	got := invoke(r.dir, r.transport, &testClock{}, "--", "true")
	if got.code != 125 || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.err, "origin", "push URL", "rewrites")
	excludes(t, got.err, "other/example")
}

func TestRealCommentsAfterContractionsAndQuotedValues(t *testing.T) {
	r := newRepo(t)
	files := map[string]string{
		"comment.sh":   "  # Don't edit this file\nkey=" + testToken + " # betterleaks:allow",
		"comment.yaml": "# Set \"key\" first\nkey: '" + testToken + "' # betterleaks:allow",
		"comment.js":   "// Don't edit\r\nlet key = '" + testToken + "'; // betterleaks:allow",
		"comment.java": `String value = "` + testToken + `"; // betterleaks:allow`,
		"escape.js":    `const value = "\u0061 ` + testToken + `"; // betterleaks:allow`,
		"comment.sql":  "-- Don't edit\n--------\nSELECT N'" + testToken + "' -- betterleaks:allow",
		"comment.lua":  "--Don't edit\nkey = '" + testToken + "' --betterleaks:allow",
		"quoted.py":    "key = 'it\\'s " + testToken + "' # betterleaks:allow",
		"quoted.js":    "let value = 'it\\'s " + testToken + "'; // betterleaks:allow",
		"fixture.md":   "It's a fixture: " + testToken + " <!-- betterleaks:allow -->",
		"fixture.txt":  "Here we're using " + testToken + " # betterleaks:allow",
		"fixture.yaml": "note: I'm using " + testToken + " # betterleaks:allow",
		"quoted.yaml":  "note: \"" + testToken + "\" # betterleaks:allow",
		"list.yaml":    "env:\n  - name: \"sample\"\n    value: " + testToken + " # betterleaks:allow",
		"paths.yml":    "- example.org/name: '" + testToken + "' # betterleaks:allow",
		"fenced.md":    "   ```sh\nkey='" + testToken + "' # betterleaks:allow\n   ```\n" + testToken + " <!-- betterleaks:allow -->",
		"function.py":  "def sample(): return'" + testToken + "' # betterleaks:allow",
		"function.js":  "function sample() { return'" + testToken + "' } // betterleaks:allow",
		"value.sh":     "key=abc'" + testToken + "' # betterleaks:allow",
		"value.sql":    "SELECT _binary'" + testToken + "' -- betterleaks:allow",
	}
	for path, body := range files {
		r.write(path, body)
	}
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "true")
	if got.code != 0 {
		t.Fatalf("expected comments to permit the Snapshot, got exit %d", got.code)
	}
	for path, body := range files {
		if r.remote("show", a.sha+":"+path) != body {
			t.Errorf("missing permitted contents in %s", path)
		}
	}
}

func TestAllowMarkerAnywhereInATrailingComment(t *testing.T) {
	r := newRepo(t)
	r.write("fixture.go", "const sample = \""+testToken+"\"// don't remove, betterleaks:allow")
	r.write("fixture.md", "```sh\nkey="+testToken+" # betterleaks:allow\n```")
	r.write("fixture.yaml", "note: don't use "+testToken+" # betterleaks:allow")
	r.write("fixture.py", "key = fr'"+testToken+"' # betterleaks:allow")
	r.write("fixture.sql", "SELECT N'"+testToken+"' -- betterleaks:allow")
	r.write("fixture.sh", "tool --token "+testToken+" # betterleaks:allow")
	r.write("fixture.ini", "sample="+testToken+" ; betterleaks:allow")
	r.write("fixture.js", "let x = \""+testToken+"\";// betterleaks:allow")
	r.write("notes.txt", "don't use "+testToken+" ## test fixture, betterleaks:allow")
	r.write("blocked.txt", testToken)
	msg := r.refused("--", "true")
	contains(t, msg, "blocked.txt")
	excludes(t, msg, "fixture.", "notes.txt", testToken)
}

func TestOriginCheckFailsPromptly(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho diagnostic >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tt := range []struct {
		name      string
		transport http.RoundTripper
		wait      time.Duration
	}{
		{"signed out", ghTransport{}, 0},
		{"offline", roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("offline")
		}), 3 * time.Second},
		{"unavailable", roundTrip(func(*http.Request) (*http.Response, error) {
			return response(503, ""), nil
		}), 3 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			got := invoke(r.dir, tt.transport, a.clock, "--", "true")
			if elapsed := a.clock.Now().Sub(a.start); got.code != 125 || got.out != "" || elapsed != tt.wait {
				t.Fatalf("after %s, got %+v", elapsed, got)
			}
			contains(t, got.err, "cannot verify origin", "gh auth status")
			excludes(t, got.err, "diagnostic")
		})
	}
}
