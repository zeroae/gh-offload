package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The CLI owns the credential. Scripted transports never need a token.
type ghTransport struct{}

func (ghTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" {
		return http.DefaultTransport.RoundTrip(r)
	}
	cmd := exec.CommandContext(r.Context(), "gh", "auth", "token", "--hostname", "github.com")
	cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1")
	token, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return http.DefaultTransport.RoundTrip(req)
}

type github struct {
	ctx     context.Context
	client  *http.Client
	repo    string
	pushURL string
}

var originPattern = regexp.MustCompile(`(?i)^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([a-z0-9-]+/[a-z0-9_.-]+?)(?:\.git)?/?$`)

// Ask Git to apply both insteadOf and pushInsteadOf, including the
// command-only remote used for URL pushes. Never feed the expanded URL
// back to Git, which could rewrite it a second time.
func (g gitRepo) checkPushURL(url, repo string) error {
	const problem = "origin has a different push URL. Check Git URL rewrites and set origin to the same private zeroae repository on github.com."
	actual, err := g.git("remote", "get-url", "--push", "--all", "origin")
	if err != nil || strings.ContainsAny(actual, "\n\r") {
		return fmt.Errorf(problem)
	}
	// Older Git versions omit command-only remotes from get-url.
	list, err := g.git("-c", pushRemote(url), "remote", "-v")
	if err != nil || strings.Count(list, url+"\t"+actual+" (push)") != 1 || strings.Count(list, url+"\t") != 2 {
		return fmt.Errorf(problem)
	}
	if m := originPattern.FindStringSubmatch(actual); m != nil && strings.EqualFold(m[1], repo) {
		return nil
	}
	// Allow a local bare mirror reached via insteadOf. A push-only
	// redirect or a different network destination cannot qualify.
	if filepath.IsAbs(actual) && !strings.HasPrefix(actual, "//") {
		fetch, err := g.git("remote", "get-url", "origin")
		if err == nil && fetch == actual {
			if bare, err := g.git("--git-dir="+actual, "rev-parse", "--is-bare-repository"); err == nil && bare == "true" {
				return nil
			}
		}
	}
	return fmt.Errorf(problem)
}

func destination(g gitRepo, transport http.RoundTripper) (*github, error) {
	const remedy = "Set origin to a private zeroae repository on github.com."
	// Read the configured GitHub URL before Git applies insteadOf.
	url, err := g.git("config", "--get-all", "remote.origin.url")
	match := originPattern.FindStringSubmatch(url)
	if err != nil || match == nil {
		return nil, fmt.Errorf("origin is missing or is not a GitHub URL. %s", remedy)
	}
	if !strings.HasPrefix(strings.ToLower(match[1]), "zeroae/") {
		return nil, fmt.Errorf("origin is outside zeroae. %s", remedy)
	}
	if pushURL, err := g.git("config", "--get-all", "remote.origin.pushurl"); err == nil {
		push := originPattern.FindStringSubmatch(pushURL)
		if push == nil || !strings.EqualFold(push[1], match[1]) {
			return nil, fmt.Errorf("origin has a different push URL. %s", remedy)
		}
		url = pushURL
	}
	if err := g.checkPushURL(url, match[1]); err != nil {
		return nil, err
	}
	api := &github{ctx: g.ctx, repo: match[1], pushURL: url, client: &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var info struct {
		FullName   string `json:"full_name"`
		Private    bool
		Visibility string
	}
	res, err := getURL(api.ctx, api.client, "https://api.github.com/repos/"+api.repo)
	if err != nil {
		return nil, fmt.Errorf("cannot verify origin. Check the network and gh auth status.")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&info) != nil || !strings.EqualFold(info.FullName, api.repo) {
		return nil, fmt.Errorf("cannot verify origin. Check the repository URL and gh auth status.")
	}
	if info.Visibility == "internal" {
		return nil, fmt.Errorf("origin is internal. %s", remedy)
	}
	if !info.Private || info.Visibility != "" && info.Visibility != "private" {
		return nil, fmt.Errorf("origin is public. %s", remedy)
	}
	return api, nil
}

type workflowRun struct {
	ID                  int64
	WorkflowID          int64  `json:"workflow_id"`
	CheckSuiteID        int64  `json:"check_suite_id"`
	HeadSHA             string `json:"head_sha"`
	Event, Path, Status string
	HTMLURL             string `json:"html_url"`
}

type job struct {
	ID                 int64
	RunnerID           int64  `json:"runner_id"`
	RunnerName         string `json:"runner_name"`
	Labels             []string
	Status, Conclusion string
	StartedAt          time.Time `json:"started_at"`
	Steps              []jobStep
}

type jobStep struct {
	Name, Conclusion string
	Number           int
}

func (api *github) url(path string) string {
	return "https://api.github.com/repos/" + api.repo + "/" + path
}

func getURL(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (api *github) get(path string, target any) error {
	res, err := getURL(api.ctx, api.client, api.url(path))
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("cannot read %s: HTTP %d", path, res.StatusCode)
	}
	return json.NewDecoder(res.Body).Decode(target)
}

type runPage struct {
	Runs  []workflowRun `json:"workflow_runs"`
	Total int           `json:"total_count"`
}

func (api *github) runs() ([]workflowRun, error) {
	var page runPage
	err := api.get("actions/runs", &page)
	return page.Runs, err
}

func (api *github) jobs(id int64) ([]job, error) {
	var page struct{ Jobs []job }
	err := api.get(fmt.Sprintf("actions/runs/%d/jobs", id), &page)
	return page.Jobs, err
}

type annotation struct {
	Level   string `json:"annotation_level"`
	Message string
}

func (api *github) annotations(id int64) ([]annotation, error) {
	var all []annotation
	for page := 1; ; page++ {
		var notes []annotation
		path := fmt.Sprintf("check-runs/%d/annotations?per_page=100&page=%d", id, page)
		if err := api.get(path, &notes); err != nil {
			return nil, err
		}
		all = append(all, notes...)
		if len(notes) < 100 {
			return all, nil
		}
	}
}

// Only log downloads redirect, to a signed storage URL. Keep it out of
// diagnostics and leave the redirect policy for repository checks intact.
func (api *github) stepLog(jobID int64, number int, clock clock) (io.ReadCloser, error) {
	client := *api.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		return nil
	}
	path := fmt.Sprintf("actions/jobs/%d/steps/%d/logs", jobID, number)
	// Storage can still return 404 for a few seconds after the run ends.
	for attempt := 1; ; attempt++ {
		res, err := getURL(api.ctx, &client, api.url(path))
		if err != nil {
			return nil, fmt.Errorf("cannot download step log")
		}
		if res.StatusCode == http.StatusOK {
			return res.Body, nil
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound || attempt >= 15 {
			return nil, fmt.Errorf("cannot read step log: HTTP %d", res.StatusCode)
		}
		if err := clock.Wait(api.ctx, 2*time.Second); err != nil {
			return nil, err
		}
	}
}
