package workerpool

import (
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

func CiACPRepoConfig(job *storage.ReviewJob) (*config.RepoConfig, bool, error) {
	if job == nil || !job.IsCIReview() || job.PanelMemberConfigJSON == "" {
		return nil, false, nil
	}
	var snapshot reviewplan.CiACPExecutionConfig
	if err := json.Unmarshal([]byte(job.PanelMemberConfigJSON), &snapshot); err != nil {
		return nil, false, fmt.Errorf("decode CI ACP execution config: %w", err)
	}
	if len(snapshot.ACP) == 0 {
		return nil, false, nil
	}
	return &config.RepoConfig{ACP: snapshot.ACP}, true, nil
}

func resolveConfiguredJobAgent(
	job *storage.ReviewJob,
	cfg *config.Config,
	backups ...string,
) (agent.Agent, error) {
	if events.HasSuppliedReviewSettings(job) {
		return agent.GetPreferredOrBackupWithConfigFromConfig(nil, job.Agent, cfg, backups...)
	}
	repoCfg, snapshotted, err := CiACPRepoConfig(job)
	if err != nil {
		return nil, err
	}
	if snapshotted {
		return agent.GetPreferredOrBackupWithConfigFromConfig(
			repoCfg, job.Agent, cfg, backups...,
		)
	}
	return agent.GetPreferredOrBackupWithConfig(
		daemonapi.GoalReviewConfigRepoPath(job), job.Agent, cfg, backups...,
	)
}

func ResolveReviewJobAgent(job *storage.ReviewJob, cfg *config.Config) (agent.Agent, error) {
	return resolveConfiguredJobAgent(job, cfg)
}
