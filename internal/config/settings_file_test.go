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
	for _, tc := range []struct {
		name, original     string
		budget             BudgetConfig
		contains, excludes []string
		implicit           bool
	}{
		{"existing tables", "\"budget.enabled\" = 'keep'\n[budget]\nenabled = false # keep\n[budget.agent_costs]\n\"acp.reviewer\" = 12 # price\ncodex = 7\n[other]\nvalues = [{ x = 1 }, { x = 2 }]\n", BudgetConfig{Enabled: true, DailyLimitCents: 500, AgentCosts: BudgetAgentCosts{"acp.reviewer": 15, "gemini": 5}}, []string{"\"budget.enabled\" = 'keep'", "enabled = true # keep", "\"acp.reviewer\" = 15 # price", "values = [{ x = 1 }, { x = 2 }]"}, []string{"codex = 7"}, false},
		{"missing tables", "[other]\nvalue = 7\n", BudgetConfig{DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 12}}, []string{"[other]\nvalue = 7", "[budget]", "[budget.agent_costs]"}, nil, false},
		{"implicit parent", "max_workers = 9\nreview_agent = 'codex'\n# costs\n[budget.agent_costs]\ncodex = 12 # keep\n[other]\nvalue = 7\n", BudgetConfig{Enabled: true, DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 15}}, []string{"# costs\n[budget.agent_costs]", "codex = 15 # keep", "[other]\nvalue = 7"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": tc.budget}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for _, text := range tc.contains {
				assert.Contains(t, string(data), text)
			}
			for _, text := range tc.excludes {
				assert.NotContains(t, string(data), text)
			}
			cfg, err := LoadGlobalClientFrom(path)
			require.NoError(t, err)
			assert.Equal(t, tc.budget, cfg.Budget)
			if tc.implicit {
				assert.Less(t, bytes.Index(data, []byte("[budget]")), bytes.Index(data, []byte("[budget.agent_costs]")))
				assert.Equal(t, 9, cfg.MaxWorkers)
				assert.Equal(t, "codex", cfg.ReviewAgent)
				tc.budget.DailyLimitCents = 200
				require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": tc.budget}))
				cfg, err = LoadGlobalClientFrom(path)
				require.NoError(t, err)
				assert.Equal(t, tc.budget, cfg.Budget)
			}
		})
	}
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
