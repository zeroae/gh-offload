package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type result struct {
	code     int
	out, err string
}

func invoke(dir string, transport http.RoundTripper, clock clock, args ...string) result {
	var out, stderr bytes.Buffer
	code := run(args, dir, &out, &stderr, transport, clock)
	return result{code, out.String(), stderr.String()}
}

func (r *repo) remote(args ...string) string {
	r.t.Helper()
	return strings.TrimSuffix(git(r.t, r.bare, args...), "\n")
}

func (r *repo) offlineAfterPush() http.RoundTripper {
	return roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/zeroae/example" {
			return r.transport.RoundTrip(req)
		}
		return nil, fmt.Errorf("offline")
	})
}

func TestInterruptedFollowingLeavesOnlyTheOffloadBranch(t *testing.T) {
	r := newRepo(t)
	r.git("tag", "-a", "stay-local", "-m", "do not send")
	r.git("config", "push.followTags", "true")
	r.git("config", "push.recurseSubmodules", "on-demand")
	r.write(".git/hooks/pre-push", "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(r.dir, ".git/hooks/pre-push"), 0755); err != nil {
		t.Fatal(err)
	}
	before := r.userState()
	cmd := []string{"echo", "[skip ci]", "[ci skip]", "[skip actions]", "two words", ""}
	got := invoke(r.dir, r.offlineAfterPush(), &testClock{}, append([]string{"--"}, cmd...)...)
	if got.code != 125 || got.out != "" {
		t.Fatalf("interrupted, got %+v", got)
	}
	branch := r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
	id, ok := strings.CutPrefix(branch, "offload/")
	if !ok || id == "" || strings.Contains(id, "\n") {
		t.Fatalf("expected one Offload branch, got %q, stderr %q", branch, got.err)
	}
	if tags := r.remote("tag"); tags != "" {
		t.Errorf("also pushed %q", tags)
	}
	msg := r.remote("show", "-s", "--format=%B", branch)
	contains(t, msg, "offload "+id, "gh-offload ")
	excludes(t, msg, "[skip", "[ci skip]")
	_, encoded, _ := strings.Cut(msg, "\nargv ")
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	var argv []string
	if err != nil || json.Unmarshal(raw, &argv) != nil || !reflect.DeepEqual(argv, cmd) {
		t.Errorf("can't recover command from %q", msg)
	}
	contains(t, got.err, "offload "+id, "no result")
	r.checkUserState(before)
}

// GitHub lists other workflows and events before the push run appears.
// The run is queued, starts at 5s, and finishes at 12s.
type actions struct {
	r        *repo
	clock    *testClock
	start    time.Time
	ref, sha string
	exit     int
}

func newActions(r *repo) *actions {
	start := time.Unix(1_800_000_000, 0).UTC()
	return &actions{r: r, clock: &testClock{now: start}, start: start}
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func (a *actions) RoundTrip(req *http.Request) (*http.Response, error) {
	t := a.r.t
	elapsed := a.clock.Now().Sub(a.start)
	if elapsed > time.Minute {
		t.Fatalf("still waiting at %s", elapsed)
	}
	if req.Method != http.MethodGet || req.URL.Host != "api.github.com" {
		t.Errorf("unexpected request %s %s", req.Method, req.URL)
		return nil, fmt.Errorf("unexpected request")
	}
	status, conclusion := "queued", ""
	if elapsed >= 12*time.Second {
		status, conclusion = "completed", "success"
		if a.exit != 0 {
			conclusion = "failure"
		}
	} else if elapsed >= 5*time.Second {
		status = "in_progress"
	}
	path := strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example")
	switch path {
	case "":
		return a.r.transport.RoundTrip(req)
	case "/actions/runs":
		if a.sha == "" {
			a.ref = a.r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/")
			a.sha = a.r.remote("rev-parse", a.ref)
		}
		if req.URL.Query().Has("head_sha") || req.URL.Query().Has("event") {
			t.Error("expected the plain runs list")
		}
		runs := fmt.Sprintf(`{"id":21,"head_sha":"other","event":"push","path":".github/workflows/gh-offload.yml"},
			{"id":22,"head_sha":%[1]q,"event":"push","path":"another.yml"},
			{"id":23,"head_sha":%[1]q,"event":"workflow_dispatch","path":".github/workflows/gh-offload.yml"}`, a.sha)
		if elapsed >= 2*time.Second {
			runs += fmt.Sprintf(`,{"id":24,"head_sha":%q,"event":"push","path":".github/workflows/gh-offload.yml@refs/heads/%s","html_url":"https://github.com/zeroae/example/actions/runs/24","status":%q}`, a.sha, a.ref, status)
		}
		return response(200, `{"workflow_runs":[`+runs+`]}`), nil
	case "/actions/runs/24":
		return response(200, fmt.Sprintf(`{"id":24,"status":%q,"conclusion":%q}`, status, conclusion)), nil
	case "/actions/runs/24/jobs":
		if status == "queued" {
			return response(200, `{"jobs":[{"id":56,"status":"queued","started_at":null,"steps":[]}]}`), nil
		}
		return response(200, fmt.Sprintf(`{"jobs":[{"id":56,"started_at":%q,"status":%q,"conclusion":%q,"steps":[
			{"number":2,"name":"Run actions/checkout@v4","conclusion":"success"},
			{"number":3,"name":"offload","status":%q,"conclusion":%q}]}]}`,
			a.start.Add(5*time.Second).Format(time.RFC3339), status, conclusion, status, conclusion)), nil
	case "/check-runs/56/annotations":
		return response(200, fmt.Sprintf(`[{"annotation_level":"warning","message":"Process completed with exit code 9."},{"annotation_level":"failure","message":"Process completed with exit code %d."}]`, a.exit)), nil
	case "/actions/jobs/56/steps/3/logs":
		if status != "completed" {
			t.Error("read output before completion")
		}
		if a.exit != 0 {
			const ts = "2027-01-15T08:00:01.1234567Z "
			return response(200, ts+"##[group]Run sh\n"+ts+"##[endgroup]\n"+ts+"Process completed with exit code 3.\n"+ts+"stderr\n"+ts+fmt.Sprintf("##[error]Process completed with exit code %d.\n", a.exit)), nil
		}
		return response(200, "2027-01-15T08:00:00.1234567Z ##[group]Run echo hello\n2027-01-15T08:00:00.2345678Z ##[endgroup]\n2027-01-15T08:00:01.1234567Z hello\n"), nil
	}
	t.Errorf("unexpected request %s", req.URL)
	return nil, fmt.Errorf("unexpected request")
}

func TestFollowOnlyTheMatchingRunAndReturnItsOutput(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	var out, stderr bytes.Buffer
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/zeroae/example/actions/runs/24/jobs" {
			contains(t, stderr.String(), "echo hello, on fargate-spot", "https://github.com/zeroae/example/actions/runs/24")
			if out.Len() != 0 {
				t.Error("wrote to stdout before completion")
			}
		}
		return a.RoundTrip(req)
	})
	code := run([]string{"--", "echo", "hello"}, r.dir, &out, &stderr, transport, a.clock)
	if code != 0 || out.String() != "hello\n" {
		t.Fatalf("got %d, stdout %q, stderr %q", code, out.String(), stderr.String())
	}
	id := strings.TrimPrefix(a.ref, "offload/")
	contains(t, stderr.String(), "offload "+id+": echo hello, on fargate-spot", "sent 1 file, 0 untracked", "started after 5s", "offload "+id+": exit 0 after")
	if branches := r.remote("for-each-ref", "refs/heads/offload/"); branches != "" {
		t.Errorf("completed branch left behind: %s", branches)
	}
}

func TestOffloadPreservesLocalRefsBeforeAndAfterFetch(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	before := r.userState()
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			// The push must not create a tracking ref. If the user fetches
			// while following, cleanup must not delete their tracking ref.
			r.checkUserState(before)
			r.git("fetch", "origin")
			if r.git("for-each-ref", "--format=%(objectname)", "refs/remotes/origin/offload/") != a.sha+"\n" {
				t.Fatal("fetch did not create the Offload tracking ref")
			}
			before = r.userState()
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "echo", "hello")
	if got.code != 0 || got.out != "hello\n" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatal("expected a completed Offload and remote branch cleanup")
	}
	r.checkUserState(before)
}

func TestFailedCommandReturnsItsOwnExitCodeFromTheAnnotation(t *testing.T) {
	for _, code := range []int{7, 124, 125, 130} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			r := newRepo(t)
			a := &windowRun{actions: newActions(r), windows: []windowLog{
				{2 * time.Second, windowBody(stamp + "Process completed with exit code 3.\n" + stamp + "stderr\n")},
			}}
			a.exit = code
			got := invoke(r.dir, a, a.clock, "--", "sh", "-c", fmt.Sprintf("echo 'Process completed with exit code 3.'; echo stderr >&2; exit %d", code))
			if got.code != code || got.out != "Process completed with exit code 3.\nstderr\n" {
				t.Errorf("got %+v", got)
			}
			lines := strings.Split(strings.TrimSpace(got.err), "\n")
			contains(t, lines[len(lines)-1], fmt.Sprintf(": exit %d after", code))
			excludes(t, got.err, "no result", "cancelled", "timed out")
			if branches := r.remote("for-each-ref", "refs/heads/offload/"); branches != "" {
				t.Errorf("completed branch left behind: %s", branches)
			}
		})
	}
}

func TestFailedCheckoutIsUnstartedEvenWithAnExitAnnotation(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	a.exit = 1
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/24/jobs") && a.clock.Now().Sub(a.start) >= 12*time.Second {
			return response(200, `{"jobs":[{"id":56,"status":"completed","conclusion":"failure","steps":[
				{"name":"Run actions/checkout@v4","number":2,"conclusion":"failure"},
				{"name":"offload","number":3,"conclusion":"skipped"}]}]}`), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "true")
	if got.code != 125 || got.out != "" {
		t.Errorf("checkout failure, got %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.err), "\n")
	contains(t, lines[len(lines)-1], "no result", "checkout", "did not start")
	excludes(t, got.err, "exit 1")
	if branches := r.remote("for-each-ref", "refs/heads/offload/"); branches != "" {
		t.Errorf("completed branch left behind: %s", branches)
	}
}

func TestRedirectedStepLogUsesNoGitHubCredentials(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho scripted\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "logs.example.org" {
			if _, limited := req.Context().Deadline(); limited {
				t.Error("active download has a whole-body deadline")
			}
			if req.Header.Get("Authorization") != "" {
				t.Error("GitHub authorization reached log storage")
			}
			return response(200, "2027-01-15T08:00:00Z ##[endgroup]\n2027-01-15T08:00:01Z downloaded\n"), nil
		}
		if req.Header.Get("Authorization") != "Bearer scripted" {
			t.Error("missing API authorization")
		}
		if strings.HasSuffix(req.URL.Path, "/logs") {
			res := response(http.StatusFound, "")
			res.Header = http.Header{"Location": {"https://logs.example.org/output"}}
			return res, nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, ghTransport{}, a.clock, "--", "echo", "downloaded")
	if got.code != 0 || got.out != "downloaded\n" {
		t.Fatalf("got %+v", got)
	}
}

func TestStepLogStripsOnlyRunnerFramingAcrossBlocks(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	const ts = "2027-01-15T08:00:00.1234567Z "
	header := "\ufeff" + ts + "##[group]Run ./build\r\n" + ts + "  shell: bash\r\n" + ts + "##[endgroup]\r\n"
	long := strings.Repeat("x", 2*1024*1024-len(header)-len(ts)-1) + "\n"
	last := "\x1b[32mok\x1b[0m \ufeff in output"
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			return response(200, header+ts+long+"\ufeff"+ts+"\n"+ts+last), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "./build")
	if got.code != 0 || got.out != long+"\n"+last {
		t.Errorf("unexpected step output (%d bytes, tail %q), stderr %s", len(got.out), got.out[max(0, len(got.out)-80):], got.err)
	}
}

func TestCommandLogMayAppearAfterCompletion(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			elapsed := a.clock.Now().Sub(a.start)
			if elapsed < 20*time.Second {
				return response(404, `{"message":"Not Found"}`), nil
			}
			if elapsed < 30*time.Second {
				return response(503, ""), nil
			}
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "echo", "hello")
	if got.code != 0 || got.out != "hello\n" {
		t.Errorf("delayed log, got %+v", got)
	}
}

func TestOffloadSendsWorkingFilesAndLeavesLocalStateAlone(t *testing.T) {
	r := newRepo(t)
	r.write(".gitignore", "ignored\n")
	for _, path := range []string{"skip", "assume", "both", "gone", "deleted"} {
		r.write(path, "base")
	}
	r.commit("on origin")
	r.git("push", "origin", "main")
	parent := r.remote("rev-parse", "main")
	r.write(".env.local", "removed before sending")
	r.commit("only on second remote")
	second := filepath.Join(t.TempDir(), "other.git")
	r.git("init", "--bare", second)
	r.git("remote", "add", "other", second)
	r.git("push", "other", "main")
	r.git("rm", ".env.local")
	r.git("commit", "-m", "remove local secret")
	r.write("both", "stashed")
	r.git("stash", "push")
	r.write("both", "staged")
	r.write("added", "staged only")
	r.git("add", "both", "added")
	r.write("both", "on disk")
	r.write("untracked", "new")
	r.write("ignored", testToken)
	if err := os.Remove(filepath.Join(r.dir, "gone")); err != nil {
		t.Fatal(err)
	}
	r.git("update-index", "--skip-worktree", "skip", "deleted")
	if err := os.Remove(filepath.Join(r.dir, "deleted")); err != nil {
		t.Fatal(err)
	}
	r.git("update-index", "--assume-unchanged", "assume")
	r.write("skip", testToken)
	r.write("assume", testToken)
	r.git("init", "unborn")
	r.write("unborn/secret.key", "")
	r.git("worktree", "add", "--detach", "nested/tree", "HEAD")
	before := r.userState()
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "echo", "hello")
	if got.code != 0 {
		t.Fatalf("got %+v", got)
	}
	r.checkUserState(before)
	contains(t, got.err, "sent 8 files, 1 of them untracked")
	if strings.Count(got.err, "left out") != 1 {
		t.Errorf("wanted one line naming omissions in %q", got.err)
	}
	for line := range strings.Lines(got.err) {
		if strings.Contains(line, "left out") {
			contains(t, line, "unborn", "nested/tree", "skip", "assume", "deleted")
		}
	}
	if p := r.remote("show", "-s", "--format=%P", a.sha); p != parent {
		t.Errorf("parent %s, want %s", p, parent)
	}
	paths := r.remote("ls-tree", "-r", "--name-only", a.sha)
	if paths != ".github/workflows/gh-offload.yml\n.gitignore\nadded\nassume\nboth\ndeleted\nskip\nuntracked" {
		t.Errorf("unexpected Snapshot files: %s", paths)
	}
	for path, want := range map[string]string{"both": "on disk", "added": "staged only", "untracked": "new", "assume": "base", "skip": "base"} {
		if body := r.remote("show", a.sha+":"+path); body != want {
			t.Errorf("wrong contents of %s", path)
		}
	}
}

func TestConcurrentOffloadsKeepUnpushedHistoryLocalWithoutAParent(t *testing.T) {
	r := newRepo(t)
	r.write(".env", "only in history")
	r.commit("local secret")
	r.git("rm", ".env")
	r.write("script", "echo hello")
	r.commit("local removal")
	t.Setenv("TMPDIR", r.dir)
	r.git("update-ref", "-d", "refs/remotes/origin/main")
	before := r.userState()
	results := make(chan result, 3)
	for range cap(results) {
		go func() {
			results <- invoke(r.dir, r.offlineAfterPush(), &testClock{}, "--", "sh", "script")
		}()
	}
	for range cap(results) {
		got := <-results
		if got.code != 125 || got.out != "" || strings.Contains(got.err, "cannot send") {
			t.Errorf("expected interrupted following, got %+v", got)
		}
	}
	branches := strings.Fields(r.remote("for-each-ref", "--format=%(refname:short)", "refs/heads/offload/"))
	if len(branches) != cap(results) {
		t.Fatalf("expected a distinct branch for each Offload, got %v", branches)
	}
	for _, branch := range branches {
		if parents := r.remote("show", "-s", "--format=%P", branch); parents != "" {
			t.Errorf("%s sent history: %s", branch, parents)
		}
		if paths := r.remote("ls-tree", "-r", "--name-only", branch); paths != ".github/workflows/gh-offload.yml\nscript" {
			t.Errorf("unexpected files in Snapshot: %s", paths)
		}
		if r.remote("show", branch+":script") != "echo hello" {
			t.Errorf("%s lost working files", branch)
		}
	}
	r.checkUserState(before)
}

func TestPushedWorkflowRunsOnePieceWithLiteralArgumentsAndEnvironment(t *testing.T) {
	r := newRepo(t)
	const folder = "sub folder/${{ github.ref }}"
	r.write(folder+"/source", testToken+" # betterleaks:allow\n")
	r.write("test.key", testToken)
	dir := filepath.Join(r.dir, folder)
	a := newActions(r)
	args := []string{"--allow", "test.key", "--env", "FIRST=with spaces", "--env=SECOND=${{ github.actor }}=x",
		"--", "sh", "-c", `printf '%s\n' "$FIRST" "$SECOND" "$@"`, "show", "", "two words", "a'b", `"quote"`, "$(false)", "${{ github.token }}", "[skip ci]"}
	got := invoke(dir, a, a.clock, args...)
	if got.code != 0 {
		t.Fatalf("got %+v", got)
	}
	if r.remote("show", a.sha+":test.key") != testToken || r.remote("show", a.sha+":"+folder+"/source") != testToken+" # betterleaks:allow" {
		t.Fatal("missing permitted file or line")
	}
	var workflow struct {
		On          map[string]struct{ Branches []string }
		Permissions map[string]string
		Jobs        map[string]struct {
			Labels   []string `json:"runs-on"`
			Timeout  int      `json:"timeout-minutes"`
			Strategy struct {
				FailFast *bool `json:"fail-fast"`
				Matrix   map[string][]int
			}
			Steps []struct {
				Uses, Name, Run string
				Dir             string `json:"working-directory"`
				With            map[string]any
				Env             map[string]string
			}
		}
	}
	body := r.remote("show", a.sha+":.github/workflows/gh-offload.yml")
	if err := json.Unmarshal([]byte(body), &workflow); err != nil {
		t.Fatal(err)
	}
	if len(workflow.On) != 1 || !reflect.DeepEqual(workflow.On["push"].Branches, []string{"offload/**"}) ||
		!reflect.DeepEqual(workflow.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("unexpected trigger or permissions: %s", body)
	}
	j := workflow.Jobs["piece"]
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	labels := []string{"self-hosted", "ci-fargate-spot", "ci-cpu-4", arch, "ci-job-${{ github.run_id }}-${{ github.run_attempt }}-piece-${{ strategy.job-index }}"}
	if len(workflow.Jobs) != 1 || !reflect.DeepEqual(j.Labels, labels) || j.Timeout != 110 ||
		j.Strategy.FailFast == nil || *j.Strategy.FailFast || !reflect.DeepEqual(j.Strategy.Matrix, map[string][]int{"piece": {1}}) {
		t.Errorf("unexpected Piece or machine: %s", body)
	}
	if len(j.Steps) < 3 || !strings.HasPrefix(j.Steps[0].Uses, "actions/checkout@") || j.Steps[0].With["persist-credentials"] != false || j.Steps[2].Name != "offload" {
		t.Fatalf("unexpected steps: %s", body)
	}
	// Apply only the runner's literal expression and let a real shell
	// interpret the pushed script, including its quoting.
	expand := func(s string) string {
		const escape = "${{ '${{' }}"
		excludes(t, strings.ReplaceAll(s, escape, ""), "${{")
		return strings.ReplaceAll(s, escape, "${{")
	}
	runner := t.TempDir()
	if out, err := shellStep(t, runner, j.Steps[1].Run).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %s (%v)", out, err)
	}
	step := j.Steps[2]
	if expand(step.Dir) != folder {
		t.Fatalf("wrong working directory %q", step.Dir)
	}
	cmd := shellStep(t, runner, expand(step.Run))
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "FIRST="+expand(step.Env["FIRST"]), "SECOND="+expand(step.Env["SECOND"]))
	out, err := cmd.Output()
	if err != nil || string(out) != "with spaces\n${{ github.actor }}=x\n\ntwo words\na'b\n\"quote\"\n$(false)\n${{ github.token }}\n[skip ci]\n" {
		t.Errorf("runner command produced %q (%v)", out, err)
	}
}

func TestOffloadLeavesMergeUnresolvedAndSendsConflictMarkers(t *testing.T) {
	r := newRepo(t)
	r.write("note", "base\n")
	r.commit("base file")
	r.git("checkout", "-b", "topic")
	r.write("note", "topic\n")
	r.commit("topic change")
	r.git("checkout", "main")
	r.write("note", "main\n")
	r.commit("main change")
	merge := exec.Command("git", "merge", "topic")
	merge.Dir = r.dir
	if err := merge.Run(); err == nil || r.git("ls-files", "-u") == "" {
		t.Fatal("expected a merge conflict")
	}
	before := r.userState()
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "cat", "note")
	if got.code != 0 {
		t.Fatalf("got %+v", got)
	}
	if body := r.remote("show", a.sha+":note"); body != "<<<<<<< HEAD\nmain\n=======\ntopic\n>>>>>>> topic" {
		t.Errorf("unexpected conflict contents %q", body)
	}
	r.checkUserState(before)
}

func TestHelpWorksOutsideACheckoutWithoutGitHub(t *testing.T) {
	transport := roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("help contacted GitHub")
		return nil, nil
	})
	got := invoke(t.TempDir(), transport, &testClock{}, "--help")
	if got.code != 0 || got.err != "" {
		t.Fatalf("got %+v", got)
	}
	contains(t, got.out, "gh offload", "-- <command>", "--env NAME=value", "--allow <path>", "private", "zeroae", "Fargate Spot", "4 vCPUs", "110 minutes", "untracked", "ignored", "10 MB", "Git LFS", "betterleaks:allow", ".github/workflows/gh-offload.yml", "stdout", "stderr", "exit code", "125", "no result", "exits 125")
}

func TestCommandOutputThatLooksLikeARunnerMessage(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	const line = "##[error]Process completed with exit code 42."
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			const ts = "2027-01-15T08:00:00Z "
			return response(200, ts+"##[group]Run ./test\n"+ts+"##[endgroup]\n"+ts+line+"\n"+ts+"done\n"), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "./test")
	if got.code != 0 || got.out != line+"\ndone\n" {
		t.Fatalf("got %+v", got)
	}
}

func TestCleanupPreservesAChangedBranchAndTheCommandResult(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	a.exit = 7
	main := r.remote("rev-parse", "main")
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			r.remote("update-ref", "refs/heads/"+a.ref, main, a.sha)
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "sh", "-c", "exit 7")
	if got.code != 7 || r.remote("rev-parse", a.ref) != main {
		t.Fatalf("cleanup affected result or removed the replacement branch: %+v", got)
	}
	contains(t, got.err, "could not delete "+a.ref, ": exit 7 after")
}

func TestStepLogWithoutAHeaderStillReturnsTheCommandOutput(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/logs") {
			return response(200, "\ufeff2027-01-15T08:00:00.1234567Z output\n"), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "echo", "output")
	if got.code != 0 || got.out != "output\n" {
		t.Fatalf("got %+v", got)
	}
}

func TestRefusalEndsWithNoResult(t *testing.T) {
	r := newRepo(t)
	r.write("config.env", "")
	msg := r.refused("--", "true")
	lines := strings.Split(strings.TrimSpace(msg), "\n")
	contains(t, lines[len(lines)-1], "no result")
}

// Force Git to rely on the index timestamp for same-size edits.
func (r *repo) racyTimestamp() func(string) {
	r.git("config", "core.trustctime", "false")
	r.git("config", "core.checkStat", "minimal")
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	return func(path string) {
		if err := os.Chtimes(filepath.Join(r.dir, path), stamp, stamp); err != nil {
			r.t.Fatal(err)
		}
	}
}

func TestRacyIndexEntryUsesTheWorkingFile(t *testing.T) {
	r := newRepo(t)
	setTime := r.racyTimestamp()
	r.write("limit", "1")
	setTime("limit")
	r.git("clone", r.bare, "nested")
	r.git("add", "limit", "nested")
	setTime(".git/index")
	r.write("limit", "2")
	setTime("limit")
	before := r.userState()
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "cat", "limit")
	if got.code != 0 || r.remote("show", a.sha+":limit") != "2" {
		t.Fatalf("Snapshot missed a same-size edit at the index timestamp: %+v", got)
	}
	r.checkUserState(before)
}

func TestSparseCheckoutIncludesUntrackedFilesOutsideTheCone(t *testing.T) {
	r := newRepo(t)
	r.write("outside/old", "committed")
	r.write("inside/source", "work")
	r.commit("both folders")
	r.git("sparse-checkout", "set", "inside")
	r.write("outside/new", "untracked")
	before := r.userState()
	a := newActions(r)
	got := invoke(r.dir, a, a.clock, "--", "true")
	if got.code != 0 {
		t.Fatalf("sparse checkout: %+v", got)
	}
	excludes(t, got.err, "left out")
	contains(t, got.err, "1 of them untracked")
	if r.remote("show", a.sha+":outside/new") != "untracked" || r.remote("show", a.sha+":outside/old") != "committed" {
		t.Fatal("missing files outside the cone")
	}
	r.checkUserState(before)
}

func TestIgnoredOnlyWorkingDirectoryExistsOnRunner(t *testing.T) {
	r := newRepo(t)
	const dir = "build/sub folder"
	r.write(".gitignore", "build/\n")
	r.write(dir+"/cache", "ignored")
	a := newActions(r)
	got := invoke(filepath.Join(r.dir, dir), a, a.clock, "--", "pwd")
	if got.code != 0 {
		t.Fatalf("got %+v", got)
	}
	runner := t.TempDir()
	git(t, runner, "clone", "-q", r.bare, ".")
	git(t, runner, "checkout", "-q", a.sha)
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run, Name string
				Dir       string `json:"working-directory"`
			}
		}
	}
	if err := json.Unmarshal([]byte(r.remote("show", a.sha+":.github/workflows/gh-offload.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	for _, step := range workflow.Jobs["piece"].Steps {
		cmd := shellStep(t, runner, step.Run)
		cmd.Dir = filepath.Join(runner, step.Dir)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if step.Name == "offload" {
			if !strings.HasSuffix(string(out), "/"+dir+"\n") {
				t.Fatalf("wrong directory %q", out)
			}
			return
		}
	}
	t.Fatal("no command step")
}

func TestFailedCommandChecksAllFailureAnnotations(t *testing.T) {
	const note = `{"annotation_level":"failure","message":"Process completed with exit code 7."}`
	for _, tc := range []struct {
		name, lastPage string
		code           int
	}{
		{"second page", "[" + note + "]", 7},
		{"failed window", `[{"annotation_level":"failure","message":"Process completed with exit code 1."}]`, 125},
		{"missing", "[]", 125},
		{"wait diagnostic", `[{"annotation_level":"failure","message":"Background step failed with exit code 1."}]`, 125},
		{"ambiguous", "[" + note + `,{"annotation_level":"failure","message":"Process completed with exit code 8."}]`, 125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			a := &windowRun{actions: newActions(r), windows: []windowLog{
				{2 * time.Second, windowBody(stamp + "Process completed with exit code 3.\n" + stamp + "stderr\n")},
			}}
			a.exit = 7
			if tc.name == "failed window" {
				a.lastWindowConclusion = "failure"
			}
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/annotations") {
					if req.URL.Query().Get("page") == "2" {
						return response(200, tc.lastPage), nil
					}
					warnings := strings.Repeat(`{"annotation_level":"warning","message":"Process completed with exit code 9."},`, 100)
					return response(200, "["+strings.TrimSuffix(warnings, ",")+"]"), nil
				}
				return a.RoundTrip(req)
			})
			got := invoke(r.dir, transport, a.clock, "--", "sh", "-c", "exit 7")
			if got.code != tc.code || got.out != "Process completed with exit code 3.\nstderr\n" {
				t.Fatalf("got %+v", got)
			}
			if tc.code == 125 {
				contains(t, got.err, "no result", "exit code", "annotation")
			}
		})
	}
}

func TestMatchingRunBeyondTheFirstPage(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	newer := strings.TrimSuffix(strings.Repeat(`{"id":25,"head_sha":"other","event":"push","path":"other.yml"},`, 100), ",")
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		// The match only becomes visible after the first scan. There are
		// thousands of older pages, so searching to the end cannot work.
		if strings.HasSuffix(req.URL.Path, "/actions/runs") && (req.URL.Query().Get("page") != "2" || a.clock.Now().Sub(a.start) < 2*time.Second) {
			return response(200, `{"total_count":500000,"workflow_runs":[`+newer+`]}`), nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "echo", "hello")
	if got.code != 0 || got.out != "hello\n" {
		t.Fatalf("got %+v", got)
	}
}

func TestTransientGitHubReadsKeepFollowingWithoutRepeatingOutput(t *testing.T) {
	r := newRepo(t)
	a := newActions(r)
	failures := map[string]int{"/actions/runs": 502, "/actions/runs/24": 429, "/actions/runs/24/jobs": 0, "/actions/jobs/56/steps/3/logs": 503}
	var resume time.Time
	transport := roundTrip(func(req *http.Request) (*http.Response, error) {
		if a.clock.Now().Before(resume) {
			t.Fatalf("sent %s before Retry-After elapsed", req.URL.Path)
		}
		path := strings.TrimPrefix(req.URL.Path, "/repos/zeroae/example")
		if status, ok := failures[path]; ok {
			delete(failures, path)
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			res := response(status, "")
			if status == 429 {
				res.Header = http.Header{"Retry-After": {"4"}}
				resume = a.clock.Now().Add(4 * time.Second)
			}
			return res, nil
		}
		return a.RoundTrip(req)
	})
	got := invoke(r.dir, transport, a.clock, "--", "echo", "hello")
	if got.code != 0 || got.out != "hello\n" || r.remote("for-each-ref", "refs/heads/offload/") != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestTransientAuthFailureWhileFollowingKeepsResult(t *testing.T) {
	for _, path := range []string{"/actions/runs", "/runs/24"} {
		t.Run(path, func(t *testing.T) {
			r := newRepo(t)
			a := newActions(r)
			failed := false
			transport := roundTrip(func(req *http.Request) (*http.Response, error) {
				if !failed && strings.HasSuffix(req.URL.Path, path) {
					failed = true
					return nil, errGHAuth
				}
				return a.RoundTrip(req)
			})
			got := invoke(r.dir, transport, a.clock, "--", "echo", "hello")
			if !failed || a.clock.Now().Sub(a.start) >= 2*time.Minute || got.code != 0 || got.out != "hello\n" {
				t.Fatalf("got %+v", got)
			}
			excludes(t, got.err, "gh auth status", "no result")
		})
	}
}
