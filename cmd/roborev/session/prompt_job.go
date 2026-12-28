package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
)

// WaitForPromptJob waits for a prompt job to complete and displays the result.
// Unlike WaitForJob, this doesn't apply verdict-based exit codes since prompt
// jobs don't have PASS/FAIL verdicts.
func WaitForPromptJob(cmd *cobra.Command, ep daemonapi.DaemonEndpoint, jobID int64, quiet bool, pollInterval time.Duration) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := NewDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second))

	if pollInterval <= 0 {
		pollInterval = PromptPollInterval
	}

	if !quiet {
		cmd.Printf("Waiting for task to complete...")
	}

	job, err := PollJobStatus(ctx, cmd, ep, quiet, pollInterval, lifecycle.PollStartInterval, func() (*storage.ReviewJob, error) {
		job, err := api.GetJob(ctx, jobID)
		if err != nil {
			return nil, fmt.Errorf("failed to check job status: %w", err)
		}
		return job, nil
	})
	if err != nil {
		return err
	}

	switch job.Status {
	case storage.JobStatusDone:
		// Pass done message to ShowPromptResult - it prints after successful fetch
		return ShowPromptResult(cmd, ep.BaseURL(), jobID, quiet, " done!\n\n")
	case storage.JobStatusFailed:
		if !quiet {
			cmd.Printf(" failed!\n")
		}
		return fmt.Errorf("prompt failed: %s", job.Error)
	case storage.JobStatusCanceled:
		if !quiet {
			cmd.Printf(" canceled!\n")
		}
		return fmt.Errorf("prompt was canceled")
	default: // storage.JobStatusSkipped
		if !quiet {
			cmd.Printf("\n\nSkipped: %s\n", job.SkipReason)
		}
		return nil
	}
}

// ShowPromptResult fetches and displays the result of a prompt job.
// Unlike ShowReview, this doesn't apply verdict-based exit codes.
// The doneMsg parameter is printed before the result on success (used for "done!" message).
func ShowPromptResult(cmd *cobra.Command, addr string, jobID int64, quiet bool, doneMsg string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := NewDaemonReviewAPI(addr, lifecycle.GetDaemonHTTPClientForURL(addr, 5*time.Second))
	review, err := api.GetReview(ctx, jobID, "result")
	if errors.Is(err, ErrReviewNotFound) {
		return fmt.Errorf("no result found for job %d", jobID)
	}
	if err != nil {
		return err
	}

	// Only print after successful fetch to avoid "done!" followed by error
	if !quiet {
		if doneMsg != "" {
			cmd.Print(doneMsg)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Result (by %s)\n", review.Agent)
		fmt.Fprintln(cmd.OutOrStdout(), strings.Repeat("-", 60))
		fmt.Fprintln(cmd.OutOrStdout(), streamfmt.SanitizeBlock(review.Output))
	}

	// Prompt jobs always exit 0 on success (no verdict-based exit codes)
	return nil
}

// PromptPollInterval is the initial poll interval for waiting on prompt jobs.
// Can be overridden in tests to speed them up.
var PromptPollInterval = 500 * time.Millisecond
