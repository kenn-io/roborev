// ABOUTME: Shared helper functions for job polling and completion
// ABOUTME: Consolidates duplicate polling logic from compact, analyze, fix, and run commands
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
)

// waitForJobCompletion polls a job until it completes, streaming output if provided.
// This consolidates polling logic used across compact, analyze, fix, and run commands.
func waitForJobCompletion(ctx context.Context, serverAddr string, jobID int64, output io.Writer) (*storage.Review, error) {
	api := newDaemonReviewAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 30*time.Second))
	pollInterval := lifecycle.PollStartInterval
	maxInterval := lifecycle.PollMaxInterval
	lastOutputLen := 0
	lastStatus := ""
	waitDots := 0

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}

		job, err := api.getJob(ctx, jobID)
		if err != nil {
			if _, ok := errors.AsType[*lifecycle.DaemonEndpointSelectionError](err); ok {
				if errors.Is(err, lifecycle.ErrDaemonNotRunning) {
					api = newDaemonReviewAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 30*time.Second))
					continue
				}
				return nil, err
			}
			if errors.Is(err, lifecycle.ErrJobNotFound) || daemon.IsDaemonAccessError(err) {
				return nil, err
			}
			continue
		}

		// Show status progress indicator while waiting
		if output != nil && lastStatus != string(job.Status) {
			lastStatus = string(job.Status)
			switch job.Status {
			case storage.JobStatusQueued:
				fmt.Fprint(output, "Waiting for agent to start")
			case storage.JobStatusRunning:
				fmt.Fprint(output, "\nAgent processing")
			}
			waitDots = 0
		}

		// Show dots while waiting (before any output appears)
		if output != nil && job.Status == storage.JobStatusQueued {
			waitDots++
			if waitDots%2 == 0 { // Show dot every 2 seconds
				fmt.Fprint(output, ".")
			}
		}

		if output != nil && job.Status == storage.JobStatusRunning && lastOutputLen == 0 {
			waitDots++
			if waitDots%2 == 0 {
				fmt.Fprint(output, ".")
			}
		}

		// Stream partial output while running
		if output != nil && job.Status == storage.JobStatusRunning {
			review, err := api.getReview(ctx, jobID, "review")
			if daemon.IsDaemonAccessError(err) {
				return nil, err
			}
			if err == nil && len(review.Output) > lastOutputLen {
				// First output - add newline after waiting dots
				if lastOutputLen == 0 && waitDots > 0 {
					fmt.Fprintln(output)
				}
				fmt.Fprint(output, streamfmt.SanitizeBlock(review.Output[lastOutputLen:]))
				lastOutputLen = len(review.Output)
			}
		}

		switch job.Status {
		case storage.JobStatusDone:
			review, err := api.getReview(ctx, jobID, "review")
			if err != nil {
				return nil, err
			}

			// Print any remaining output
			if output != nil && len(review.Output) > lastOutputLen {
				fmt.Fprint(output, streamfmt.SanitizeBlock(review.Output[lastOutputLen:]))
			}

			return review, nil

		case storage.JobStatusFailed:
			return nil, fmt.Errorf("job failed: %s", job.Error)

		case storage.JobStatusCanceled:
			return nil, fmt.Errorf("job was canceled")
		}

		// Exponential backoff
		if pollInterval < maxInterval {
			pollInterval = min(pollInterval*3/2, maxInterval)
		}
	}
}
