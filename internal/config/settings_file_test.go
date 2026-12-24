package config

import (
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
		{"equals in agent name", "[budget.agent_costs]\n\"acp.review=fast\" = 12 # price\n", BudgetConfig{AgentCosts: BudgetAgentCosts{"acp.review=fast": 15}}, []string{"\"acp.review=fast\" = 15 # price"}, nil, false},
		{"missing tables", "[other]\nvalue = 7\n", BudgetConfig{DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 12}}, []string{"[other]\nvalue = 7", "[budget]"}, nil, false},
		{"implicit parent", "max_workers = 9\nreview_agent = 'codex'\n# costs\n[budget.agent_costs]\ncodex = 12 # keep\n[other]\nvalue = 7\n", BudgetConfig{Enabled: true, DailyLimitCents: 100, AgentCosts: BudgetAgentCosts{"codex": 15}}, []string{"# costs\n[budget.agent_costs]", "codex = 15 # keep", "[other]\nvalue = 7"}, nil, true},
		{"cost table before budget", "[budget.agent_costs]\ncodex = 3\n[budget]\nenabled = false\n", BudgetConfig{AgentCosts: BudgetAgentCosts{"codex": 3, "gemini": 5}}, []string{"codex = 3", "gemini = 5"}, nil, false},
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
				assert.Contains(t, string(data), "[budget]")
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

func TestUpdateGlobalFieldsBudgetFormats(t *testing.T) {
	for _, tc := range []struct{ name, original, preserved string }{
		{"block", "[budget]\nenabled = false # keep\nfuture_option = 'keep'\n[budget.agent_costs]\ncodex = 12\n", "future_option = 'keep'"},
		{"dotted", "budget.enabled = false # keep\nbudget.future_option = 'keep'\nbudget.agent_costs.codex = 12\n", "budget.future_option = 'keep'"},
		{"inline", "budget = { enabled = false, future_option = 'keep', agent_costs = { codex = 12 } } # keep\n", "future_option = 'keep'"},
		{"mixed", "[budget]\nenabled = false # keep\nfuture_option = 'keep'\nagent_costs = { codex = 12 }\n", "future_option = 'keep'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			budget := BudgetConfig{Enabled: true, DailyLimitCents: 100, ReserveFloorCents: 20, AgentCosts: BudgetAgentCosts{"other": 5}}
			require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget, "prompt_retention_days": 30}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), tc.preserved)
			assert.Contains(t, string(data), "# keep")
			cfg, err := LoadGlobalClientFrom(path)
			require.NoError(t, err)
			assert.Equal(t, budget, cfg.Budget)
			assert.Equal(t, 30, cfg.PromptRetentionDays)
		})
	}
}

func TestUpdateGlobalFieldsBudgetAlias(t *testing.T) {
	for _, tc := range []struct{ name, original, alias, future string }{
		{"block", "[budget]\nfuture_option = 'keep'\n[budget.agent_costs]\nclaude = 12 # keep\ncodex = 5\n", "claude = 15 # keep", "future_option = 'keep'"},
		{"dotted", "budget.future_option = 'keep'\nbudget.agent_costs.claude = 12 # keep\nbudget.agent_costs.codex = 5\n", "budget.agent_costs.claude = 15 # keep", "budget.future_option = 'keep'"},
		{"inline", "budget = { future_option = 'keep', agent_costs = { claude = 12, codex = 5 } }\n", "claude = 15", "future_option = 'keep'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			budget := BudgetConfig{AgentCosts: BudgetAgentCosts{"claude-code": 15, "codex": 5}}
			require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), tc.alias)
			assert.Contains(t, string(data), tc.future)
			assert.NotContains(t, string(data), "claude-code")
			delete(budget.AgentCosts, "claude-code")
			require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
			cfg, err := LoadGlobalClientFrom(path)
			require.NoError(t, err)
			assert.Equal(t, BudgetAgentCosts{"codex": 5}, cfg.Budget.AgentCosts)
		})
	}
}

func TestUpdateGlobalFieldsPreservesUnchangedPrice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "[budget]\ndaily_limit_cents = 200\n[budget.agent_costs]\nclaude = 1_000 # keep\ncodex = 5\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	budget := BudgetConfig{DailyLimitCents: 300, AgentCosts: BudgetAgentCosts{"claude-code": 1000, "codex": 6}}
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"budget": budget}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "claude = 1_000 # keep")
	assert.Contains(t, string(data), "codex = 6")
}

func TestUpdateGlobalFieldsGuidelinesEndingInComment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "review_guidelines = '''\nKeep this\n# final line'''\n[other]\nvalue = 1\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.NoError(t, UpdateGlobalFields(path, map[string]any{"prompt_retention_days": 30}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), original)
	cfg, err := LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, 30, cfg.PromptRetentionDays)
}

func TestUpdateRepoFieldInheritsWorktreeConfig(t *testing.T) {
	const original = "# inherited\nagent = 'codex'\nfuture = 1\n"
	main, wt := newIgnoredConfigWorktree(t, original)
	path := filepath.Join(wt, ".roborev.toml")
	require.NoError(t, UpdateRepoField(path, &RepoConfig{DisplayName: "worktree"}, "display_name"))
	local, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "display_name = 'worktree'\n# inherited\nagent = 'codex'\nfuture = 1\n", string(local))
	source, err := os.ReadFile(filepath.Join(main, ".roborev.toml"))
	require.NoError(t, err)
	assert.Equal(t, original, string(source))
}

func TestEditRepoFieldACPNames(t *testing.T) {
	const first = "[acp.Bot]\ncommand = 'first'\n[acp.bot]\n"
	for _, existing := range []string{"command = 'second'\n", ""} {
		data, err := editField[RepoConfig]([]byte(first+existing), "acp.bot.command", "changed")
		require.NoError(t, err)
		assert.Equal(t, first+"command = 'changed'\n", string(data))
	}
}

func TestUpdateRepoFieldAmbiguousAgent(t *testing.T) {
	const original = "AGENT = 'codex'\nagent = 'claude-code'\n"
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	err := UpdateRepoField(path, &RepoConfig{Agent: "test"}, "agent")
	require.ErrorContains(t, err, "AGENT")
	require.ErrorContains(t, err, "agent")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestEditRepoFieldClearAuthor(t *testing.T) {
	data, err := editField[RepoConfig]([]byte("fix_commit_author = 'Local <local@example.com>'\n"), "fix_commit_author", "")
	require.NoError(t, err)
	cfg, raw, err := parseRepoConfig(data)
	require.NoError(t, err)
	author, err := resolveFixCommitAuthor(cfg, &Config{FixCommitAuthor: "Global <global@example.com>"}, raw, nil)
	require.NoError(t, err)
	assert.Empty(t, author)
	assert.True(t, IsKeyInTOMLFile(raw, "fix_commit_author"))
}

func TestEditRepoFieldLeadingComments(t *testing.T) {
	for _, tc := range []struct{ header, rest string }{
		{"", "# about future table\n[future]\n"},
		{"# file\n", "\n# about future table\n[future]\n"},
		{"", "# first\n# second\nfuture = true\n"},
		{"# file\n# policy\n", ""},
	} {
		data, err := editField[RepoConfig]([]byte(tc.header+tc.rest), "agent", "test")
		require.NoError(t, err)
		assert.Equal(t, tc.header+"agent = 'test'\n"+tc.rest, string(data))
	}

	const rest = "# about future table\n[future]\n"
	data, err := editField[RepoConfig]([]byte("[acp.bot]\n"+rest), "acp.bot.command", "test")
	require.NoError(t, err)
	assert.Equal(t, "[acp.bot]\ncommand = 'test'\n"+rest, string(data))
}

func TestUpdateGlobalFieldSecretChildren(t *testing.T) {
	const key = "search.embeddings.api_key"
	cfg := &Config{}
	require.NoError(t, SetConfigValue(cfg, key, `{ env = "NEW" }`))
	for _, original := range []string{"[search.embeddings.api_key]\nenv = 'OLD'\n", "[search.embeddings]\napi_key.env = 'OLD'\n"} {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
		require.ErrorContains(t, UpdateGlobalField(path, cfg, key), "would overwrite "+key)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, string(got))
	}
}

func TestUpdateGlobalFieldClearInlineCost(t *testing.T) {
	for _, tc := range []struct{ original, want string }{
		{"[budget]\nagent_costs = { codex = 5, gemini = 3 } # keep\n", "[budget]\nagent_costs = { gemini = 3 } # keep\n"},
		{"[budget]\nagent_costs = { gemini = 3, codex = 5 }\n", "[budget]\nagent_costs = { gemini = 3 }\n"},
		{"budget = { enabled = false }\n", "budget = { enabled = false }\n"},
	} {
		t.Run(tc.original, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			require.NoError(t, UpdateGlobalField(path, &Config{}, "budget.agent_costs.codex"))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

func TestUpdateFieldFollowsSymlink(t *testing.T) {
	for _, name := range []string{"config.toml", ".roborev.toml"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			target := filepath.Join(dir, "shared.toml")
			require.NoError(t, os.WriteFile(target, []byte("# shared\nreview_agent = 'codex'\n"), 0o600))
			if err := os.Symlink("shared.toml", path); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			if name == "config.toml" {
				require.NoError(t, UpdateGlobalField(path, &Config{ReviewAgent: "gemini"}, "review_agent"))
			} else {
				require.NoError(t, UpdateRepoField(path, &RepoConfig{ReviewAgent: "gemini"}, "review_agent"))
			}
			link, err := os.Readlink(path)
			require.NoError(t, err)
			assert.Equal(t, "shared.toml", link)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Contains(t, string(data), "gemini")
			assert.Contains(t, string(data), "# shared")
		})
	}
}
