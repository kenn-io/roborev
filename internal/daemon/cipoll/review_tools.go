package cipoll

import (
	"fmt"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

// validateMemberTools checks that each strict member's agent and backup can
// enforce its policy before any member job is enqueued.
func validateMemberTools(members []config.ResolvedMember, repoCfg *config.RepoConfig, cfg *config.Config) error {
	for _, m := range members {
		// Members with fallbacks already had all targets checked by ResolvePanelMemberExecution.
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
