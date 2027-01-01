package daemon

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

func (s *Server) enqueueGoalReview(ctx context.Context, req daemonapi.EnqueueRequest) (*daemonapi.RawJSONOutput, error) {
	return s.enqueueGoalReviewWithConfig(ctx, req, "", nil)
}

func (s *Server) enqueueGoalGateReview(ctx context.Context, root string, snapshot *goalreview.Snapshot) (*daemonapi.RawJSONOutput, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return s.enqueueGoalReviewWithConfig(ctx, daemonapi.EnqueueRequest{RepoPath: root, ReviewType: config.ReviewTypeGoal, Source: "goal_gate"}, root, snapshot)
}

func (s *Server) enqueueGoalReviewWithConfig(ctx context.Context, req daemonapi.EnqueueRequest, configRoot string, captured *goalreview.Snapshot) (*daemonapi.RawJSONOutput, error) {
	bad := func(err error) (*daemonapi.RawJSONOutput, error) {
		return errorJSON(http.StatusBadRequest, err.Error()), nil
	}
	if req.RepoPath == "" || req.CustomPrompt != "" || req.Agentic || req.GitRef != "" || req.CommitSHA != "" || req.Branch != "" || req.Since != "" || req.Panel != "" || req.DiffContent != "" || len(req.DirtyFiles) > 0 || req.MinSeverity != "" || req.OutputPrefix != "" || (req.JobType != "" && req.JobType != storage.JobTypeGoalReview) {
		return bad(fmt.Errorf("goal review requires repo_path and rejects commit selectors, panels, custom prompts and agentic inputs"))
	}
	root, err := gitrepo.Root(ctx, req.RepoPath)
	if err != nil {
		return bad(err)
	}
	if configRoot == "" {
		configRoot = root
	}
	mainRoot, err := gitrepo.MainRoot(ctx, root)
	if err != nil {
		return bad(err)
	}
	var snapshot goalreview.Snapshot
	if captured != nil {
		snapshot = *captured
	} else {
		repoConfig, err := config.LoadRepoConfig(configRoot)
		if err != nil {
			return bad(err)
		}
		selection, err := goalreview.Select(repoConfig, req.SpecFile, req.PlanFile)
		if err != nil {
			return bad(err)
		}
		snapshot, err = goalreview.Capture(ctx, root, selection, kata.NewFromConfig(configRoot, s.configWatcher.Config()))
		if err != nil {
			return bad(err)
		}
	}
	if err := agent.ValidateModelSpec(req.Agent, req.Model); err != nil {
		return bad(err)
	}
	cfg := s.configWatcher.Config()
	a, reasoning, err := goalreview.ResolveAgent(configRoot, cfg, goalreview.AgentOptions{Agent: req.Agent, Model: req.Model, Provider: req.Provider, Reasoning: req.Reasoning})
	if err != nil {
		return bad(err)
	}
	resolution, err := agent.ResolveWorkflowConfig(req.Agent, configRoot, cfg, "review", reasoning)
	if err != nil {
		return bad(err)
	}
	identity, source := config.ResolveRepoIdentitySource(mainRoot, nil)
	repo, err := s.db.GetOrCreateRepo(mainRoot, identity, source)
	if err != nil {
		return errorJSON(http.StatusInternalServerError, err.Error()), nil
	}
	// A clone's first gate request may be what registers its identity.
	if req.Source == "goal_gate" {
		state, err := s.db.RepoReviewState(ctx, mainRoot)
		if err != nil {
			return nil, err
		}
		if state == storage.RepoReviewsRemoved {
			return nil, fmt.Errorf("repository was removed")
		}
	}
	worktree := ""
	if filepath.Clean(root) != filepath.Clean(mainRoot) {
		worktree = root
	}
	model := resolution.ModelForSelectedAgent(a.Name(), req.Model)
	if err := agent.ValidateModelSpec(a.Name(), model); err != nil {
		return bad(err)
	}
	backupAgent, backupModel := cipoll.BackupExecutionForSelectedAgent(
		resolution, a.Name(), resolution.RepoConfig, cfg.ForRepoCtx(ctx, configRoot),
	)
	if err := agent.ValidateModelSpec(backupAgent, backupModel); err != nil {
		return bad(err)
	}
	job, err := s.db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: snapshot.ID(), Branch: gitrepo.CurrentBranch(ctx, root), Agent: a.Name(), Model: model, Provider: req.Provider, RequestedModel: req.Model, RequestedProvider: req.Provider, Reasoning: reasoning, ReviewType: config.ReviewTypeGoal, JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true, Label: "Superpowers " + snapshot.Stage + " review", WorktreePath: worktree, Source: req.Source})
	if err != nil {
		return errorJSON(http.StatusInternalServerError, err.Error()), nil
	}
	job.RepoPath = repo.RootPath
	job.RepoName = repo.Name
	s.broadcaster.Broadcast(daemonapi.Event{Type: "goal_review.enqueued", TS: time.Now(), JobID: job.ID, JobUUID: job.UUID, Repo: repo.RootPath, RepoName: repo.Name, SHA: job.GitRef, Branch: job.Branch, Agent: job.Agent, WorktreePath: worktree})
	s.workerPool.Wake()
	return rawJSONOutput(http.StatusCreated, daemonapi.EnqueueCreatedResponse{ReviewJob: job, UUID: *job.UUID})
}
