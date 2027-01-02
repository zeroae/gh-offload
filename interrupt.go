package main

import (
	"context"
	"fmt"
	"net/http"
)

func (f *follower) cancel(id, sha string) int {
	// Ctrl-C can arrive before GitHub lists the push. Keep looking for the
	// same commit, event and workflow with a fresh request context.
	if !f.completed {
		fmt.Fprintf(f.stderr, "cancelling %s …\n", id)
	}
	if f.runID == 0 {
		f.api.ctx = context.WithoutCancel(f.api.ctx)
		if _, err := f.findRun(sha); err != nil {
			fmt.Fprintf(f.stderr, "offload %s: could not request cancellation, %v\n", id, err)
			return 130
		}
	}
	if f.completed {
		fmt.Fprintf(f.stderr, "offload %s: interrupted, run already completed (130)\n", id)
		return 130
	}
	if err := f.api.cancel(f.runID); err != nil {
		fmt.Fprintf(f.stderr, "offload %s: %v\n", id, err)
	} else {
		fmt.Fprintf(f.stderr, "offload %s: GitHub accepted the cancellation request\n", id)
	}
	return 130
}

func (api *github) cancel(runID int64) error {
	path := fmt.Sprintf("actions/runs/%d/cancel", runID)
	res, err := api.client.Post(api.url(path), "application/json", nil)
	if err != nil {
		return fmt.Errorf("could not confirm the cancellation request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("GitHub rejected the cancellation request (HTTP %d)", res.StatusCode)
	}
	return nil
}
