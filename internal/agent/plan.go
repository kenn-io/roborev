package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
	gitworktree "go.kenn.io/kit/git/worktree"

	gitpkg "go.kenn.io/roborev/internal/git"
)

type planningContextKey struct{}

func planningReadOnly(ctx context.Context) bool {
	readOnly, _ := ctx.Value(planningContextKey{}).(bool)
	return readOnly
}

func effectiveAgentic(ctx context.Context, agentic bool) bool {
	return !planningReadOnly(ctx) && (agentic || AllowUnsafeAgents())
}

// ErrPlanningAgent marks a failed invocation, distinct from an invalid plan.
var ErrPlanningAgent = errors.New("planning agent")

// RunPlan invokes an agent in a disposable worktree with read-only permissions.
// Planning never resumes an implementation session or promotes file changes.
func RunPlan(ctx context.Context, a Agent, repoPath, ref, planningPrompt string, output io.Writer, prepare func(repoPath, text string) (string, func(), error)) (string, error) {
	ctx = context.WithValue(ctx, planningContextKey{}, true)
	sha, err := gitrepo.Resolve(ctx, repoPath, ref)
	if err != nil {
		return "", fmt.Errorf("resolve planning revision: %w", err)
	}
	wt, err := gitworktree.Create(ctx, repoPath, sha, gitworktree.Options{
		Prefix: "roborev-plan-", InitSubmodules: true, PullLFS: true,
		Runner: gitpkg.UserConfigRunner(),
	})
	if err != nil {
		return "", fmt.Errorf("create planning worktree: %w", err)
	}
	defer func() { _ = wt.Close(context.Background()) }()
	// A planner must not commit. If it does, this keeps the post-commit hook
	// from queueing a review of a commit that is about to disappear.
	if err := gitpkg.MarkAgentWorktree(wt.Dir); err != nil {
		return "", fmt.Errorf("mark planning worktree: %w", err)
	}
	if prepare != nil {
		prepared, cleanup, prepareErr := prepare(wt.Dir, planningPrompt)
		if cleanup != nil {
			defer cleanup()
		}
		if prepareErr != nil {
			return "", fmt.Errorf("prepare planning prompt: %w", prepareErr)
		}
		planningPrompt = prepared
	}

	a = a.WithAgentic(false)
	if sa, ok := a.(SessionAgent); ok {
		a = sa.WithSessionID("")
	}
	result, err := a.Review(ctx, wt.Dir, sha, planningPrompt, output)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPlanningAgent, err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	head, err := gitrepo.Resolve(ctx, wt.Dir, "HEAD")
	if err != nil {
		return "", fmt.Errorf("check planning revision: %w", err)
	}
	dirty, err := gitpkg.GetDirtyFilesChangedCtx(ctx, wt.Dir)
	if err != nil {
		return "", fmt.Errorf("check planning changes: %w", err)
	}
	if len(dirty) > 0 {
		return "", fmt.Errorf("planning agent left uncommitted changes in its worktree; refusing to implement")
	}
	if head != sha {
		return "", fmt.Errorf("planning agent changed HEAD; refusing to implement")
	}
	if gitrepo.CurrentBranch(ctx, wt.Dir) != "" {
		return "", fmt.Errorf("planning agent attached a branch; refusing to implement")
	}
	result = strings.TrimSpace(result)
	if result == "" || result == "No review output generated" {
		return "", fmt.Errorf("planning agent returned an empty plan")
	}
	return result, nil
}
