package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/pkg/client/generated"
)

// WaitForJob polls until a job completes and displays the review
// Uses the provided ServerAddr to ensure we poll the same daemon that received the job.
func WaitForJob(cmd *cobra.Command, ep daemonapi.DaemonEndpoint, jobID int64, quiet, all bool) error {
	_, err := WaitForJobResult(cmd, ep, jobID, quiet, all)
	return err
}

// WaitForJobResult is WaitForJob for callers that also need the finished job.
func WaitForJobResult(cmd *cobra.Command, ep daemonapi.DaemonEndpoint, jobID int64, quiet, all bool) (*storage.ReviewJob, error) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := NewDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second))

	if !quiet {
		cmd.Printf("Waiting for review to complete...")
	}

	// Keep review waits responsive even after a long run.
	job, err := PollJobStatus(ctx, cmd, ep, quiet, lifecycle.PollStartInterval, lifecycle.PollStartInterval, func() (*storage.ReviewJob, error) {
		job, err := daemonapi.RetryWaitPoll(ctx, jobID, func() (*storage.ReviewJob, error) { return api.GetJob(ctx, jobID) })
		if err != nil {
			if _, unreachable := errors.AsType[*daemonapi.DaemonUnreachableError](err); unreachable || ctx.Err() != nil {
				return nil, err
			}
			return nil, fmt.Errorf("failed to check job status: %w", err)
		}
		return job, nil
	})
	if err != nil {
		return nil, err
	}

	if job.HasViewableOutput() {
		if !quiet {
			cmd.Printf(" done!\n\n")
		}
		return job, ShowReview(cmd, ep, jobID, quiet, all)
	}
	switch job.Status {
	case storage.JobStatusFailed:
		if !quiet {
			cmd.Printf(" failed!\n")
		}
		return job, fmt.Errorf("review failed: %s", job.Error)
	case storage.JobStatusCanceled:
		if !quiet {
			cmd.Printf(" canceled!\n")
		}
		return job, fmt.Errorf("review was canceled")
	default: // storage.JobStatusSkipped
		// No agent ran, so there is no verdict to report or fail on.
		if !quiet {
			cmd.Printf("\n\nSkipped: %s\n", job.SkipReason)
			if line := ReviewedRangeLine(job); line != "" {
				cmd.Println(line)
			}
		}
		return job, nil
	}
}

// PollJobStatus calls GetJob until the job reaches a terminal state,
// backing off 1.5x from interval up to maxInterval.
// Unknown statuses are polled through for forward compatibility (the daemon
// may be newer than the CLI), up to 10 in a row.
func PollJobStatus(
	ctx context.Context, cmd *cobra.Command, ep daemonapi.DaemonEndpoint, quiet bool,
	interval, maxInterval time.Duration,
	getJob func() (*storage.ReviewJob, error),
) (*storage.ReviewJob, error) {
	const maxUnknownRetries = 10
	unknownStatusCount := 0
	var pause QueuePauseNotice
	for {
		job, err := getJob()
		if err != nil {
			return nil, err
		}
		if job.HasViewableOutput() {
			return job, nil
		}
		switch job.Status {
		case storage.JobStatusFailed, storage.JobStatusCanceled, storage.JobStatusSkipped:
			return job, nil
		case storage.JobStatusQueued, storage.JobStatusRunning:
			unknownStatusCount = 0
			if job.Status == storage.JobStatusQueued && !quiet {
				pause.Check(ctx, ep, cmd.OutOrStderr())
			}
		default:
			unknownStatusCount++
			if unknownStatusCount >= maxUnknownRetries {
				return nil, fmt.Errorf("received unknown status %q %d times, giving up (daemon may be newer than CLI)", job.Status, unknownStatusCount)
			}
			if !quiet {
				cmd.Printf("\n(unknown status %q, continuing to poll...)", job.Status)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		if interval < maxInterval {
			interval = min(interval*3/2, maxInterval)
		}
	}
}

// ShowReview fetches and displays a review by job ID.
// When quiet is true, suppresses output but still returns exit code based on verdict.
// On a FAIL verdict returns a bare *ExitError (no cmd mutation) so the function
// is safe to call from concurrent goroutines; the top-level caller is responsible
// for silencing cobra after all concurrent waits complete.
func ShowReview(cmd *cobra.Command, ep daemonapi.DaemonEndpoint, jobID int64, quiet, all bool) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	api := NewDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second))
	review, err := daemonapi.RetryWaitPoll(ctx, jobID, func() (*storage.Review, error) { return api.GetReview(ctx, jobID, "review") })
	if errors.Is(err, ErrReviewNotFound) {
		return fmt.Errorf("no review found for job %d", jobID)
	}
	if err != nil {
		return daemonapi.ReviewFetchError(err)
	}

	if !quiet {
		fmt.Fprintf(cmd.OutOrStdout(), "Review (by %s)\n", review.Agent)
		if line := ReviewedRangeLine(review.Job); line != "" {
			fmt.Fprintln(cmd.OutOrStdout(), line)
		}
		fmt.Fprintln(cmd.OutOrStdout(), strings.Repeat("-", 60))
		fmt.Fprintln(cmd.OutOrStdout(), streamfmt.SanitizeBlock(ReviewText(review, all, ep)))
		if review.Job != nil && review.Job.IsReadableReview() {
			ReportActionOutput(cmd.OutOrStdout(), telemetry.EventReviewViewed)
		}
	}

	// Return exit code based on verdict
	verdict := review.Verdict()
	if verdict == "F" {
		return &cli.ExitError{Code: 1}
	}

	return nil
}

// FindJobForCommit finds the newest job that reviews the given commit SHA in
// the specified repo.
func FindJobForCommit(ctx context.Context, repoPath, sha string) (*storage.ReviewJob, error) {
	return FindJobForCommitMatching(ctx, repoPath, sha, reviewsCommit)
}

// FindJobForCommitMatching finds the newest job for the given commit SHA in
// the specified repo that satisfies match.
func FindJobForCommitMatching(ctx context.Context, repoPath, sha string, match func(storage.ReviewJob) bool) (*storage.ReviewJob, error) {
	ep := lifecycle.GetDaemonEndpoint()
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
	resp, err := NewDaemonAPI(addr, client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{
		OmitStats:     new(generated.ListJobsQueryOmitStatsTrue),
		GitRef:        &sha,
		Repo:          []string{normalizedRepo},
		SharedHistory: new(true),
		RangeFallback: new(true),
		Limit:         new(int64(0)),
	}})
	if err != nil {
		return nil, err
	}
	result, err := DecodeDaemonResponse[JobsResponse](resp, "query for "+sha)
	if err != nil {
		return nil, err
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
	fallbackResp, err := NewDaemonAPI(addr, client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), GitRef: &sha, HideClassifyJobs: new(generated.ListJobsQueryHideClassifyJobsTrue), Limit: new(int64(100))}})
	if err != nil {
		return nil, fmt.Errorf("fallback query for %s: %w", sha, err)
	}
	fallbackResult, err := DecodeDaemonResponse[JobsResponse](fallbackResp, "fallback query for "+sha)
	if err != nil {
		return nil, err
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
// produce no review of that commit. Automatic design reviews don't count either.
func reviewsCommit(job storage.ReviewJob) bool {
	return job.JobType != storage.JobTypeFix && job.JobType != storage.JobTypeTask &&
		job.Source != storage.JobSourceAutoDesign && job.Source != storage.JobSourceAutoDesignDuplicate
}

// GetCommentsForJob fetches comments for a job
func GetCommentsForJob(jobID int64) ([]storage.Response, error) {
	ep := lifecycle.GetDaemonEndpoint()
	addr := ep.BaseURL()
	client := ep.HTTPClient(5 * time.Second)

	resp, err := NewDaemonAPI(addr, client).ListCommentsRaw(context.Background(), &generated.ListCommentsRequestOptions{Query: &generated.ListCommentsQuery{JobID: &jobID}})
	if err != nil {
		return nil, err
	}
	result, err := DecodeDaemonResponse[CommentsResponse](resp, "fetch comments")
	return result.Responses, err
}

func DaemonRequestError(action string, err error) error {
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Detail != nil {
		return fmt.Errorf("%s: %s", action, *problem.Detail)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func ReviewText(review *storage.Review, all bool, ep daemonapi.DaemonEndpoint) string {
	if all || FromSkill {
		return review.Output
	}
	output, folded := review.FoldedOutput()
	if folded {
		output = strings.TrimSuffix(output, "\n") + fmt.Sprintf(".\nTo list them:\n  %s job show --job %d --all", FollowupCommand(ep), review.JobID)
	}
	return output
}

// FollowupCommand is the roborev invocation for a suggested next command. It
// keeps an explicit --server selection, including a remote URL's path.
func FollowupCommand(ep daemonapi.DaemonEndpoint) string {
	if lifecycle.ServerAddr == "" {
		return "roborev"
	}
	addr := ep.ConfigAddr()
	if ep.IsRemote() {
		addr = ep.BaseURL()
	}
	return "roborev --server " + daemonapi.ShellEscape(addr)
}

// ReviewedRangeLine names the commits a range review covers, so a result found
// by one of them is not read as that commit's alone. It is empty otherwise.
func ReviewedRangeLine(job *storage.ReviewJob) string {
	if job == nil || !job.IsReadableReview() || !git.IsRange(job.GitRef) {
		return ""
	}
	return "Range: " + git.ShortRef(job.GitRef)
}
