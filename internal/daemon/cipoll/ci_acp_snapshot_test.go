package cipoll

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestSnapshotACPExecutionConfigRejectsCredentialedDefaultModel(t *testing.T) {
	cfg := &config.Config{
		ACP: config.ACPAgentConfigs{
			"bad-primary": {
				Command: "acp-agent",
				Model:   "sonnet@https://user:acpsecret1@proxy.example",
			},
			"bad-fallback": {
				Command: "acp-agent",
				Model:   "https://user:acpsecret2@proxy.example",
			},
			"good": {
				Command: "acp-agent",
				Model:   "sonnet@https://proxy.example:8443",
			},
		},
	}

	_, err := snapshotACPExecutionConfig(nil, cfg, nil, "acp.bad-primary")
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "acpsecret1")

	_, err = snapshotACPExecutionConfig(
		nil, cfg,
		[]config.FallbackTarget{{Agent: "acp.bad-fallback"}},
		"acp.good",
	)
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "acpsecret2")

	snap, err := snapshotACPExecutionConfig(nil, cfg, nil, "acp.good")
	require.NoError(t, err)
	assert.Equal(t, "sonnet@https://proxy.example:8443", snap["good"].Model)
}
