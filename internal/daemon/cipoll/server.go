package cipoll

import (
	"context"
	"log"
	"strings"
	"uuid"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

func FindCompatibleReusableSession(
	ctx context.Context,
	db *storage.DB,
	repoPath, targetSHA string,
	opts storage.EnqueueOpts,
	repoCfg *config.RepoConfig,
	rawRepoCfg map[string]any,
	globalCfg *config.Config,
	experiment *storage.ExperimentAssignmentInput,
	ciPRNumber int,
) (string, string, *uuid.UUID) {
	// A resumed agent session may retain the caller's cwd. Isolated committed
	// reviews always start fresh; dirty and CI session policies are unchanged.
	committedReview := opts.JobType == "" || opts.JobType == storage.JobTypeReview || opts.JobType == storage.JobTypeRange
	if committedReview && opts.Source != storage.JobSourceCI && opts.CIBaseBranch == "" &&
		opts.GitRef != "dirty" && opts.DiffContent == "" &&
		config.ResolveIsolateReviewsFromConfig(repoCfg, globalCfg) {
		return "", "", nil
	}
	if !config.ResolveReuseReviewSessionFromConfig(repoCfg, globalCfg) ||
		opts.Branch == "" || targetSHA == "" ||
		opts.PanelRole == storage.PanelRoleSynthesis ||
		!agent.SupportsSessionResume(opts.Agent) {
		return "", "", nil
	}
	resolvedAgent, err := agent.GetPreferredOrBackupWithConfigFromConfig(repoCfg, opts.Agent, globalCfg)
	if err != nil {
		return "", "", nil
	}
	wantedSessionCLI := reviewplan.SessionCLIForAgent(resolvedAgent)
	machineID, err := db.GetMachineID()
	if err != nil || machineID == uuid.Nil() {
		return "", "", nil
	}
	candidates, err := db.FindCompatibleReusableSessionCandidates(storage.ReusableSessionQuery{
		RepoID:                opts.RepoID,
		Branch:                opts.Branch,
		Source:                opts.Source,
		Agent:                 opts.Agent,
		Model:                 opts.Model,
		Provider:              opts.Provider,
		Reasoning:             opts.Reasoning,
		ReviewType:            opts.ReviewType,
		WorktreePath:          opts.WorktreePath,
		PanelName:             opts.PanelName,
		PanelMemberName:       opts.PanelMemberName,
		PanelMemberConfigJSON: opts.PanelMemberConfigJSON,
		SourceMachineID:       machineID,
		SessionCLI:            wantedSessionCLI,
		CIPRNumber:            ciPRNumber,
		Experiment:            experiment,
		Limit: config.ResolveReuseReviewSessionLookbackFromConfig(
			repoCfg, rawRepoCfg, globalCfg,
		),
	})
	if err != nil {
		log.Printf("enqueue: lookup compatible reusable session failed for repo=%d agent=%q: %v", opts.RepoID, opts.Agent, err)
		return "", "", nil
	}
	const maxSessionReuseDistance = 50
	for _, candidate := range candidates {
		candidateSHA := strings.TrimSpace(candidate.ReusableSessionTarget)
		if candidateSHA == "" {
			continue
		}
		isAncestor, err := gitrepo.IsAncestor(ctx, repoPath, candidateSHA, targetSHA)
		if err != nil || !isAncestor {
			continue
		}
		commitsSinceCandidate, err := git.GetRangeCommitsCtx(ctx, repoPath, candidateSHA+".."+targetSHA)
		if err != nil || len(commitsSinceCandidate) > maxSessionReuseDistance {
			continue
		}
		return candidate.SessionID, candidate.SessionCLI, candidate.UUID
	}
	return "", "", nil
}
