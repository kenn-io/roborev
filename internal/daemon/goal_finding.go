package daemon

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"uuid"

	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

type KataFindingPreviewResponse struct {
	SnapshotID string                   `json:"snapshot_id"`
	Finding    goalreview.FindingThread `json:"finding"`
}

func (s *Server) humaGoalFindingSubmit(ctx context.Context, input *EnqueueInput) (*RawJSONOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	if input.Body.ReviewType != config.ReviewTypeGoal || input.Body.KataFinding == nil || input.Body.KataFindingSnapshotID == "" {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: "submission requires a goal review, kata_finding and snapshot ID"})
	}
	if err := validateFindingRequest(&input.Body); err != nil {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	}
	root, err := gitrepo.MainRoot(ctx, input.Body.RepoPath)
	if err != nil {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	state, err := s.db.RepoReviewState(ctx, root)
	if err != nil {
		return rawJSONOutput(http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
	}
	if state == storage.RepoReviewsRemoved {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: "repository was removed"})
	}
	snapshot, err := s.captureGoalFinding(ctx, input.Body)
	if err != nil {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	}
	if snapshot.ID() != input.Body.KataFindingSnapshotID {
		return rawJSONOutput(http.StatusConflict, ErrorResponse{Error: "Superpowers artifacts or Kata finding thread changed since preview"})
	}
	input.Body.Source = storage.JobSourceGoalEvidence
	return s.enqueueGoalReviewWithConfig(ctx, input.Body, "", &snapshot)
}

func (s *Server) humaGoalFindingPreview(ctx context.Context, input *EnqueueInput) (*RawJSONOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	if input.Body.ReviewType != config.ReviewTypeGoal || input.Body.KataFinding == nil || input.Body.KataFindingSnapshotID != "" {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: "preview requires a goal review and kata_finding"})
	}
	if err := validateFindingRequest(&input.Body); err != nil {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	}
	snapshot, err := s.captureGoalFinding(ctx, input.Body)
	if err != nil {
		return rawJSONOutput(http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	}
	return rawJSONOutput(http.StatusOK, KataFindingPreviewResponse{SnapshotID: snapshot.ID(), Finding: *snapshot.Finding})
}

func (s *Server) goalFindingThread(ctx context.Context, root, project, selector string) (goalreview.FindingThread, error) {
	ref, n, err := goalreview.ParseFindingRef(selector)
	if err != nil {
		return goalreview.FindingThread{}, err
	}
	selectedProject, _, _ := strings.Cut(ref, "#")
	if project == "" || selectedProject != project {
		return goalreview.FindingThread{}, fmt.Errorf("finding project must match the bound Kata project")
	}
	client, _, err := s.kataAPIClient(root)
	if err != nil {
		return goalreview.FindingThread{}, err
	}
	if _, err = client.EnsurePublicationSchema(ctx); err != nil {
		return goalreview.FindingThread{}, err
	}
	shown, name, err := client.ShowIssueThread(ctx, ref)
	if err != nil {
		return goalreview.FindingThread{}, err
	}
	if name != project {
		return goalreview.FindingThread{}, fmt.Errorf("finding project must match the bound Kata project")
	}
	truncated := shown.CommentsTruncated != nil && *shown.CommentsTruncated
	return goalreview.NewFindingThread(ref, shown.Issue.UID, n, kata.AnalyzeThread(uuid.Nil(), 0, shown.Issue, shown.Comments, truncated))
}

func validateFindingRequest(req *EnqueueRequest) error {
	if req.RepoPath == "" || req.CustomPrompt != "" || req.Agentic || req.GitRef != "" || req.CommitSHA != "" || req.Branch != "" || req.Since != "" || req.Panel != "" || req.DiffContent != "" || len(req.DirtyFiles) > 0 || req.MinSeverity != "" || req.OutputPrefix != "" || (req.JobType != "" && req.JobType != storage.JobTypeGoalReview) {
		return fmt.Errorf("goal review requires repo_path and rejects commit selectors, panels, custom prompts and agentic inputs")
	}
	if req.HoldSynthesis || req.ReviewPrompt != "" {
		return fmt.Errorf("goal review rejects hold_synthesis and review_prompt")
	}
	return validateSuppliedReviewSettings(req)
}

// captureGoalFinding freezes the artifacts and graph before adding the selected thread.
func (s *Server) captureGoalFinding(ctx context.Context, req EnqueueRequest) (goalreview.Snapshot, error) {
	root, err := gitrepo.Root(ctx, req.RepoPath)
	if err != nil {
		return goalreview.Snapshot{}, err
	}
	repoConfig, err := config.LoadRepoConfig(root)
	if err != nil {
		return goalreview.Snapshot{}, err
	}
	selection, err := goalreview.Select(repoConfig, req.SpecFile, req.PlanFile)
	if err != nil {
		return goalreview.Snapshot{}, err
	}
	snapshot, err := goalreview.Capture(ctx, root, selection, kata.NewFromConfig(root, s.configWatcher.Config()))
	if err != nil {
		return goalreview.Snapshot{}, err
	}
	thread, err := s.goalFindingThread(ctx, root, snapshot.Project, *req.KataFinding)
	if err != nil {
		return goalreview.Snapshot{}, err
	}
	return snapshot.WithFindingThread(thread), nil
}
