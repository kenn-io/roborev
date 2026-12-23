// ABOUTME: Shared helper functions for job polling and completion
// ABOUTME: Consolidates duplicate polling logic from compact, analyze, fix, and run commands
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

type queuePauseNotice struct {
	nextCheck time.Time
	reported  bool
	result    chan bool
	cancel    context.CancelFunc
	output    io.Writer
	ep        daemon.DaemonEndpoint
}

func (n *queuePauseNotice) stop() {
	if n.cancel != nil {
		n.cancel()
		n.cancel = nil
		n.result = nil
	}
}

func (n *queuePauseNotice) check(ctx context.Context, ep daemon.DaemonEndpoint, output io.Writer) {
	if n.reported || n.result != nil || time.Now().Before(n.nextCheck) {
		return
	}
	// Full daemon status is more expensive than polling one job.
	n.nextCheck = time.Now().Add(5 * time.Second)
	ctx, n.cancel = context.WithCancel(ctx)
	result := make(chan bool, 1)
	n.result, n.output, n.ep = result, output, ep
	go func() {
		status, err := fetchDaemonStatus(ctx, ep)
		result <- err == nil && status.QueuePaused
	}()
}

// Handle the optional notice during the normal delay without moving the next poll.
func (n *queuePauseNotice) wait(ctx context.Context, interval time.Duration) error {
	next := time.After(interval)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-next:
			return nil
		case paused := <-n.result:
			n.stop()
			if paused {
				fmt.Fprintf(n.output, "\nThe queue is paused. To resume it, run: %s daemon resume\n", followupCommand(n.ep))
				n.reported = true
			}
		}
	}
}

// waitForJobCompletion polls a job until it completes, streaming output if provided.
// This consolidates polling logic used across compact, analyze, fix, and run commands.
func waitForJobCompletion(ctx context.Context, serverAddr string, jobID int64, output io.Writer) (*storage.Review, error) {
	api := newDaemonReviewAPI(serverAddr, getDaemonHTTPClientForURL(serverAddr, 30*time.Second))
	pollInterval := pollStartInterval
	maxInterval := pollMaxInterval
	lastOutputLen := 0
	lastStatus := ""
	waitDots := 0
	var pause queuePauseNotice
	defer pause.stop()

	for {
		if err := pause.wait(ctx, pollInterval); err != nil {
			return nil, err
		}

		job, err := api.getJob(ctx, jobID)
		if err != nil {
			if _, ok := errors.AsType[*daemonEndpointSelectionError](err); ok {
				if errors.Is(err, ErrDaemonNotRunning) {
					api = newDaemonReviewAPI(serverAddr, getDaemonHTTPClientForURL(serverAddr, 30*time.Second))
					continue
				}
				return nil, err
			}
			if errors.Is(err, ErrJobNotFound) || daemon.IsDaemonAccessError(err) {
				return nil, err
			}
			continue
		}

		if job.Status != storage.JobStatusQueued {
			pause.stop()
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
			pause.check(ctx, getDaemonEndpoint(), output)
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
				fmt.Fprint(output, review.Output[lastOutputLen:])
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
				fmt.Fprint(output, review.Output[lastOutputLen:])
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

func outsideRepositoryError(command string) error {
	return withHint(invalidValue(fmt.Errorf("not in a git repository; use a job ID instead (e.g., roborev %s 42)", command)),
		fmt.Sprintf("change into a git repository, or use a job ID: roborev %s --job 42", command))
}
