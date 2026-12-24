package reviewplan

import (
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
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
