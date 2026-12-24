package cipoll

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

func TestPanelFallbackValidation(t *testing.T) {
	member := config.ResolvedMember{Name: "custom", Agent: "test", ReviewType: "custom", Fallbacks: []config.FallbackTarget{{Agent: "opencode"}}}
	cfg := config.DefaultConfig()
	_, _, _, _, err := ResolvePanelMemberExecution(member, TargetDescriptor{}, nil, cfg)
	require.ErrorContains(t, err, "opencode")
	_, _, _, _, err = (&CIPoller{}).resolveCIPanelMemberExecution(nil, cfg, member)
	require.ErrorContains(t, err, "opencode")
	require.ErrorIs(t, err, ErrNoCIAgent)
	member.ReviewType = "default"
	require.NoError(t, agent.ValidateMemberFallbacks(member, agent.WorkflowConfig{}))
}

func TestUnavailablePanelPrimaryKeepsFallbackOrder(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CodexCmd = t.TempDir() + "/missing"
	cfg.ReviewBackupModel = "last"
	member := config.ResolvedMember{Name: "bug", Agent: "codex", AgentExplicit: true, Model: "primary", ModelExplicit: true, ReviewType: "default", Fallbacks: []config.FallbackTarget{{Agent: "test", Model: "first"}}}
	for _, backup := range []string{"test", "codex"} {
		cfg.ReviewBackupAgent = backup
		for _, ci := range []bool{false, true} {
			var got, model, last, lastModel string
			var err error
			if ci {
				got, model, last, lastModel, err = (&CIPoller{}).resolveCIPanelMemberExecution(nil, cfg, member)
			} else {
				got, model, last, lastModel, err = ResolvePanelMemberExecution(member, TargetDescriptor{}, nil, cfg)
			}
			require.NoError(t, err)
			assert.Equal(t, "codex", got)
			assert.Equal(t, "primary", model)
			assert.Equal(t, backup, last)
			assert.Equal(t, "last", lastModel)
		}
	}
}

func TestPanelFallbackNoneInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := config.ResolvedMember{Agent: "codex", ReviewType: "default", Fallbacks: []config.FallbackTarget{{Agent: "gemini"}}}
	_, _, _, _, err := ResolvePanelMemberExecution(m, TargetDescriptor{}, nil, config.DefaultConfig())
	require.Error(t, err)
}
