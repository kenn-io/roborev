package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateGlobalFieldsPreservesUnownedTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# Keep this policy\nreview_agent = 'codex' # selected agent\nfuture_option = 'kept'\n\n[future_section]\nvalue = 7\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"review_agent": "claude-code"}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "# Keep this policy")
	assert.Contains(t, string(data), "# selected agent")
	assert.Contains(t, string(data), "future_option = 'kept'")
	assert.Contains(t, string(data), "[future_section]\nvalue = 7")
	assert.NotContains(t, string(data), "default_backup_agent")
	assert.NotContains(t, string(data), "auto_close_passing_reviews")
}

func TestUpdateGlobalFieldsPreservesArrayComments(t *testing.T) {
	for _, tc := range []struct{ name, original, comment string }{
		{"comment", "exclude_patterns = [\n  'old/**', # retain this comment\n  'tag#file',\n]\n", "# retain this comment"},
		{"hash in value", "exclude_patterns = ['tag#file']\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			err := UpdateGlobalFields(path, map[string]any{"exclude_patterns": []string{"old/**", "tag#file", "new/**"}})
			require.NoError(t, err)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			if tc.comment != "" {
				assert.Contains(t, string(after), tc.comment)
			}
			cfg, err := LoadGlobalClientFrom(path)
			require.NoError(t, err)
			assert.Equal(t, []string{"old/**", "tag#file", "new/**"}, cfg.ExcludePatterns)
		})
	}
}

func TestUpdateGlobalFieldsPreservesDottedUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "review_agent.future = 'keep'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	err := UpdateGlobalFields(path, map[string]any{"review_agent": "codex"})
	require.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
}

func TestUpdateGlobalFieldsBudgetBlockTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "\"budget.enabled\" = 'keep'\n[budget]\nenabled = false # keep\n[budget.agent_costs]\n\"acp.reviewer\" = 12 # price\ncodex = 7\n[other]\nvalues = [{ x = 1 }, { x = 2 }]\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	budget := BudgetConfig{Enabled: true, DailyLimitCents: 500, AgentCosts: BudgetAgentCosts{"acp.reviewer": 15, "gemini": 5}}
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget, "max_workers": 2}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "\"budget.enabled\" = 'keep'")
	assert.Contains(t, string(data), "enabled = true # keep")
	assert.Contains(t, string(data), "\"acp.reviewer\" = 15 # price")
	assert.Contains(t, string(data), "values = [{ x = 1 }, { x = 2 }]")
	assert.NotContains(t, string(data), "codex = 7")
	cfg, err := LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, budget, cfg.Budget)
}

func TestUpdateGlobalFieldsRejectsUnsupportedBudget(t *testing.T) {
	for _, original := range []string{
		"budget = { enabled = false, extra = [{ a = 1 }, { a = 2 }] }\n",
		"budget.enabled = false\nother = [{ a = 1 }, { a = 2 }]\n",
		"[budget]\nagent_costs = { codex = 1 }\n",
	} {
		t.Run(original, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			require.Error(t, UpdateGlobalFields(path, map[string]any{"budget": BudgetConfig{Enabled: true}}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, original, string(data))
		})
	}
}

func TestUpdateGlobalFieldsAddsBudgetTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[other]\nvalue = 7\n"), 0o600))
	budget := BudgetConfig{DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 12}}
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
	cfg, err := LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, budget, cfg.Budget)
}

func TestUpdateGlobalFieldsBudgetWithImplicitParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "max_workers = 9\nreview_agent = 'codex'\n# costs\n[budget.agent_costs]\ncodex = 12 # keep\n[other]\nvalue = 7\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	budget := BudgetConfig{Enabled: true, DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 15}}
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "[budget]\n")
	assert.Less(t, bytes.Index(data, []byte("[budget]")), bytes.Index(data, []byte("[budget.agent_costs]")))
	assert.Contains(t, string(data), "# costs\n[budget.agent_costs]")
	assert.Contains(t, string(data), "codex = 15 # keep")
	assert.Contains(t, string(data), "[other]\nvalue = 7")
	cfg, err := LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, budget, cfg.Budget)
	assert.Equal(t, 9, cfg.MaxWorkers)
	assert.Equal(t, "codex", cfg.ReviewAgent)
	budget.DailyLimitCents = 200
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
	cfg, err = LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, budget, cfg.Budget)
}
