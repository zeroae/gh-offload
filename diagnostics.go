package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Without a job ID, look for the workflow error on its check suite.
// Missing check permissions must not obscure the rejection.
func (api *github) rejectedWorkflow(suite int64) error {
	const reason = "GitHub rejected the workflow before creating any jobs"
	var checks struct {
		Runs []struct {
			ID     int64
			Output struct {
				Annotations          int `json:"annotations_count"`
				Summary, Text, Title string
			}
		} `json:"check_runs"`
	}
	if suite == 0 || api.get(fmt.Sprintf("check-suites/%d/check-runs", suite), &checks) != nil {
		return errors.New(reason)
	}
	for _, check := range checks.Runs {
		message := check.Output.Summary
		if check.Output.Annotations > 0 {
			if notes, err := api.annotations(check.ID); err == nil && len(notes) > 0 {
				message = notes[0].Message
			}
		}
		for _, detail := range []string{message, check.Output.Text, check.Output.Title} {
			if line := strings.Join(strings.Fields(detail), " "); line != "" {
				return fmt.Errorf("%s: %s", reason, line)
			}
		}
	}
	return errors.New(reason)
}

const setupPossible = "Check that this repo is set up for the runners."

// The queued Piece already carries our labels. Check up to 30 other
// runs, plus earlier Offloads even if they predate those runs.
func (api github) setupHint(current workflowRun, deadline time.Time) string {
	api.deadline = deadline
	const likely = "This repo likely isn't set up for the runners"
	const previous = "An earlier Offload got a machine."
	const unknown = "Could not check all runner history."
	var recent runPage
	if api.get("actions/runs?per_page=31", &recent) != nil || len(recent.Runs) == 0 || len(recent.Runs) < min(31, recent.Total) {
		return setupPossible + " " + unknown
	}
	seen := map[int64]bool{current.ID: true}
	for _, run := range recent.Runs {
		if seen[run.ID] || len(seen) == 31 {
			continue
		}
		jobs, err := api.historyJobs(run.ID)
		if err != nil {
			return setupPossible + " " + unknown
		}
		seen[run.ID] = true
		path, _, _ := strings.Cut(run.Path, "@")
		for _, j := range jobs {
			if path == workflowPath && j.gotMachine() {
				return setupPossible + " " + previous
			}
			for _, label := range j.Labels {
				if runnerLabel(label) {
					return fmt.Sprintf("%s Found runner labels in %s.", setupPossible, recentRuns(len(seen)-1))
				}
			}
		}
	}
	if len(seen) < len(recent.Runs) {
		return setupPossible + " " + unknown
	}
	if recent.Total > len(seen) {
		ran, err := api.earlierOffloadRan(current.WorkflowID, seen)
		if err != nil {
			return setupPossible + " " + unknown
		}
		if ran {
			return setupPossible + " " + previous
		}
	}
	if len(seen) == 1 {
		return likely + " (no other runs to check)."
	}
	return fmt.Sprintf("%s (no earlier Offload got a machine and no runner labels in %s).", likely, recentRuns(len(seen)-1))
}

func recentRuns(count int) string {
	if count == 1 {
		return "1 other run"
	}
	return fmt.Sprintf("the newest %d other runs", count)
}

func (api *github) earlierOffloadRan(workflow int64, seen map[int64]bool) (bool, error) {
	listed := map[int64]bool{}
	for page := 1; ; page++ {
		var history runPage
		if err := api.get(fmt.Sprintf("actions/workflows/%d/runs?per_page=100&page=%d", workflow, page), &history); err != nil {
			return false, err
		}
		if len(history.Runs) == 0 {
			return false, errors.New("incomplete workflow history")
		}
		for _, run := range history.Runs {
			if listed[run.ID] {
				return false, errors.New("duplicate workflow history")
			}
			listed[run.ID] = true
			if seen[run.ID] {
				continue
			}
			jobs, err := api.historyJobs(run.ID)
			if err != nil {
				return false, err
			}
			for _, j := range jobs {
				if j.gotMachine() {
					return true, nil
				}
			}
		}
		if len(listed) == history.Total {
			return false, nil
		}
		if len(history.Runs) < 100 || len(listed) >= 1000 {
			return false, errors.New("incomplete workflow history")
		}
	}
}

func (j job) gotMachine() bool {
	// Even an expired job can carry a started_at timestamp.
	return j.RunnerID != 0 || j.RunnerName != "" || j.Status == "in_progress" ||
		j.Status == "completed" && (len(j.Steps) > 0 || j.Conclusion == "success")
}

func runnerLabel(label string) bool {
	label = strings.ToLower(label)
	switch label {
	case "ci-spot", "ci-ondemand", "ci-fargate", "ci-fargate-spot":
		return true
	}
	return strings.HasPrefix(label, "ci-job-")
}

// Older attempts may have got a machine even if the latest one didn't.
func (api *github) historyJobs(id int64) ([]job, error) {
	var jobs []job
	for page := 1; ; page++ {
		var result struct {
			Total int `json:"total_count"`
			Jobs  []job
		}
		path := fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100&page=%d", id, page)
		if err := api.get(path, &result); err != nil {
			return nil, err
		}
		if result.Jobs == nil {
			return nil, errors.New("missing job history")
		}
		jobs = append(jobs, result.Jobs...)
		if len(jobs) >= result.Total {
			return jobs, nil
		}
		if len(result.Jobs) == 0 {
			return nil, errors.New("incomplete job history")
		}
	}
}
