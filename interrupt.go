package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

func (f *follower) cancel(id, sha string) string {
	// Ctrl-C can arrive before GitHub lists the push. Keep looking for the
	// same commit, event and workflow with a fresh request context.
	if !f.completed {
		fmt.Fprintf(f.stderr, "cancelling %s …\n", id)
	}
	if f.runID == 0 {
		f.api.ctx = context.WithoutCancel(f.api.ctx)
		if _, err := f.findRun(sha); err != nil {
			return fmt.Sprintf("could not request cancellation, %v", err)
		}
	}
	if f.completed {
		return "interrupted, run already completed (130)"
	}
	if err := f.api.cancel(f.runID); err != nil {
		return err.Error()
	}
	return "GitHub accepted the cancellation request"
}

func (api *github) cancel(runID int64) error {
	path := fmt.Sprintf("actions/runs/%d/cancel", runID)
	res, err := api.client.Post(api.url(path), "application/json", nil)
	if err != nil {
		return errors.New("could not confirm the cancellation request")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("GitHub rejected the cancellation request (HTTP %d)", res.StatusCode)
	}
	return nil
}
