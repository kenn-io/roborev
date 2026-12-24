package reviewplan

import (
	"go.kenn.io/roborev/internal/config"
)

type CiACPExecutionConfig struct {
	ACP config.ACPAgentConfigs `json:"acp,omitempty"`
}
