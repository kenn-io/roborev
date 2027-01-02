package cipoll

import (
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

type CiPanelMemberConfig struct {
	config.ResolvedMember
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
		if err := config.ValidateModelSpec("acp."+configName, acpCfg.Model); err != nil {
			return nil, err
		}
		if snapshot == nil {
			snapshot = make(config.ACPAgentConfigs)
		}
		snapshot[configName] = acpCfg
	}
	return snapshot, nil
}
