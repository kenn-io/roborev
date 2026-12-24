package daemon

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

type ciPanelMemberConfig struct {
	config.ResolvedMember
	ACP config.ACPAgentConfigs `json:"acp,omitempty"`
}

type ciACPExecutionConfig struct {
	ACP config.ACPAgentConfigs `json:"acp,omitempty"`
}

func snapshotACPExecutionConfig(
	repoCfg *config.RepoConfig,
	cfg *config.Config,
	fallbacks []config.FallbackTarget, names ...string,
) (config.ACPAgentConfigs, error) {
	effective := config.ResolveACPAgentConfigsFromConfig(repoCfg, cfg)
	var snapshot config.ACPAgentConfigs
	for _, target := range fallbacks {
		names = append(names, target.Agent)
	}
	for _, name := range names {
		canonicalName := strings.TrimSpace(name)
		configName := agent.ACPConfigName(canonicalName)
		if configName == "" {
			continue
		}
		acpCfg, ok := effective[configName]
		if !ok {
			return nil, fmt.Errorf("ACP agent %q is not configured", canonicalName)
		}
		if snapshot == nil {
			snapshot = make(config.ACPAgentConfigs)
		}
		snapshot[configName] = acpCfg
	}
	return snapshot, nil
}

func ciACPRepoConfig(job *storage.ReviewJob) (*config.RepoConfig, bool, error) {
	if job == nil || !job.IsCIReview() || job.PanelMemberConfigJSON == "" {
		return nil, false, nil
	}
	var snapshot ciACPExecutionConfig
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
	if agent.CanonicalName(job.Agent) == "codex" && job.Provider != "" {
		return agent.GetAvailableExactWithConfig(job.RepoPath, job.Agent, cfg)
	}
	if hasSuppliedReviewSettings(job) {
		return agent.GetPreferredOrBackupWithConfigFromConfig(nil, job.Agent, cfg, backups...)
	}
	repoCfg, snapshotted, err := ciACPRepoConfig(job)
	if err != nil {
		return nil, err
	}
	if snapshotted {
		return agent.GetPreferredOrBackupWithConfigFromConfig(
			repoCfg, job.Agent, cfg, backups...,
		)
	}
	return agent.GetPreferredOrBackupWithConfig(
		GoalReviewConfigRepoPath(job), job.Agent, cfg, backups...,
	)
}

func resolveReviewJobAgent(job *storage.ReviewJob, cfg *config.Config) (agent.Agent, error) {
	return resolveConfiguredJobAgent(job, cfg)
}
