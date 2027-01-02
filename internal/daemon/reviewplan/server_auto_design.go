package reviewplan

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/review/autotype"
	"go.kenn.io/roborev/internal/storage"
)

func ResolveDesignFollowUpAgentFromConfig(
	repoCfg *config.RepoConfig,
	cfg *config.Config,
	reasoning string,
	modelOverride string,
) (string, string) {
	resolution, err := agent.ResolveWorkflowConfigFromConfig(
		"", repoCfg, cfg, "design", reasoning)
	if err != nil || resolution.PreferredAgent == "" {
		designAgent, designModel := config.DesignAgentFromConfig(repoCfg, cfg)
		if modelOverride != "" {
			designModel = modelOverride
		}
		return agent.StorageNameFromConfig(designAgent, repoCfg, cfg), designModel
	}
	primary := resolution.PreferredAgent
	strictDesignAgent := config.HasWorkflowAgentOverrideFromConfig(
		repoCfg, cfg, "design", reasoning,
	) ||
		strings.TrimSpace(resolution.BackupAgent) != ""
	var chosen agent.Agent
	if strictDesignAgent {
		chosen, err = agent.GetPreferredOrBackupWithConfigFromConfig(
			repoCfg, primary, cfg, resolution.BackupAgent,
		)
	} else {
		chosen, err = agent.GetAvailableWithConfigFromConfig(repoCfg, primary, cfg)
	}
	if err != nil {
		// Nothing installed — fall back to the primary name anyway so
		// the row has a readable agent value, even if the worker will
		// error. Better than persisting the sentinel.
		return agent.StorageNameFromConfig(primary, repoCfg, cfg),
			resolution.ModelForSelectedAgent(primary, modelOverride)
	}
	chosenName := agent.StorageNameFromConfig(chosen.Name(), repoCfg, cfg)
	return chosenName, resolution.ModelForSelectedAgent(chosenName, modelOverride)
}

// Classifier jobs have their own job type, so resolve the subject by ref.
func AutoDesignInput(ctx context.Context, job *storage.ReviewJob) (autotype.Input, error) {
	in := autotype.Input{RepoPath: job.RepoPath, GitRef: job.GitRef}
	if job.GitRef == "dirty" {
		in.Diff = events.DerefString(job.DiffContent)
		in.ChangedFiles = job.DirtyFiles
		return in, nil
	}
	var err error
	if git.IsRange(job.GitRef) {
		in.Diff, err = git.GetRangeDiffCtx(ctx, job.RepoPath, job.GitRef)
		if commits, e := git.GetRangeCommitsCtx(ctx, job.RepoPath, job.GitRef); e == nil && len(commits) == 1 {
			in.Message = ClassifierCommitMessage(ctx, job.RepoPath, commits[0], "")
		}
	} else {
		in.Message = ClassifierCommitMessage(ctx, job.RepoPath, job.GitRef, job.CommitSubject)
		in.Diff, err = git.GetDiffCtx(ctx, job.RepoPath, job.GitRef)
	}
	files, pathErr := git.DiffPathsCtx(ctx, job.RepoPath, job.GitRef, nil)
	in.ChangedFiles = files
	return in, errors.Join(err, pathErr)
}
