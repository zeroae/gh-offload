package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// The CLI owns the credential. Scripted transports never need a token.
type ghTransport struct{}

func (ghTransport) RoundTrip(r *http.Request) (*http.Response, error) {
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
	client  *http.Client
	repo    string
	pushURL string
}

var originPattern = regexp.MustCompile(`(?i)^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([a-z0-9-]+/[a-z0-9_.-]+?)(?:\.git)?/?$`)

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
	api := &github{repo: match[1], pushURL: url, client: &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var info struct {
		FullName   string `json:"full_name"`
		Private    bool
		Visibility string
	}
	res, err := api.client.Get("https://api.github.com/repos/" + api.repo)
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
