package cli

import (
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

// ApplyModelForAgent resolves the correct model for the selected agent
// and applies it. When the selected agent is the configured backup (not
// the preferred primary), the backup model is used instead of the
// primary model. Returns the agent with the model applied (if any) and
// the resolved model string.
func ApplyModelForAgent(
	a agent.Agent,
	preferredAgent string,
	backupAgentName string,
	cliModel string,
	repoPath string,
	cfg *config.Config,
	workflow string,
	reasoning string,
) (agent.Agent, string) {
	resolution := agent.WorkflowConfig{
		RepoPath:       repoPath,
		GlobalConfig:   cfg,
		Workflow:       workflow,
		Reasoning:      reasoning,
		PreferredAgent: preferredAgent,
		BackupAgent:    backupAgentName,
	}
	model := resolution.ModelForSelectedAgent(a.Name(), cliModel)

	if model != "" {
		a = a.WithModel(model)
	}
	return a, model
}

func ApplyCodexReviewSettings(a agent.Agent, repoPath string, cfg *config.Config) agent.Agent {
	a = agent.WithCodexSkillsDisabled(a, config.ResolveDisableCodexReviewSkills(repoPath, cfg))
	return agent.WithCodexUserConfigIgnored(a, config.ResolveIgnoreCodexReviewUserConfig(repoPath, cfg))
}
