package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

func RebuttalAgent(ctx context.Context, job *storage.ReviewJob, cfg *config.Config) (agent.Agent, error) {
	if strings.TrimSpace(job.SessionID) == "" || strings.HasPrefix(job.SessionID, "-") || strings.ContainsAny(job.SessionID, "\x00\r\n") {
		return nil, fmt.Errorf("review has no valid stored session; cannot re-evaluate in the original session")
	}
	info, err := os.Stat(job.RepoPath)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("original review repository is no longer available")
	}
	a, err := ResolveReviewJobAgent(job, cfg)
	if err != nil {
		return nil, err
	}
	if _, ok := a.(agent.SessionAgent); !ok {
		return nil, fmt.Errorf("agent %s does not support session resume", job.Agent)
	}
	readOnlyAgent, ok := a.(agent.ReadOnlyReviewAgent)
	if !ok {
		return nil, fmt.Errorf("agent %s cannot enforce read-only review permissions for rebuttals", job.Agent)
	}
	if err := readOnlyAgent.CheckReadOnlyReview(ctx); err != nil {
		return nil, fmt.Errorf("agent %s cannot enforce read-only review permissions for rebuttals: %w", job.Agent, err)
	}
	if cli := reviewplan.SessionCLIForAgent(a); job.SessionCLI != cli {
		if job.SessionCLI == "" {
			return nil, fmt.Errorf("review session was saved without its %s session record; cannot re-evaluate in the original session", cli)
		}
		return nil, fmt.Errorf("review session was created by %q, but the agent reports %q; cannot re-evaluate in the original session", job.SessionCLI, cli)
	}
	if job.WorktreePath != "" && !gitpkg.ValidateWorktreeForRepo(job.WorktreePath, job.RepoPath) {
		return nil, fmt.Errorf("original review worktree is no longer available")
	}
	if checker, ok := a.(agent.SessionResumeChecker); ok {
		dir := job.RepoPath
		if job.WorktreePath != "" {
			dir = job.WorktreePath
		}
		if err := checker.CheckSessionResume(job.SessionID, dir); err != nil {
			return nil, fmt.Errorf("agent %s cannot resume the review session here (%w); cannot re-evaluate in the original session", job.Agent, err)
		}
	}
	return a, nil
}

const assessmentJSONSchema = `{"type":"object","additionalProperties":false,"required":["outcome","explanation"],"properties":{"outcome":{"type":"string","enum":["confirmed","refuted","superseded"]},"explanation":{"type":"string","minLength":1}}}`

// runRebuttalAssessment returns the final assessment output, using the agent's
// native structured-review mode when available.
func runRebuttalAssessment(
	ctx context.Context,
	a agent.Agent,
	repoPath, gitRef, prompt string,
	out io.Writer,
) (string, error) {
	readOnly, ok := a.(agent.ReadOnlyReviewAgent)
	if !ok {
		return "", fmt.Errorf("agent %q cannot enforce read-only assessments", a.Name())
	}
	if err := readOnly.CheckReadOnlyReview(ctx); err != nil {
		return "", fmt.Errorf("agent %q cannot enforce read-only assessments: %w", a.Name(), err)
	}
	ctx = agent.WithReadOnlyReview(ctx)
	if structured, ok := agent.AsStructuredReviewAgent(a); ok {
		result, err := structured.ReviewWithSchema(
			ctx, repoPath, gitRef, prompt, jsontext.Value(assessmentJSONSchema), out,
		)
		if err != nil {
			return "", err
		}
		return string(result), nil
	}
	return a.Review(ctx, repoPath, gitRef, prompt, out)
}
