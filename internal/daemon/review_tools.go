package daemon

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/storage"
)

// currentReviewSettings resolves the settings a review job's type has now.
// Only code reviews carry settings; goal reviews have their own rules.
func currentReviewSettings(job storage.ReviewJob, repoCfg *config.RepoConfig, cfg *config.Config) (config.ReviewSettings, error) {
	if !job.IsReviewJob() || job.IsGoalReviewJob() || job.Source == storage.JobSourceRebuttal {
		return config.ReviewSettings{}, nil
	}
	return config.ResolveReviewSettings(job.ReviewType, nil, job.IsDirtyJob(), repoCfg, cfg)
}

// currentReviewTools resolves the tool policy a review job's type has now.
func currentReviewTools(job storage.ReviewJob, repoCfg *config.RepoConfig, cfg *config.Config) (*config.ReviewToolPolicy, error) {
	settings, err := currentReviewSettings(job, repoCfg, cfg)
	return settings.Tools, err
}

// reviewJobSettings uses frozen settings for panel members, experiment arms,
// and supplied settings, including on reruns. Other reviews load current type
// settings, except goal, rebuttal, dirty built-in, and legacy prebuilt CI jobs.
func reviewJobSettings(ctx context.Context, job *storage.ReviewJob, configRepoPath string, cfg *config.Config) (config.ReviewSettings, error) {
	var settings config.ReviewSettings
	if !job.IsReviewJob() {
		return settings, nil
	}
	if job.PanelMemberConfigJSON != "" {
		if events.HasSuppliedReviewSettings(job) {
			var snapshot suppliedReviewSnapshot
			if err := json.Unmarshal([]byte(job.PanelMemberConfigJSON), &snapshot); err != nil {
				return settings, fmt.Errorf("decode supplied review settings: %w", err)
			}
			settings = config.ReviewSettings{
				Tools:           snapshot.Tools,
				BinaryEvidence:  snapshot.BinaryEvidence,
				ExcludePatterns: snapshot.ExcludePatterns,
			}
		} else if err := json.Unmarshal([]byte(job.PanelMemberConfigJSON), &settings); err != nil {
			return settings, fmt.Errorf("decode frozen review settings: %w", err)
		}
		if job.IsDirtyJob() && config.IsBuiltInReviewType(job.ReviewType) {
			settings.BinaryEvidence = false
		}
		var err error
		settings.Tools, err = config.CanonicalReviewToolPolicy(settings.Tools)
		return settings, err
	}
	if job.IsGoalReviewJob() || job.Source == storage.JobSourceRebuttal ||
		(config.IsBuiltInReviewType(job.ReviewType) &&
			(job.IsDirtyJob() || (job.IsCIReview() && job.PromptPrebuilt && job.Prompt != ""))) {
		return settings, nil
	}
	var repoCfg *config.RepoConfig
	var err error
	if job.IsCIReview() {
		var source ciRepoConfigSource
		source, err = loadCIRepoConfigContext(ctx, configRepoPath)
		repoCfg = source.Config
		if config.IsConfigParseError(err) {
			// Match CI prompt building, which reviews with global config.
			repoCfg, err = nil, nil
		}
	} else {
		repoCfg, err = config.LoadRepoConfig(configRepoPath)
	}
	if err != nil {
		return settings, fmt.Errorf("load review settings: %w", err)
	}
	return currentReviewSettings(*job, repoCfg, cfg)
}

// ReviewJobTools returns the tool policy a review job runs under, or nil when
// it has none.
func ReviewJobTools(ctx context.Context, job *storage.ReviewJob, configRepoPath string, cfg *config.Config) (*config.ReviewToolPolicy, error) {
	settings, err := reviewJobSettings(ctx, job, configRepoPath, cfg)
	return settings.Tools, err
}

// validateMemberTools checks that each strict member's agent and backup can
// enforce its policy before any member job is enqueued.
func validateMemberTools(members []config.ResolvedMember, repoCfg *config.RepoConfig, cfg *config.Config) error {
	for _, m := range members {
		// Members with fallbacks already had all targets checked by resolvePanelMemberExecution.
		if m.Tools == nil || len(m.Fallbacks) > 0 {
			continue
		}
		selected, err := agent.GetPreferredOrBackupWithConfigFromConfig(repoCfg, m.Agent, cfg)
		if err == nil {
			err = agent.ValidateReviewToolSelection(m.Tools, selected, false)
		}
		if err == nil {
			err = agent.ValidateReviewToolBackup(m.Tools, agent.WorkflowConfig{
				RepoConfig: repoCfg, GlobalConfig: cfg, BackupAgent: m.BackupAgent,
			}, selected.Name())
		}
		if err != nil {
			return fmt.Errorf("panel member %q: %w", m.Name, err)
		}
	}
	return nil
}

func reviewJobExcludes(ctx context.Context, job *storage.ReviewJob, settings config.ReviewSettings, configRepoPath string, cfg *config.Config) []string {
	if events.HasSuppliedReviewSettings(job) {
		return settings.ExcludePatterns
	}
	return config.ResolveExcludePatterns(ctx, configRepoPath, cfg, job.ReviewType)
}
