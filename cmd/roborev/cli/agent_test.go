package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestApplyModelForAgent_EmptyModelPreservesAgentDefault(t *testing.T) {
	t.Cleanup(testutil.MockExecutable(t, "codex", 0))

	a, err := agent.Get("codex")
	require.NoError(t, err, "agent.Get: %v")

	a = a.WithModel("o3")

	result, _ := ApplyModelForAgent(a, "codex", "", "", "", nil, "review", "standard")

	codexAgent, ok := result.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Equal(t, "o3", codexAgent.Model, "agent model should remain %q, got %q", "o3", codexAgent.Model)
}

func TestApplyModelForAgent_SameAgentPrimaryAndBackup(t *testing.T) {
	t.Cleanup(testutil.MockExecutable(t, "codex", 0))

	a, err := agent.Get("codex")
	require.NoError(t, err, "agent.Get: %v")

	cfg := &config.Config{
		ReviewModel:       "primary-model",
		ReviewBackupModel: "backup-model",
	}

	result, model := ApplyModelForAgent(a, "codex", "codex", "", "", cfg, "review", "standard")

	codexAgent, ok := result.(*agent.CodexAgent)
	assert.True(t, ok)

	assert.Equal(t, "primary-model", model)
	assert.Equal(t, "primary-model", codexAgent.Model, "expected agent model %q, got %q", "primary-model", codexAgent.Model)
}

func TestApplyModelForAgentFallbackUsesDefaultModelForActualAgent(t *testing.T) {
	a, err := agent.Get("codex")
	require.NoError(t, err, "agent.Get: %v")

	cfg := &config.Config{
		DefaultAgent: "codex",
		DefaultModel: "gpt-5.4",
		ReviewAgent:  "claude",
	}

	result, model := ApplyModelForAgent(a, "claude", "", "", "", cfg, "review", "standard")

	codexAgent, ok := result.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Equal(t, "gpt-5.4", model)
	assert.Equal(t, "gpt-5.4", codexAgent.Model)
}
