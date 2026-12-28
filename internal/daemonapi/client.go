package daemonapi

import (
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/storage"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

// Client provides an interface for interacting with the roborev daemon.
// This abstraction allows for easy mocking in tests.
type Client interface {
	// GetReviewBySHA retrieves a review by commit SHA
	GetReviewBySHA(ctx context.Context, repoPath, sha string) (*storage.Review, error)

	// GetReviewByJobID retrieves a review by job ID
	GetReviewByJobID(ctx context.Context, jobID int64) (*storage.Review, error)

	// MarkReviewClosed marks a review as closed by job ID
	MarkReviewClosed(ctx context.Context, jobID int64) error

	// AddComment adds a comment to a job
	AddComment(ctx context.Context, jobID int64, commenter, comment string) error

	// EnqueueReview enqueues a review job and returns the job ID
	EnqueueReview(ctx context.Context, repoPath, gitRef, agentName string) (int64, error)

	// WaitForReview waits for a job to complete and returns the review
	WaitForReview(ctx context.Context, jobID int64) (*storage.Review, error)

	// FindJobForCommit finds the newest review eligible for refine for a specific commit in a repo
	FindJobForCommit(ctx context.Context, repoPath, sha string) (*storage.ReviewJob, error)

	// FindPendingJobForRef finds a queued or running review eligible for refine for any git ref
	FindPendingJobForRef(ctx context.Context, repoPath, gitRef string) (*storage.ReviewJob, error)

	// FindPostCommitRangeReviewForHead finds a post-commit range review for the
	// named branch whose range ends at headSHA or HEAD.
	FindPostCommitRangeReviewForHead(ctx context.Context, repoPath, branch, headSHA string) (*storage.ReviewJob, error)

	// GetCommentsForJob fetches comments for a job
	GetCommentsForJob(ctx context.Context, jobID int64) ([]storage.Response, error)

	// Remap updates git_ref for jobs whose commits were rewritten
	Remap(ctx context.Context, req RemapRequest) (*RemapResult, error)
}

// DefaultPollInterval is the default polling interval for WaitForReview.
// Tests can override this to speed up polling-based tests.
var (
	DefaultPollInterval = 2 * time.Second
	WaitOutageLimit     = 10 * time.Minute
)

type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

type DaemonUnreachableError struct {
	JobID          int64
	Err            error
	ReviewComplete bool
}

func (e *DaemonUnreachableError) Error() string {
	if e.ReviewComplete {
		return fmt.Sprintf("cannot reach the roborev daemon to fetch the review for job %d: %v", e.JobID, e.Err)
	}
	return fmt.Sprintf("cannot reach the roborev daemon; job %d may still be running: %v", e.JobID, e.Err)
}

func (e *DaemonUnreachableError) Unwrap() error { return e.Err }

// ReviewFetchError records that a job completed before its review became unreachable.
func ReviewFetchError(err error) error {
	if unreachable, ok := errors.AsType[*DaemonUnreachableError](err); ok {
		return &DaemonUnreachableError{JobID: unreachable.JobID, Err: unreachable.Err, ReviewComplete: true}
	}
	return err
}

// RetryWaitPoll retries transient failures for one continuous outage.
func RetryWaitPoll[T any](ctx context.Context, jobID int64, poll func() (T, error)) (T, error) {
	policy := backoff.NewExponentialBackOff()
	policy.MaxInterval = 5 * time.Second
	value, err := backoff.Retry(ctx, func() (T, error) {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, backoff.Permanent(err)
		}
		value, err := poll()
		if err == nil {
			return value, nil
		}
		if ctx.Err() != nil {
			return value, backoff.Permanent(ctx.Err())
		}
		status, isStatus := errors.AsType[*StatusError](err)
		_, isURL := errors.AsType[*url.Error](err)
		netErr, isNetErr := errors.AsType[net.Error](err)
		// A complete but truncated JSON value and an empty body are malformed
		// responses; the decoder reports both using EOF errors.
		_, isSyntax := errors.AsType[*jsontext.SyntacticError](err)
		if !IsDaemonAccessError(err) && ((isStatus && github.RetryableHTTPStatus(status.Code)) || isURL || (isNetErr && netErr.Timeout()) || (!isSyntax && !errors.Is(err, io.EOF) && github.IsConnectionInterruption(err))) {
			return value, err
		}
		return value, backoff.Permanent(err)
	}, backoff.WithBackOff(policy), backoff.WithMaxElapsedTime(WaitOutageLimit))
	if err == nil {
		return value, nil
	}
	if ctx.Err() != nil {
		return value, ctx.Err()
	}
	retryErr := backoff.AsRetryError(err)
	if retryErr.LastErr != nil {
		if errors.Is(err, backoff.ErrPermanent) {
			return value, retryErr.LastErr
		}
		if status, ok := errors.AsType[*StatusError](retryErr.LastErr); ok && status.Code == http.StatusInternalServerError {
			return value, retryErr.LastErr
		}
		return value, &DaemonUnreachableError{JobID: jobID, Err: retryErr.LastErr}
	}
	return value, err
}

// HTTPClient is the default HTTP-based implementation of Client
type HTTPClient struct {
	checkout, mainRoot string
	baseURL            string
	httpClient         *http.Client
	pollInterval       time.Duration
}

// NewHTTPClient creates a new HTTP daemon client
func NewHTTPClient(ep DaemonEndpoint) *HTTPClient {
	return &HTTPClient{
		baseURL:      ep.BaseURL(),
		httpClient:   ep.HTTPClient(10 * time.Second),
		pollInterval: DefaultPollInterval,
	}
}

// NewHTTPClientFromRuntime creates an HTTP client using daemon runtime info
func NewHTTPClientFromRuntime(ctx context.Context) (*HTTPClient, error) {
	client, err := backoff.Retry(ctx, func() (*HTTPClient, error) {
		info, err := GetAnyRunningDaemonContext(ctx)
		if err != nil {
			return nil, err
		}
		return NewHTTPClient(info.Endpoint()), nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(100*time.Millisecond)),
		backoff.WithMaxTries(5), backoff.WithMaxElapsedTime(0))
	if err != nil {
		return nil, fmt.Errorf("daemon not running: %w", backoff.AsRetryError(err).LastErr)
	}
	return client, nil
}

// SetPollInterval sets the polling interval for WaitForReview
func (c *HTTPClient) SetPollInterval(interval time.Duration) {
	c.pollInterval = interval
}

func (c *HTTPClient) getReview(ctx context.Context, query *generated.GetReviewQuery) (*storage.Review, error) {
	resp, err := c.apiClient().GetReviewRaw(ctx, &generated.GetReviewRequestOptions{Query: query})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, Message: fmt.Sprintf("server returned %s", resp.Status)}
	}

	var review storage.Review
	if err := json.UnmarshalRead(resp.Body, &review); err != nil {
		return nil, err
	}
	return &review, nil
}

// BindCheckout reuses the checkout's main root for this client's lifetime.
// Call it before sharing the client. Failed resolutions are retried on lookup.
func (c *HTTPClient) BindCheckout(ctx context.Context, checkout string) {
	c.checkout = checkout
	c.mainRoot, _ = gitrepo.MainRoot(ctx, checkout)
}

func (c *HTTPClient) reviewRoot(ctx context.Context, repoPath string) string {
	if repoPath == c.checkout && c.mainRoot != "" {
		return c.mainRoot
	}
	if root, err := gitrepo.MainRoot(ctx, repoPath); err == nil {
		return root
	}
	return repoPath
}

func (c *HTTPClient) GetReviewBySHA(ctx context.Context, repoPath, sha string) (*storage.Review, error) {
	repoPath = c.reviewRoot(ctx, repoPath)
	return c.getReview(ctx, &generated.GetReviewQuery{Sha: &sha, Repo: &repoPath})
}

func (c *HTTPClient) GetReviewByJobID(ctx context.Context, jobID int64) (*storage.Review, error) {
	return c.getReview(ctx, &generated.GetReviewQuery{JobID: &jobID})
}

func (c *HTTPClient) MarkReviewClosed(ctx context.Context, jobID int64) error {
	reqBody, _ := json.Marshal(map[string]any{
		"job_id": jobID,
		"closed": true,
	})

	resp, err := c.apiClient().CloseReviewRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mark closed: %s: %s", resp.Status, body)
	}

	return nil
}

func (c *HTTPClient) AddComment(ctx context.Context, jobID int64, commenter, comment string) error {
	reqBody, err := json.Marshal(AddCommentRequest{
		JobID:     jobID,
		Commenter: strings.ToValidUTF8(commenter, "\uFFFD"),
		Comment:   strings.ToValidUTF8(comment, "\uFFFD"),
	})
	if err != nil {
		return fmt.Errorf("encode comment request: %w", err)
	}

	resp, err := c.apiClient().AddCommentRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("add comment: %s: %s", resp.Status, body)
	}

	return nil
}

func (c *HTTPClient) EnqueueReview(ctx context.Context, repoPath, gitRef, agentName string) (int64, error) {
	reqBody, err := json.Marshal(EnqueueRequest{
		RepoPath: repoPath,
		GitRef:   gitRef,
		Agent:    agentName,
	})
	if err != nil {
		return 0, fmt.Errorf("encode enqueue request: %w", err)
	}

	resp, err := c.apiClient().EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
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

func (c *HTTPClient) getJobByID(ctx context.Context, jobID int64) (*storage.ReviewJob, error) {
	resp, err := c.apiClient().ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{ID: &jobID}})
	if err != nil {
		return nil, fmt.Errorf("polling job %d: %w", jobID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, Message: fmt.Sprintf("polling job %d: server returned %s", jobID, resp.Status)}
	}

	var result struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("polling job %d: decode error: %w", jobID, err)
	}
	if len(result.Jobs) == 0 {
		return nil, fmt.Errorf("job %d not found", jobID)
	}
	return &result.Jobs[0], nil
}

// ReviewSkippedError reports a review job that ended skipped: no agent ran,
// so there is no review and no verdict.
type ReviewSkippedError struct {
	JobID  int64
	Reason string
}

func (e *ReviewSkippedError) Error() string {
	return fmt.Sprintf("job %d was skipped: %s", e.JobID, e.Reason)
}

func (c *HTTPClient) WaitForReview(ctx context.Context, jobID int64) (*storage.Review, error) {
	missingReviewAttempts := 0
	for {
		job, err := RetryWaitPoll(ctx, jobID, func() (*storage.ReviewJob, error) { return c.getJobByID(ctx, jobID) })
		if err != nil {
			return nil, err
		}
		switch job.Status {
		case storage.JobStatusDone:
			review, err := RetryWaitPoll(ctx, jobID, func() (*storage.Review, error) { return c.GetReviewByJobID(ctx, jobID) })
			if err != nil {
				return nil, ReviewFetchError(err)
			}
			if review != nil {
				return review, nil
			}
			missingReviewAttempts++
			if missingReviewAttempts > 5 {
				return nil, fmt.Errorf("review for job %d not found", jobID)
			}
		case storage.JobStatusFailed:
			return nil, fmt.Errorf("job %d failed: %s", jobID, job.Error)
		case storage.JobStatusCanceled:
			return nil, fmt.Errorf("job %d was canceled", jobID)
		case storage.JobStatusSkipped:
			return nil, &ReviewSkippedError{JobID: jobID, Reason: job.SkipReason}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.pollInterval):
		}
	}
}

// IsRefineReview reports whether refine can use this local code review.
func IsRefineReview(job storage.ReviewJob) bool {
	return job.IsReadableReview() && !job.IsGoalReviewJob() && !job.IsCIReview() &&
		job.Source != storage.JobSourceAutoDesign && job.Source != storage.JobSourceAutoDesignDuplicate
}

func (c *HTTPClient) FindJobForCommit(ctx context.Context, repoPath, sha string) (*storage.ReviewJob, error) {
	api := c.apiClient()
	normalizedRepo := c.reviewRoot(ctx, repoPath)
	// Also resolve symlinks and make absolute
	if resolved, err := pathresolve.EvalSymlinks(normalizedRepo); err == nil {
		normalizedRepo = resolved
	}
	if abs, err := filepath.Abs(normalizedRepo); err == nil {
		normalizedRepo = abs
	}

	// Query by git_ref and repo to avoid matching jobs from different repos
	resp, err := api.ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{
		OmitStats:     new(generated.ListJobsQueryOmitStatsTrue),
		GitRef:        &sha,
		Repo:          []string{normalizedRepo},
		SharedHistory: new(true),
		Limit:         new(int64(0)),
		OmitPrompt:    new(generated.ListJobsQueryOmitPromptTrue),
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

	if i := slices.IndexFunc(result.Jobs, IsRefineReview); i >= 0 {
		return &result.Jobs[i], nil
	}

	// Fallback: if repo filter yielded no matching jobs, try git_ref only.
	// This handles worktrees where daemon stores the main repo root path
	// but the caller uses the worktree path.
	fallbackResp, err := api.ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), GitRef: &sha, Limit: new(int64(100)), OmitPrompt: new(generated.ListJobsQueryOmitPromptTrue)}})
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
		jobRepo := job.RepoPath
		// Skip empty or relative paths to avoid false matches
		if jobRepo == "" || !filepath.IsAbs(jobRepo) {
			continue
		}
		if resolved, err := pathresolve.EvalSymlinks(jobRepo); err == nil {
			jobRepo = resolved
		}
		if jobRepo == normalizedRepo && IsRefineReview(*job) {
			return job, nil
		}
	}

	return nil, nil
}

func (c *HTTPClient) FindPendingJobForRef(ctx context.Context, repoPath, gitRef string) (*storage.ReviewJob, error) {
	// Normalize repo path to main repo root
	normalizedRepo := c.reviewRoot(ctx, repoPath)
	if resolved, err := pathresolve.EvalSymlinks(normalizedRepo); err == nil {
		normalizedRepo = resolved
	}
	if abs, err := filepath.Abs(normalizedRepo); err == nil {
		normalizedRepo = abs
	}

	// Use server-side status filtering to find pending jobs.
	// Query for queued first, then running - this avoids pagination issues.
	for _, status := range []string{"queued", "running"} {
		resp, err := c.apiClient().ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{
			OmitStats:     new(generated.ListJobsQueryOmitStatsTrue),
			GitRef:        &gitRef,
			Repo:          []string{normalizedRepo},
			SharedHistory: new(true),
			Status:        &status,
			Limit:         new(int64(0)),
			OmitPrompt:    new(generated.ListJobsQueryOmitPromptTrue),
		}})
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("query for %s: server returned %s", gitRef, resp.Status)
		}

		var result struct {
			Jobs []storage.ReviewJob `json:"jobs"`
		}
		if err := json.UnmarshalRead(resp.Body, &result); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("query for %s: decode error: %w", gitRef, err)
		}
		resp.Body.Close()

		if i := slices.IndexFunc(result.Jobs, IsRefineReview); i >= 0 {
			return &result.Jobs[i], nil
		}
	}

	return nil, nil
}

// FindPostCommitRangeReviewForHead finds the newest canonical post-commit
// range review for the named branch that ends at the fix commit. Batched hooks
// persist their checkpoint in the range's left side, so callers cannot rebuild
// the full git_ref from the current branch configuration.
func (c *HTTPClient) FindPostCommitRangeReviewForHead(
	ctx context.Context,
	repoPath, branch, headSHA string,
) (*storage.ReviewJob, error) {
	if branch == "" || headSHA == "" {
		return nil, nil
	}

	normalizedRepo := c.reviewRoot(ctx, repoPath)
	if resolved, err := pathresolve.EvalSymlinks(normalizedRepo); err == nil {
		normalizedRepo = resolved
	}
	if abs, err := filepath.Abs(normalizedRepo); err == nil {
		normalizedRepo = abs
	}

	var newest *storage.ReviewJob
	for _, jobType := range []string{storage.JobTypeRange, storage.JobTypeSynthesis} {
		cursor := ""
		for {
			omitPrompt := generated.ListJobsQueryOmitPromptTrue
			query := &generated.ListJobsQuery{
				Repo:          []string{normalizedRepo},
				SharedHistory: new(true),
				Branch:        &branch,
				JobType:       &jobType,
				OmitPrompt:    &omitPrompt,
			}
			if cursor != "" {
				query.Cursor = &cursor
			}
			resp, err := c.apiClient().ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: query})
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				return nil, fmt.Errorf("query post-commit range reviews for %s: server returned %s", branch, resp.Status)
			}

			var result struct {
				Jobs       []storage.ReviewJob `json:"jobs"`
				HasMore    bool                `json:"has_more"`
				NextCursor *string             `json:"next_cursor"`
			}
			decodeErr := json.UnmarshalRead(resp.Body, &result)
			resp.Body.Close()
			if decodeErr != nil {
				return nil, fmt.Errorf("query post-commit range reviews for %s: decode error: %w", branch, decodeErr)
			}

			foundForType := false
			for i := range result.Jobs {
				job := &result.Jobs[i]
				if job.Source != storage.JobSourcePostCommit ||
					job.PanelRole == storage.PanelRoleMember ||
					!job.IsReadableReview() ||
					!reviewRangeEndsAtHead(job.GitRef, headSHA) {
					continue
				}
				if newest == nil || job.EnqueuedAt.After(newest.EnqueuedAt) ||
					job.EnqueuedAt.Equal(newest.EnqueuedAt) && job.ID > newest.ID {
					copy := *job
					newest = &copy
				}
				// ListJobs is ordered newest first, so this is the latest
				// matching job for this job type.
				foundForType = true
				break
			}

			if foundForType || !result.HasMore {
				break
			}
			if result.NextCursor == nil || *result.NextCursor == "" || *result.NextCursor == cursor {
				return nil, fmt.Errorf("query post-commit range reviews for %s: invalid server response: more results reported without a next page", branch)
			}
			cursor = *result.NextCursor
		}
	}
	return newest, nil
}

func reviewRangeEndsAtHead(gitRef, headSHA string) bool {
	base, head, ok := strings.Cut(gitRef, "..")
	return ok && base != "" && (head == headSHA || head == "HEAD")
}

func (c *HTTPClient) GetCommentsForJob(ctx context.Context, jobID int64) ([]storage.Response, error) {
	resp, err := c.apiClient().ListCommentsRaw(ctx, &generated.ListCommentsRequestOptions{Query: &generated.ListCommentsQuery{JobID: &jobID}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch responses: %s", resp.Status)
	}

	var result struct {
		Responses []storage.Response `json:"responses"`
	}
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, err
	}

	return result.Responses, nil
}

// GetAllCommentsForJob fetches comments for a job, merging legacy
// commit-based comments via storage.MergeResponses. When commitID > 0,
// fetches legacy by commit ID. Otherwise, if gitRef looks like a SHA,
// fetches by SHA. Callers may pre-validate gitRef via git.LooksLikeSHA.
func (c *HTTPClient) GetAllCommentsForJob(ctx context.Context, jobID, commitID int64, gitRef string) ([]storage.Response, error) {
	responses, err := c.GetCommentsForJob(ctx, jobID)
	if err != nil {
		return nil, err
	}

	// Also fetch legacy commit-based comments.
	// Prefer commit_id (unambiguous), fall back to SHA only when
	// gitRef looks like a hex commit SHA (not a task label).
	commitID, gitRef = legacyCommentLookupTarget(commitID, gitRef)
	var legacyQuery *generated.ListCommentsQuery
	if commitID > 0 {
		legacyQuery = &generated.ListCommentsQuery{CommitID: &commitID}
	} else if gitRef != "" {
		legacyQuery = &generated.ListCommentsQuery{Sha: &gitRef}
	}
	if legacyQuery != nil {
		legacyResp, err := c.apiClient().ListCommentsRaw(ctx, &generated.ListCommentsRequestOptions{Query: legacyQuery})
		if err == nil {
			defer legacyResp.Body.Close()
			if legacyResp.StatusCode == http.StatusOK {
				var result struct {
					Responses []storage.Response `json:"responses"`
				}
				if json.UnmarshalRead(legacyResp.Body, &result) == nil {
					responses = storage.MergeResponses(responses, result.Responses)
				}
			}
		}
	}

	return responses, nil
}

func legacyCommentLookupTarget(commitID int64, gitRef string) (int64, string) {
	var commitIDPtr *int64
	if commitID > 0 {
		commitIDPtr = &commitID
	}
	return storage.ReviewJob{
		CommitID: commitIDPtr,
		GitRef:   gitRef,
	}.LegacyCommentLookupTarget()
}

// RemapResult is the response from POST /api/remap.
type RemapResult struct {
	Remapped int `json:"remapped"`
	Skipped  int `json:"skipped"`
}

// Remap sends rewritten commit mappings to the daemon so that
// review jobs are updated to point at the new SHAs.
func (c *HTTPClient) Remap(ctx context.Context, req RemapRequest) (*RemapResult, error) {
	reqBody, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	resp, err := c.apiClient().RemapJobsRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("remap: %s: %s", resp.Status, body)
	}

	var result RemapResult
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *HTTPClient) apiClient() *roborevclient.Client {
	api, err := roborevclient.NewWithHTTPClient(c.baseURL, c.httpClient)
	if err != nil {
		panic(fmt.Sprintf("create daemon API client: %v", err))
	}
	return api
}

// GoalReview evaluates the synchronous gate. It respects the caller's context
// deadline; the daemon applies its configured job timeout to the evaluation.
func (c *HTTPClient) GoalReview(ctx context.Context, request GoalGateRequest) (*GoalGateResponse, error) {
	data, err := jsonv1.Marshal(request)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/goal-review", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := *c.httpClient
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result GoalGateResponse
	decodeErr := jsonv1.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode != http.StatusOK {
		if decodeErr != nil || result.Version != 1 {
			return nil, fmt.Errorf("goal review gate HTTP status %d", resp.StatusCode)
		}
		return &result, fmt.Errorf("goal review gate HTTP status %d: %s", resp.StatusCode, result.Error)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	if result.Version != 1 {
		return nil, fmt.Errorf("unsupported goal review gate version %d", result.Version)
	}
	switch result.Status {
	case "pass", "findings", "error", "off":
	default:
		return nil, fmt.Errorf("invalid goal review gate status")
	}
	return &result, nil
}
