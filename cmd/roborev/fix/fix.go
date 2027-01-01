// Package fix holds the analyze, compact and kata commands.
package fix

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

var (
	// Retry up to 3 times after the initial daemon request. Each retry waits
	// for the daemon to come back for up to a minute so a command can
	// survive daemon restarts without immediately aborting.
	fixDaemonMaxRetries          = 3
	fixDaemonRecoveryWait        = 1 * time.Minute
	fixDaemonRecoveryPoll        = 1 * time.Second
	fixDaemonEnsure              = lifecycle.EnsureDaemon
	fixDaemonSleep               = time.Sleep
	enqueueIfNeededProbeAttempts = 10
	enqueueIfNeededProbeDelay    = 1 * time.Second
)

type fixOptions struct {
	agentName string
	model     string
	reasoning string
}

// resolveFixModel determines the model for a fix operation, skipping
// generic default_model when the actual fix agent that will run differs
// from the generic default agent. In that case, an empty result lets
// the fix agent keep its own built-in default model unless a
// fix-specific model override is configured.
func resolveFixModel(
	selectedAgent, cliModel, repoPath string,
	cfg *config.Config, reasoning string,
) (string, error) {
	if err := config.ValidateRepoConfig(repoPath); err != nil {
		return "", err
	}
	resolution, err := agent.ResolveWorkflowConfig(
		"", repoPath, cfg, "fix", reasoning,
	)
	if err != nil {
		return "", err
	}
	return resolution.ModelForSelectedAgent(
		selectedAgent, cliModel,
	), nil
}

// resolveFixAgent resolves and configures the agent that applies fixes.
func resolveFixAgent(repoPath string, opts fixOptions) (agent.Agent, error) {
	cfg, err := cli.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	reasoning, err := config.ResolveFixReasoning(opts.reasoning, repoPath, cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve fix reasoning: %w", err)
	}
	if err := config.ValidateRepoConfig(repoPath); err != nil {
		return nil, fmt.Errorf("resolve workflow config: %w", err)
	}
	resolution, err := agent.ResolveWorkflowConfig(
		opts.agentName, repoPath, cfg, "fix", reasoning,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve workflow config: %w", err)
	}
	a, err := agent.GetPreferredOrBackupWithConfigFromConfig(
		resolution.RepoConfig, resolution.PreferredAgent, resolution.GlobalConfig, resolution.BackupAgent,
	)
	if err != nil {
		return nil, fmt.Errorf("get agent: %w", err)
	}
	a = a.WithAgentic(true).WithReasoning(agent.ParseReasoningLevel(resolution.Reasoning))
	if model := resolution.ModelForSelectedAgent(a.Name(), opts.model); model != "" {
		a = a.WithModel(model)
	}
	return a, nil
}

// queryOpenJobMetadata lists the open completed jobs without choosing among
// them. Callers can request shared history or per-job finding counts.
func queryOpenJobMetadata(
	ctx context.Context,
	repoRoot, branch string, query generated.ListJobsQuery,
) ([]storage.ReviewJob, error) {
	query.Status = new("done")
	query.Repo = []string{repoRoot}
	query.Closed = new(generated.ListJobsQueryClosedFalse)
	if branch != "" {
		query.Branch = &branch
		query.BranchIncludeEmpty = new(generated.ListJobsQueryBranchIncludeEmptyTrue)
	}
	jobs, err := withFixDaemonRetryContext(ctx, lifecycle.GetDaemonEndpoint().BaseURL(), func(addr string) ([]storage.ReviewJob, error) {
		return queryFixJobs(ctx, addr, query)
	})
	if err != nil {
		return nil, fmt.Errorf("query jobs: %w", err)
	}
	return jobs, nil
}

// isConnectionError checks if an error indicates a network/connection failure
// (as opposed to an application-level error like 404 or invalid response).
func isConnectionError(err error) bool {
	if err == nil || daemonapi.IsDaemonAccessError(err) || errors.Is(err, auth.ErrUnexpectedOrigin) {
		return false
	}
	if _, ok := errors.AsType[*lifecycle.DaemonEndpointSelectionError](err); ok {
		return lifecycle.IsRecoverableSelectionError(err)
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func queryFixJobs(ctx context.Context, addr string, query generated.ListJobsQuery) ([]storage.ReviewJob, error) {
	// Discovery only needs metadata. Prompts can add megabytes to the response.
	query.OmitStats = new(generated.ListJobsQueryOmitStatsTrue)
	query.Limit = new(int64(0))
	query.OmitPrompt = new(generated.ListJobsQueryOmitPromptTrue)
	resp, err := session.NewDaemonAPI(addr, lifecycle.GetDaemonHTTPClientForURL(addr, 30*time.Second)).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &query})
	if err != nil {
		return nil, err
	}
	jobsResp, err := session.DecodeDaemonResponse[session.JobsResponse](resp, "server error")
	return jobsResp.Jobs, err
}

// formatJobIDs formats a slice of job IDs as a comma-separated string.
func formatJobIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("%d", id)
	}
	return strings.Join(parts, ", ")
}

// addJobResponse adds a response/comment to a job
func addJobResponse(ctx context.Context, serverAddr string, jobID int64, commenter, response string) error {
	response = strings.ToValidUTF8(response, "\uFFFD")
	reqBody, _ := json.Marshal(map[string]any{
		"job_id":    jobID,
		"commenter": commenter,
		"comment":   response,
	})

	currentAddr := serverAddr
	for attempt := 0; ; attempt++ {
		resp, err := session.NewDaemonAPI(currentAddr, lifecycle.GetDaemonHTTPClientForURL(currentAddr, 30*time.Second)).AddCommentRaw(ctx, nil, roborevclient.WithBody(reqBody))
		if err == nil {
			defer resp.Body.Close()
			if err := session.DaemonAccessError(resp.StatusCode); err != nil {
				return fmt.Errorf("%w: %s", err, daemonapi.LocalAuthKeyHint)
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("add response failed: %s", body)
			}
			return nil
		}
		if !isConnectionError(err) || attempt >= fixDaemonMaxRetries {
			return err
		}
		if shouldStopFixDaemonRetry(ctx) {
			return err
		}

		currentAddr, err = recoverFixDaemonAddr(ctx)
		if err != nil {
			return err
		}
		if shouldStopFixDaemonRetry(ctx) {
			return ctx.Err()
		}
		applied, verifyErr := hasJobResponseContext(ctx, currentAddr, jobID, commenter, response)
		if verifyErr != nil {
			return fmt.Errorf("verify response after retryable failure: %w", verifyErr)
		}
		if applied {
			return nil
		}
	}
}

// enqueueIfNeeded queues an automatic review unless the fix commit already has a job.
func enqueueIfNeeded(ctx context.Context, serverAddr, repoPath, sha string) error {
	currentAddr := serverAddr
	for attempt := 0; ; attempt++ {
		if shouldStopFixDaemonRetry(ctx) {
			return ctx.Err()
		}
		found, err := hasJobForSHAContext(ctx, currentAddr, sha)
		if err == nil {
			if found {
				return nil
			}
			break
		}
		if daemonapi.IsDaemonAccessError(err) {
			return err
		}
		if attempt >= enqueueIfNeededProbeAttempts {
			break
		}
		if isConnectionError(err) {
			if refreshedAddr, refreshErr := refreshFixDaemonAddr(ctx); refreshErr == nil {
				currentAddr = refreshedAddr
			} else if daemonapi.IsDaemonAccessError(refreshErr) || shouldStopFixDaemonRetry(ctx) {
				return refreshErr
			}
		}
		if shouldStopFixDaemonRetry(ctx) {
			return ctx.Err()
		}
		fixDaemonSleep(enqueueIfNeededProbeDelay)
	}
	if shouldStopFixDaemonRetry(ctx) {
		return ctx.Err()
	}
	branchName := gitrepo.CurrentBranch(ctx, repoPath)

	client := daemonapi.NewHTTPClient(lifecycle.GetDaemonEndpoint())
	job, _ := client.FindPostCommitRangeReviewForHead(ctx, repoPath, branchName, sha)
	if job != nil {
		return nil
	}

	reqBody, err := session.EncodeEnqueueRequest(daemonapi.EnqueueRequest{
		RepoPath: repoPath,
		GitRef:   sha,
		Branch:   branchName,
		Source:   storage.JobSourcePostCommit,
	})
	if err != nil {
		return err
	}

	for attempt := 0; ; attempt++ {
		resp, err := session.NewDaemonAPI(currentAddr, lifecycle.GetDaemonHTTPClientForURL(currentAddr, 30*time.Second)).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
		if err == nil {
			defer resp.Body.Close()
			if err := session.DaemonAccessError(resp.StatusCode); err != nil {
				return fmt.Errorf("%w: %s", err, daemonapi.LocalAuthKeyHint)
			}

			// 200 (skipped) and 201 (enqueued) are both fine
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("enqueue failed: %s", body)
			}
			return nil
		}
		if !isConnectionError(err) || attempt >= fixDaemonMaxRetries {
			return err
		}
		if shouldStopFixDaemonRetry(ctx) {
			return err
		}

		currentAddr, err = recoverFixDaemonAddr(ctx)
		if err != nil {
			return err
		}
		if shouldStopFixDaemonRetry(ctx) {
			return ctx.Err()
		}
		exists, verifyErr := hasJobForSHAContext(ctx, currentAddr, sha)
		if verifyErr != nil {
			return fmt.Errorf("verify enqueue after retryable failure: %w", verifyErr)
		}
		if exists {
			return nil
		}
	}
}

func refreshFixDaemonAddr(ctx context.Context) (string, error) {
	if shouldStopFixDaemonRetry(ctx) {
		return lifecycle.GetDaemonEndpoint().BaseURL(), ctx.Err()
	}
	if err := fixDaemonEnsure(); err != nil {
		return lifecycle.GetDaemonEndpoint().BaseURL(), err
	}
	if shouldStopFixDaemonRetry(ctx) {
		return lifecycle.GetDaemonEndpoint().BaseURL(), ctx.Err()
	}
	return lifecycle.GetDaemonEndpoint().BaseURL(), nil
}

// hasJobForSHAContext reports whether a job already exists for sha.
func hasJobForSHAContext(ctx context.Context, serverAddr, sha string) (bool, error) {
	resp, err := session.NewDaemonAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 30*time.Second)).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), GitRef: &sha, Limit: new(int64(1))}})
	if err != nil {
		return false, err
	}
	result, err := session.DecodeDaemonResponse[session.JobsResponse](resp, "fetch jobs failed")
	return len(result.Jobs) > 0, err
}

func hasJobResponseContext(ctx context.Context, serverAddr string, jobID int64, commenter, response string) (bool, error) {
	resp, err := session.NewDaemonAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 30*time.Second)).ListCommentsRaw(ctx, &generated.ListCommentsRequestOptions{Query: &generated.ListCommentsQuery{JobID: &jobID}})
	if err != nil {
		return false, err
	}
	result, err := session.DecodeDaemonResponse[session.CommentsResponse](resp, "fetch comments failed")
	if err != nil {
		return false, err
	}
	for _, existing := range result.Responses {
		if existing.Responder == commenter && existing.Response == response {
			return true, nil
		}
	}
	return false, nil
}

func withFixDaemonRetryContext[T any](ctx context.Context, addr string, fn func(serverAddr string) (T, error)) (T, error) {
	currentAddr := addr
	var zero T

	for attempt := 0; ; attempt++ {
		value, err := fn(currentAddr)
		if err == nil {
			return value, nil
		}
		if shouldStopFixDaemonRetry(ctx) || !isConnectionError(err) || attempt >= fixDaemonMaxRetries {
			return zero, err
		}

		currentAddr, err = recoverFixDaemonAddr(ctx)
		if err != nil {
			return zero, err
		}
		if shouldStopFixDaemonRetry(ctx) {
			return zero, ctx.Err()
		}
	}
}

func shouldStopFixDaemonRetry(ctx context.Context) bool {
	return ctx != nil && ctx.Err() != nil
}

func recoverFixDaemonAddr(ctx context.Context) (string, error) {
	return waitForFixDaemonRecovery(ctx)
}

func waitForFixDaemonRecovery(ctx context.Context) (string, error) {
	deadline := time.Now().Add(fixDaemonRecoveryWait)
	var lastErr error
	for {
		if ctx != nil && ctx.Err() != nil {
			return lifecycle.GetDaemonEndpoint().BaseURL(), ctx.Err()
		}
		if err := fixDaemonEnsure(); err == nil {
			return lifecycle.GetDaemonEndpoint().BaseURL(), nil
		} else if daemonapi.IsDaemonAccessError(err) {
			return lifecycle.GetDaemonEndpoint().BaseURL(), err
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return lifecycle.GetDaemonEndpoint().BaseURL(), lastErr
			}
			return lifecycle.GetDaemonEndpoint().BaseURL(), fmt.Errorf("daemon recovery timed out")
		}
		if ctx != nil && ctx.Err() != nil {
			return lifecycle.GetDaemonEndpoint().BaseURL(), ctx.Err()
		}
		fixDaemonSleep(fixDaemonRecoveryPoll)
	}
}
