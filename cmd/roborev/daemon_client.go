package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

// waitForJob polls until a job completes and displays the review
// Uses the provided serverAddr to ensure we poll the same daemon that received the job.
func waitForJob(cmd *cobra.Command, ep daemon.DaemonEndpoint, jobID int64, quiet, all bool) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := newDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second))

	if !quiet {
		cmd.Printf("Waiting for review to complete...")
	}

	// Poll with exponential backoff
	pollInterval := pollStartInterval
	maxInterval := pollMaxInterval
	unknownStatusCount := 0
	const maxUnknownRetries = 10 // Give up after 10 consecutive unknown statuses

	for {
		job, err := daemon.RetryWaitPoll(ctx, jobID, func() (*storage.ReviewJob, error) { return api.getJob(ctx, jobID) })
		if err != nil {
			if _, unreachable := errors.AsType[*daemon.DaemonUnreachableError](err); unreachable || ctx.Err() != nil {
				return err
			}
			return fmt.Errorf("failed to check job status: %w", err)
		}

		switch job.Status {
		case storage.JobStatusDone:
			if !quiet {
				cmd.Printf(" done!\n\n")
			}
			// Fetch and display the review
			return showReview(cmd, ep, jobID, quiet, all)

		case storage.JobStatusFailed:
			if !quiet {
				cmd.Printf(" failed!\n")
			}
			return fmt.Errorf("review failed: %s", job.Error)

		case storage.JobStatusCanceled:
			if !quiet {
				cmd.Printf(" canceled!\n")
			}
			return fmt.Errorf("review was canceled")

		case storage.JobStatusSkipped:
			// No agent ran, so there is no verdict to report or fail on.
			if !quiet {
				cmd.Printf("\n\nSkipped: %s\n", job.SkipReason)
			}
			return nil

		case storage.JobStatusQueued, storage.JobStatusRunning:
			// Still in progress, continue polling
			unknownStatusCount = 0 // Reset counter on known status
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pollInterval):
			}
			if pollInterval < maxInterval {
				pollInterval = min(
					// 1.5x backoff
					pollInterval*3/2, maxInterval)
			}

		default:
			// Unknown status - treat as transient for forward-compatibility
			// (daemon may add new statuses in the future)
			unknownStatusCount++
			if unknownStatusCount >= maxUnknownRetries {
				return fmt.Errorf("received unknown status %q %d times, giving up (daemon may be newer than CLI)", job.Status, unknownStatusCount)
			}
			if !quiet {
				cmd.Printf("\n(unknown status %q, continuing to poll...)", job.Status)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pollInterval):
			}
			if pollInterval < maxInterval {
				pollInterval = min(pollInterval*3/2, maxInterval)
			}
		}
	}
}

// showReview fetches and displays a review by job ID.
// When quiet is true, suppresses output but still returns exit code based on verdict.
// On a FAIL verdict returns a bare *exitError (no cmd mutation) so the function
// is safe to call from concurrent goroutines; the top-level caller is responsible
// for silencing cobra after all concurrent waits complete.
func showReview(cmd *cobra.Command, ep daemon.DaemonEndpoint, jobID int64, quiet, all bool) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := newDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second))
	review, err := daemon.RetryWaitPoll(ctx, jobID, func() (*storage.Review, error) { return api.getReview(ctx, jobID, "review") })
	if errors.Is(err, errReviewNotFound) {
		return fmt.Errorf("no review found for job %d", jobID)
	}
	if err != nil {
		return daemon.ReviewFetchError(err)
	}

	if !quiet {
		cmd.Printf("Review (by %s)\n", review.Agent)
		cmd.Println(strings.Repeat("-", 60))
		cmd.Println(reviewText(review, all, ep))
		if review.Job != nil && review.Job.IsReadableReview() {
			reportCLIActionOutput(cmd.OutOrStderr(), telemetry.EventReviewViewed)
		}
	}

	// Return exit code based on verdict
	verdict := review.Verdict()
	if verdict == "F" {
		return &exitError{code: 1}
	}

	return nil
}

// findJobForCommit finds the newest job that reviews the given commit SHA in
// the specified repo.
func findJobForCommit(ctx context.Context, repoPath, sha string) (*storage.ReviewJob, error) {
	return findJobForCommitMatching(ctx, repoPath, sha, reviewsCommit)
}

// findJobForCommitMatching finds the newest job for the given commit SHA in
// the specified repo that satisfies match.
func findJobForCommitMatching(ctx context.Context, repoPath, sha string, match func(storage.ReviewJob) bool) (*storage.ReviewJob, error) {
	ep := getDaemonEndpoint()
	addr := ep.BaseURL()
	client := ep.HTTPClient(5 * time.Second)

	// Normalize repo path to handle symlinks/relative paths consistently
	normalizedRepo := repoPath
	if resolved, err := pathresolve.EvalSymlinks(repoPath); err == nil {
		normalizedRepo = resolved
	}
	if abs, err := filepath.Abs(normalizedRepo); err == nil {
		normalizedRepo = abs
	}

	// Query by git_ref and repo to avoid matching jobs from different repos.
	// Fetch every match: newer fix and task jobs can share the ref.
	resp, err := newDaemonAPI(addr, client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{
		OmitStats:     new(generated.ListJobsQueryOmitStatsTrue),
		GitRef:        &sha,
		Repo:          []string{normalizedRepo},
		SharedHistory: new(true),
		Limit:         new(int64(0)),
	}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query for %s: server returned %s", sha, resp.Status)
	}

	var result struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("query for %s: decode error: %w", sha, err)
	}

	for i := range result.Jobs {
		if match(result.Jobs[i]) {
			return &result.Jobs[i], nil
		}
	}

	// Fallback: if repo filter yielded no results, try git_ref only
	// This handles cases where daemon stores paths differently
	// Fetch jobs and filter client-side to avoid cross-repo mismatch
	// Use high limit since we're filtering client-side; in practice same SHA
	// across many repos is rare
	fallbackResp, err := newDaemonAPI(addr, client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), GitRef: &sha, Limit: new(int64(100))}})
	if err != nil {
		return nil, fmt.Errorf("fallback query for %s: %w", sha, err)
	}
	defer fallbackResp.Body.Close()

	if fallbackResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fallback query for %s: server returned %s", sha, fallbackResp.Status)
	}

	var fallbackResult struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	if err := json.UnmarshalRead(fallbackResp.Body, &fallbackResult); err != nil {
		return nil, fmt.Errorf("fallback query for %s: decode error: %w", sha, err)
	}

	// Filter client-side: find a job whose repo path matches when normalized
	for i := range fallbackResult.Jobs {
		job := &fallbackResult.Jobs[i]
		if !match(*job) {
			continue
		}
		jobRepo := job.RepoPath
		// Skip empty or relative paths to avoid false matches from cwd resolution
		if jobRepo == "" || !filepath.IsAbs(jobRepo) {
			continue
		}
		if resolved, err := pathresolve.EvalSymlinks(jobRepo); err == nil {
			jobRepo = resolved
		}
		if jobRepo == normalizedRepo {
			return job, nil
		}
	}

	return nil, nil
}

// reviewsCommit reports whether a job reviews the commit named by its git_ref.
// Fix and task jobs, including rebuttals, copy the reviewed commit's ref but
// produce no review of that commit.
func reviewsCommit(job storage.ReviewJob) bool {
	return job.JobType != storage.JobTypeFix && job.JobType != storage.JobTypeTask
}

// waitForReview waits for a review to complete and returns it
func waitForReview(ctx context.Context, jobID int64) (*storage.Review, error) {
	return waitForReviewWithInterval(ctx, jobID, pollStartInterval)
}

func waitForReviewWithInterval(ctx context.Context, jobID int64, pollInterval time.Duration) (*storage.Review, error) {
	client, err := daemon.NewHTTPClientFromRuntime(ctx)
	if err != nil {
		return nil, err
	}
	client.SetPollInterval(pollInterval)
	return client.WaitForReview(ctx, jobID)
}

// enqueueReview enqueues a review job and returns the job ID
func enqueueReview(ctx context.Context, repoPath, gitRef, agentName string) (int64, error) {
	ep := getDaemonEndpoint()

	reqBody, _ := json.Marshal(daemon.EnqueueRequest{
		RepoPath: repoPath,
		GitRef:   gitRef,
		Agent:    agentName,
	})

	resp, err := ep.APIClient(10*time.Second).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("enqueue failed: %s", body)
	}

	var job storage.ReviewJob
	if err := json.UnmarshalRead(resp.Body, &job); err != nil {
		return 0, err
	}

	return job.ID, nil
}

// getCommentsForJob fetches comments for a job
func getCommentsForJob(jobID int64) ([]storage.Response, error) {
	ep := getDaemonEndpoint()
	addr := ep.BaseURL()
	client := ep.HTTPClient(5 * time.Second)

	resp, err := newDaemonAPI(addr, client).ListCommentsRaw(context.Background(), &generated.ListCommentsRequestOptions{Query: &generated.ListCommentsQuery{JobID: &jobID}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch comments: %s", resp.Status)
	}

	var result struct {
		Responses []storage.Response `json:"responses"`
	}
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, err
	}

	return result.Responses, nil
}

func daemonRequestError(action string, err error) error {
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Detail != nil {
		return fmt.Errorf("%s: %s", action, *problem.Detail)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func reviewText(review *storage.Review, all bool, ep daemon.DaemonEndpoint) string {
	if all || fromSkill {
		return review.Output
	}
	output, folded := review.FoldedOutput()
	if folded {
		output = strings.TrimSuffix(output, "\n") + fmt.Sprintf(".\nTo list them:\n  %s job show --job %d --all", followupCommand(ep), review.JobID)
	}
	return output
}

// followupCommand is the roborev invocation for a suggested next command. It
// keeps an explicit --server selection, including a remote URL's path.
func followupCommand(ep daemon.DaemonEndpoint) string {
	if serverAddr == "" {
		return "roborev"
	}
	addr := ep.ConfigAddr()
	if ep.IsRemote() {
		addr = ep.BaseURL()
	}
	return "roborev --server " + daemon.ShellEscape(addr)
}
