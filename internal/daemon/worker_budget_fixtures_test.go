package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
)

func configureUnpricedBudgetRouting(t *testing.T, tc *workerTestContext) (*config.Config, time.Time) {
	t.Helper()
	for _, name := range []string{"codex", "gemini"} {
		original, err := agent.Get(name)
		require.NoError(t, err)
		agent.Register(&jobtest.BudgetRecordingAgent{NameValue: name})
		t.Cleanup(func() { agent.Register(original) })
	}
	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 100, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	tc.reconfigurePool(cfg)
	now := time.Now().UTC()
	tc.Pool.BudgetRouter.Now = func() time.Time { return now }
	selected, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "gemini", selected.Name())
	return cfg, now
}
