package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

type daemonAgentHookSource struct {
	db       *storage.DB
	errorLog *events.ErrorLog
}

func (s daemonAgentHookSource) ResolveTrackedRepo(
	ctx context.Context, path, branch string,
) (agenthook.TrackedRepoResolution, bool) {
	if strings.TrimSpace(path) == "" {
		return agenthook.TrackedRepoResolution{}, false
	}
	resolved, err := resolveTrackedRepo(ctx, s.db, path, branch)
	if err != nil {
		return agenthook.TrackedRepoResolution{}, false
	}
	if resolved.Tracked && !resolved.SnoozedUntil.After(time.Now()) {
		// Read the same repo guidance reviews use: review_guidelines from
		// .roborev.toml on the default branch, falling back to REVIEW.md.
		// Global guidelines alone do not count; they are not tuned to
		// this repo.
		resolved.ReviewGuidelinesMissing =
			strings.TrimSpace(prompt.LoadGuidelines(ctx, resolved.RootPath)) == ""
		if !resolved.ReviewGuidelinesMissing {
			// Read from the active worktree, as the review flow is.
			flow, err := config.LoadAgentHookReviewFlow(ctx, path)
			if err != nil {
				log.Printf("Agent hook settings for %s: %v", path, err)
			} else {
				resolved.ActOnFirstFailedReview = flow.ActOnFirstFailedReview
			}
		}
	}
	return resolved, true
}

func resolveTrackedRepo(
	ctx context.Context, db *storage.DB, path, branch string,
) (agenthook.TrackedRepoResolution, error) {
	path = strings.TrimSpace(path)
	lookupPath := path
	if repoRoot, err := gitrepo.MainRoot(ctx, path); err == nil {
		lookupPath = repoRoot
	}
	repo, err := db.GetRepoByPath(lookupPath)
	if errors.Is(err, sql.ErrNoRows) {
		return agenthook.TrackedRepoResolution{}, nil
	}
	if err != nil {
		return agenthook.TrackedRepoResolution{}, fmt.Errorf("lookup repo: %w", err)
	}
	current, source := config.ResolveRepoIdentitySource(lookupPath, nil)
	matches := repo.Identity == current || (source == "remote" &&
		config.TrackedIdentityMatches(repo.Identity, current))
	if repo.Identity != "" && !matches {
		return agenthook.TrackedRepoResolution{}, nil
	}
	resolved := agenthook.TrackedRepoResolution{
		Tracked:  true,
		RootPath: repo.RootPath,
		Identity: repo.Identity,
		Name:     repo.Name,
	}
	// Snooze writes use Git's checkout root, including its resolved symlinks.
	// Use the same key for requests from subdirectories or path aliases.
	worktreePath := path
	if root, err := gitrepo.Root(ctx, path); err == nil {
		worktreePath = root
	}
	snooze, err := db.ActiveAgentHookSnooze(
		repo.RootPath, worktreePath, branch, time.Now(),
	)
	if err != nil {
		return agenthook.TrackedRepoResolution{}, fmt.Errorf("lookup agent hook snooze: %w", err)
	}
	if snooze != nil {
		resolved.SnoozedUntil = snooze.SnoozedUntil
	}
	return resolved, nil
}

// A duplicate hook request may reuse a review owned by another checkout.
// Branch names only describe the checkout that recorded them. Pass shared
// reviews through the hook's existing branchless commit and range checks.
func (s daemonAgentHookSource) listReviewJobs(
	ctx context.Context, repoRoot, branch, status string, opts ...storage.ListJobsOption,
) ([]storage.ReviewJob, error) {
	repo, err := s.db.GetRepoByPath(repoRoot)
	if err != nil {
		return nil, err
	}
	ids, err := s.db.HistoryRepoIDs(ctx, *repo)
	if err != nil {
		return nil, err
	}
	opts = append(opts, storage.WithRepoIDs(ids), storage.WithHistoryCheckout(repo.ID),
		storage.WithExcludePanelRole(storage.PanelRoleMember))
	if len(ids) == 1 && branch != "" {
		opts = append(opts, storage.WithBranchOrEmpty(branch))
	}
	jobs, err := listing.ListJobs(s.db, status, "", 0, 0, opts...)
	if err != nil || len(ids) == 1 || branch == "" {
		return jobs, err
	}
	kept := jobs[:0]
	for _, job := range jobs {
		if job.RepoID != repo.ID {
			job.Branch = ""
		} else if job.Branch != "" && job.Branch != branch {
			continue
		}
		kept = append(kept, job)
	}
	return kept, nil
}

func (s daemonAgentHookSource) ListOpenFailedReviewJobs(
	ctx context.Context, repoRoot, branch string,
) ([]storage.ReviewJob, bool) {
	jobs, err := s.listReviewJobs(ctx, repoRoot, branch, string(storage.JobStatusDone),
		storage.WithoutPrompt(), storage.WithOpenFailedReviews(), storage.WithFindingCounts())
	if err != nil {
		// The agent-hook contract reports this as ok=false and every
		// reminder goes quiet, so the database error must stay visible.
		if s.errorLog != nil {
			s.errorLog.LogError("agent-hook", fmt.Sprintf(
				"list open review jobs for %q branch %q: %v", repoRoot, branch, err), 0)
		}
		return nil, false
	}
	return jobs, true
}

func (s daemonAgentHookSource) ListJobsForCommits(
	ctx context.Context, repoRoot, branch string, shas []string, observed []int64,
) ([]storage.ReviewJob, bool) {
	jobs, err := s.listReviewJobs(ctx, repoRoot, branch, "",
		storage.WithGitRefsOrRanges(shas...), storage.WithActiveOrJobIDs(observed), storage.WithoutAnyPrompt(), storage.WithFindingCounts())
	if err != nil {
		if s.errorLog != nil {
			s.errorLog.LogError("agent-hook", fmt.Sprintf(
				"list review jobs for commits in %q branch %q: %v", repoRoot, branch, err), 0)
		}
		return nil, false
	}
	return jobs, true
}

func (s *Server) agentHookStore() (*agenthook.StateStore, error) {
	if s.agentHookStateErr != nil {
		return nil, huma.Error503ServiceUnavailable(
			"Agent Hook state is unavailable: " + s.agentHookStateErr.Error(),
		)
	}
	return s.agentHookState, nil
}

func (s *Server) humaAgentHookEvent(
	ctx context.Context, input *daemonapi.AgentHookEventInput,
) (*daemonapi.AgentHookEventOutput, error) {
	state, err := s.agentHookStore()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(input.Body.Event.SessionID) == "" {
		return nil, huma.Error400BadRequest("session_id is required")
	}
	response, err := state.RecordContext(ctx, input.Body)
	if err != nil {
		return nil, huma.Error500InternalServerError(
			fmt.Sprintf("record Agent Hook event: %v", err),
		)
	}
	return &daemonapi.AgentHookEventOutput{Body: response}, nil
}

func (s *Server) humaAgentHookSessions(
	_ context.Context, _ *daemonapi.AgentHookSessionsInput,
) (*daemonapi.AgentHookSessionsOutput, error) {
	state, err := s.agentHookStore()
	if err != nil {
		return nil, err
	}
	resp := &daemonapi.AgentHookSessionsOutput{}
	resp.Body.Sessions = state.Sessions()
	return resp, nil
}

func (s *Server) humaAgentHookFixDone(
	_ context.Context, input *daemonapi.AgentHookFixDoneInput,
) (*daemonapi.AgentHookFixDoneOutput, error) {
	state, err := s.agentHookStore()
	if err != nil {
		return nil, err
	}
	if input.Body.FixSessionID == uuid.Nil() {
		return nil, huma.Error400BadRequest("fix_session_id is required")
	}
	err = state.CompleteFixSession(input.Body.FixSessionID)
	if err != nil {
		return nil, huma.Error500InternalServerError(
			fmt.Sprintf("complete Agent Hook fix session: %v", err),
		)
	}
	response := &daemonapi.AgentHookFixDoneOutput{}
	response.Body.OK = true
	return response, nil
}

func (s *Server) humaAgentHookReset(
	_ context.Context, input *daemonapi.AgentHookResetInput,
) (*daemonapi.AgentHookResetOutput, error) {
	state, err := s.agentHookStore()
	if err != nil {
		return nil, err
	}
	if !input.Body.All && strings.TrimSpace(input.Body.SessionID) == "" {
		return nil, huma.Error400BadRequest(
			"session_id or all=true is required",
		)
	}
	if err := state.Reset(input.Body.SessionID, input.Body.All); err != nil {
		return nil, huma.Error500InternalServerError(
			fmt.Sprintf("reset Agent Hook state: %v", err),
		)
	}
	resp := &daemonapi.AgentHookResetOutput{}
	resp.Body.OK = true
	return resp, nil
}
