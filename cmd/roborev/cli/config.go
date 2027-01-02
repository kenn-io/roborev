package cli

import (
	"fmt"
	"os"
	"sync"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
)

var ConfigWarnings sync.Map

func LoadConfig() (*config.Config, error) {
	cfg, err := config.LoadGlobal()
	if err == nil {
		agent.SetAnthropicAPIKey(cfg.AnthropicAPIKey)
		launch.SetDaemonSecretEnvKeys(cfg.DaemonSecretEnvKeys())
		launch.SetAgentEnvAllowlist(cfg.AgentEnvAllowlist)
		for _, warning := range cfg.DaemonConfigWarnings() {
			message := fmt.Sprintf("Warning: ignoring invalid daemon config %v\n", warning)
			if _, loaded := ConfigWarnings.LoadOrStore(message, struct{}{}); !loaded {
				fmt.Fprint(WarningWriter(os.Stderr), message)
			}
		}
	}
	return cfg, WithHint(err, "fix "+config.GlobalConfigPath()+" and try again")
}
