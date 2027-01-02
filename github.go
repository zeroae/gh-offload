package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errGHAuth = errors.New("cannot get GitHub credentials. Check gh auth status")
var errNetwork = errors.New("network error")

type githubStatus struct {
	code        int
	rateLimited bool
}

func (s githubStatus) Error() string { return fmt.Sprintf("HTTP %d", s.code) }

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
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return nil, errGHAuth
	}
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return http.DefaultTransport.RoundTrip(req)
}

type github struct {
	ctx        context.Context
	clock      clock
	deadline   time.Time
	waitOnly   bool // Apply the deadline to retry waits, not the request itself.
	onDeadline func()
	schedule   *requestSchedule // Shared across discovery, history and polling.
	client     *http.Client
	repo       string
	pushURL    string
}

const repoPath = `([a-z0-9-]+/[a-z0-9_.-]+?)(?:\.git)?/?$`
const sshOrigin = `git@github\.com:|ssh://git@github\.com/`

var originPattern = regexp.MustCompile(`(?i)^(?:https://github\.com/|` + sshOrigin + `)` + repoPath)

// Only Git's expansion can contain HTTPS userinfo or the alternate SSH
// endpoint. Neither belongs in the URL we supply on the command line.
var effectiveOrigin = regexp.MustCompile(`(?i)^(?:https://(?:[a-z0-9._~!$&'()*+,;=:%-]+@)?github\.com/|ssh://git@ssh\.github\.com:443/|` + sshOrigin + `)` + repoPath)

// Ask Git to apply both insteadOf and pushInsteadOf, including the
// command-only remote used for URL pushes. Never feed the expanded URL
// back to Git, which could rewrite it a second time.
func (g gitRepo) checkPushURL(url string) (ssh bool, err error) {
	const problem = "origin has a different push URL. Check Git URL rewrites and set origin to the same private zeroae repository on github.com."
	verified := originPattern.FindStringSubmatch(url)
	actual, err := g.git("remote", "get-url", "--push", "--all", "origin")
	if err != nil || verified == nil || strings.ContainsAny(actual, "\n\r") {
		return false, fmt.Errorf(problem)
	}
	// Older Git versions omit command-only remotes from get-url.
	list, err := g.git("-c", pushRemote(url), "remote", "-v")
	if err != nil || strings.Count(list, url+"\t"+actual+" (push)") != 1 || strings.Count(list, url+"\t") != 2 {
		return false, fmt.Errorf(problem)
	}
	if m := effectiveOrigin.FindStringSubmatch(actual); m != nil && strings.EqualFold(m[1], verified[1]) {
		return !strings.HasPrefix(strings.ToLower(actual), "https://"), nil
	}
	// Allow a local bare mirror reached via insteadOf. A push-only
	// redirect or a different network destination cannot qualify.
	if filepath.IsAbs(actual) && !strings.HasPrefix(actual, "//") {
		fetch, err := g.git("remote", "get-url", "origin")
		if err == nil && fetch == actual {
			if bare, err := g.git("--git-dir="+actual, "rev-parse", "--is-bare-repository"); err == nil && bare == "true" {
				return false, nil
			}
		}
	}
	return false, fmt.Errorf(problem)
}

func destination(g gitRepo, transport http.RoundTripper, clock clock) (*github, error) {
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
	if _, err := g.checkPushURL(url); err != nil {
		return nil, err
	}
	api := &github{ctx: g.ctx, clock: clock, schedule: new(requestSchedule), repo: match[1], pushURL: url, client: &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var info struct {
		FullName   string `json:"full_name"`
		Private    bool
		Visibility string
	}
	if err := api.readJSON("", &info, 3*time.Second); err != nil || !strings.EqualFold(info.FullName, api.repo) {
		return nil, fmt.Errorf("cannot verify origin. Check the repository URL, network and gh auth status.")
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
	Name, Status, Conclusion string
	Number                   int
}

func (api *github) url(path string) string {
	return strings.TrimSuffix("https://api.github.com/repos/"+api.repo+"/"+path, "/")
}

func getURL(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if client.Timeout != 0 {
		return client.Do(req)
	}
	// Bound connection, redirects and headers, but let an active log
	// stream run until EOF or Ctrl-C.
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(30*time.Second, cancel)
	res, err := client.Do(req.WithContext(ctx))
	timer.Stop()
	if err != nil {
		cancel()
		return nil, err
	}
	res.Body = &logBody{res.Body, cancel}
	return res, nil
}

type logBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *logBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// After pushing, a brief outage should not lose the result of a long command.
const followRetryBudget = 5 * time.Minute

func (api *github) get(path string, target any) error {
	return api.readJSON(path, target, followRetryBudget)
}

func (api *github) readJSON(path string, target any, budget time.Duration) error {
	var data []byte
	_, err := api.read(api.client, path, budget, func(body io.Reader) error {
		var err error
		data, err = io.ReadAll(body)
		// A truncated response can end with ordinary EOF. Retry before
		// decoding into the caller's state.
		if err == nil && !json.Valid(data) {
			return errors.New("invalid JSON response")
		}
		return err
	})
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

// Discovery and history have hard deadlines. During polling, the
// deadline fires the warning once, then the rest of any Retry-After
// must elapse before another request.
func (api *github) wait(delay time.Duration) error {
	if !api.deadline.IsZero() {
		remaining := max(0, api.deadline.Sub(api.clock.Now()))
		if remaining <= delay {
			if err := api.clock.Wait(api.ctx, remaining); err != nil {
				return err
			}
			if api.onDeadline == nil {
				return context.DeadlineExceeded
			}
			api.deadline = time.Time{}
			api.onDeadline()
			delay -= remaining
		}
	}
	return api.clock.Wait(api.ctx, delay)
}

type requestSchedule struct {
	retryAt time.Time
	next    time.Time
}

// Allow a burst for discovery and history. A budget of 250 requests
// plus one every five seconds stays under 1,000 in any hour, including
// retries, with room for Ctrl-C to cancel immediately.
func (api *github) reserveRequest() error {
	const interval = 5 * time.Second
	const burst = 250
	if delay := api.schedule.next.Add(-(burst - 1) * interval).Sub(api.clock.Now()); delay > 0 {
		if err := api.wait(delay); err != nil {
			return err
		}
	}
	if now := api.clock.Now(); now.After(api.schedule.next) {
		api.schedule.next = now
	}
	api.schedule.next = api.schedule.next.Add(interval)
	return nil
}

// Only buffered reads can retry a broken response body. With no consume
// function the caller streams the log directly and owns the response.
func (api *github) read(client *http.Client, path string, budget time.Duration, consume func(io.Reader) error) (io.ReadCloser, error) {
	log := strings.HasSuffix(path, "/logs")
	label := path
	if log {
		label = "step log"
	}
	until := api.clock.Now().Add(budget)
	// An advisory history check can run out of time before GitHub's
	// rate limit resets. The next poll must honor the remaining wait.
	if api.schedule.retryAt.After(until) {
		return nil, fmt.Errorf("cannot read %s: rate limit exceeds retry budget", label)
	}
	if remaining := api.schedule.retryAt.Sub(api.clock.Now()); remaining > 0 {
		if err := api.wait(remaining); err != nil {
			return nil, err
		}
	}
	backoff, missing := time.Second, 0
	var lastFailure error
	// A hard deadline can expire during a read, in a retry wait, or
	// just after the timer wakes. Keep the cause of the retry in all three.
	deadlineError := func(err error) error {
		if err == context.DeadlineExceeded && lastFailure != nil && api.ctx.Err() == nil {
			return lastFailure
		}
		return err
	}
	for attempt := 1; ; attempt++ {
		if err := api.reserveRequest(); err != nil {
			return nil, deadlineError(err)
		}
		bounded := *client
		if !api.deadline.IsZero() && !api.waitOnly {
			remaining := api.deadline.Sub(api.clock.Now())
			if remaining > 0 {
				bounded.Timeout = min(remaining, bounded.Timeout)
			} else if err := api.wait(0); err != nil {
				return nil, deadlineError(err)
			}
		}
		res, err := getURL(api.ctx, &bounded, api.url(path))
		delay := backoff
		retry := true
		if err == nil {
			if res.StatusCode == http.StatusOK {
				if consume == nil {
					return res.Body, nil
				}
				err = consume(res.Body)
				if err == nil {
					res.Body.Close()
					return nil, nil
				}
			} else {
				status := res.StatusCode
				failure := githubStatus{code: status}
				switch {
				case log && status == http.StatusNotFound:
					// Storage may lag completion for a few seconds.
					missing++
					delay, retry = 2*time.Second, missing < 15
				case status == 429 || status == 403 && (res.Header.Get("Retry-After") != "" || res.Header.Get("X-RateLimit-Remaining") == "0"):
					failure.rateLimited = true
					if seconds, _ := strconv.ParseInt(res.Header.Get("Retry-After"), 10, 32); seconds > 0 {
						delay = max(delay, time.Duration(seconds)*time.Second)
					}
					if reset, _ := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); reset > 0 &&
						(res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") == "") {
						delay = max(delay, time.Unix(reset, 0).Sub(api.clock.Now()))
					}
					api.schedule.retryAt = api.clock.Now().Add(delay)
				case status < 500:
					retry = false
				}
				err = failure
			}
			res.Body.Close()
		}
		// A hard deadline can shorten the final request, including the
		// response body. Its expiry says nothing about network health.
		if bounded.Timeout < client.Timeout && api.onDeadline == nil &&
			errors.Is(err, context.DeadlineExceeded) && !api.clock.Now().Before(api.deadline) && api.ctx.Err() == nil {
			return nil, deadlineError(context.DeadlineExceeded)
		}
		if errors.Is(err, errGHAuth) {
			err = errGHAuth
			retry = path != "" // Fail fast only on the initial repository check.
		} else if res == nil || errors.Is(err, context.DeadlineExceeded) {
			err = errNetwork
		}
		if res == nil || res.StatusCode != http.StatusNotFound {
			backoff = min(2*backoff, 30*time.Second)
		}
		// A finished window has a second source at command completion.
		// Bound its attempts even if failures alternate between kinds.
		const windowAttempts = 6
		exhausted := log && consume != nil && attempt >= windowAttempts
		if !retry || exhausted || api.clock.Now().Add(delay).After(until) {
			return nil, fmt.Errorf("cannot read %s: %w", label, err)
		}
		lastFailure = err
		if waitErr := api.wait(delay); waitErr != nil {
			return nil, deadlineError(waitErr)
		}
	}
}

type runPage struct {
	Runs  []workflowRun `json:"workflow_runs"`
	Total int           `json:"total_count"`
}

var errListDeadline = errors.New("time ran out listing GitHub runs. Check GitHub status and try again")

func (api *github) runs(number int) (runPage, error) {
	var page runPage
	err := api.get(fmt.Sprintf("actions/runs?per_page=100&page=%d", number), &page)
	if err == nil && page.Runs != nil {
		return page, nil
	}
	// Only expose known causes. Read and decode errors may contain
	// request paths or details from the response.
	var status githubStatus
	switch {
	case err == context.DeadlineExceeded:
		return runPage{}, errListDeadline
	case errors.Is(err, errGHAuth):
		return runPage{}, errGHAuth
	case errors.Is(err, errNetwork):
		return runPage{}, errors.New("cannot list GitHub runs. Check the network connection and try again")
	case errors.As(err, &status):
		if status.rateLimited {
			return runPage{}, fmt.Errorf("GitHub API rate limit reached (%s). Wait for the limit to reset", status)
		}
		if status.code == 401 || status.code == 403 {
			return runPage{}, fmt.Errorf("GitHub denied access to workflow runs (%s). Check gh auth status and Actions read permissions", status)
		}
		return runPage{}, fmt.Errorf("cannot list GitHub runs (%s). Check GitHub status and try again", status)
	default:
		return runPage{}, errors.New("cannot read GitHub's run list. Check the network connection and GitHub status")
	}
}

func (api *github) jobs(id int64) ([]job, error) {
	var page struct{ Jobs []job }
	err := api.get(fmt.Sprintf("actions/runs/%d/jobs", id), &page)
	for _, job := range page.Jobs {
		slices.SortFunc(job.Steps, func(a, b jobStep) int { return cmp.Compare(a.Number, b.Number) })
	}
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
func (api *github) stepLog(jobID int64, number int, consume func(io.Reader) error) (io.ReadCloser, error) {
	client := *api.client
	client.Timeout = 0
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		return nil
	}
	path := fmt.Sprintf("actions/jobs/%d/steps/%d/logs", jobID, number)
	return api.read(&client, path, followRetryBudget, consume)
}
