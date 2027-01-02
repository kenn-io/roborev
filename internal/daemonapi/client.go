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

// DefaultPollInterval is the default polling interval for WaitForReview.
// Tests can override this to speed up polling-based tests.
var (
	WaitOutageLimit = 10 * time.Minute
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

// HTTPClient calls the roborev daemon over HTTP.
type HTTPClient struct {
	checkout, mainRoot string
	baseURL            string
	httpClient         *http.Client
}

// NewHTTPClient creates a new HTTP daemon client
func NewHTTPClient(ep DaemonEndpoint) *HTTPClient {
	return &HTTPClient{
		baseURL:    ep.BaseURL(),
		httpClient: ep.HTTPClient(10 * time.Second),
	}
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

func (c *HTTPClient) reviewRoot(ctx context.Context, repoPath string) string {
	if repoPath == c.checkout && c.mainRoot != "" {
		return c.mainRoot
	}
	if root, err := gitrepo.MainRoot(ctx, repoPath); err == nil {
		return root
	}
	return repoPath
}

func (c *HTTPClient) GetReviewByJobID(ctx context.Context, jobID int64) (*storage.Review, error) {
	return c.getReview(ctx, &generated.GetReviewQuery{JobID: &jobID})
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
