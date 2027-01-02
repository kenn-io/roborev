package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.RunIsolatedMain(m))
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, "127.0.0.1:7373", cfg.ServerAddr)
	assert.Equal(t, 4, cfg.MaxWorkers)
	assert.Equal(t, "codex", cfg.DefaultAgent)
	assert.True(t, cfg.MouseEnabled, "Expected MouseEnabled to default to true")
	assert.True(t, cfg.Agent.Codex.DisableReviewSkills, "expected Codex review skills to be disabled by default")
	assert.True(t, cfg.Agent.Codex.IgnoreReviewUserConfig, "expected Codex review user config to be ignored by default")
	assert.Equal(t, "npm:@nqbao/pi-json-schema@0.1.1", cfg.Agent.Pi.JSONSchemaExtension)
	assert.Empty(t, cfg.Cost.Endpoint)
	assert.Equal(t, "10s", cfg.Cost.Timeout)
	assert.Equal(t, 10*time.Second, cfg.Cost.ResolvedTimeout())
	assert.Equal(t, "30m0s", cfg.AgentQuotaCooldown)
	assert.Equal(t, 30*time.Minute, ResolveAgentQuotaCooldown(cfg))
	assert.Empty(t, cfg.GeminiCmd)
}

func TestDataDir(t *testing.T) {
	t.Run("default uses home directory", func(t *testing.T) {
		t.Setenv("ROBOREV_DATA_DIR", "") // DataDir() treats empty the same as unset

		dir := DataDir()
		home, _ := os.UserHomeDir()
		expected := filepath.Join(home, ".roborev")
		assert.Equal(t, expected, dir)
	})

	t.Run("env var overrides default", func(t *testing.T) {
		t.Setenv("ROBOREV_DATA_DIR", "/custom/data/dir")

		dir := DataDir()
		assert.Equal(t, "/custom/data/dir", dir)
	})

	t.Run("GlobalConfigPath uses DataDir", func(t *testing.T) {
		testDir := filepath.Join(os.TempDir(), "roborev-test")
		t.Setenv("ROBOREV_DATA_DIR", testDir)

		path := GlobalConfigPath()
		expected := filepath.Join(testDir, "config.toml")
		assert.Equal(t, expected, path)
	})
}

func decodeRepoConfigMap(t *testing.T, m map[string]string) *RepoConfig {
	t.Helper()
	if len(m) == 0 {
		return nil
	}
	var b strings.Builder
	for k, v := range m {
		fmt.Fprintf(&b, "%s = %q\n", k, v)
	}
	var cfg RepoConfig
	require.NoError(t, tomlv2.Unmarshal([]byte(b.String()), &cfg))
	return &cfg
}

func TestResolveAgent(t *testing.T) {
	cfg := DefaultConfig()

	assert.Equal(t, "claude-code", ResolveAgentFromConfig("claude-code", nil, cfg))
	assert.Equal(t, "codex", ResolveAgentFromConfig("", nil, cfg))
	repo := &RepoConfig{Agent: "claude-code"}
	assert.Equal(t, "claude-code", ResolveAgentFromConfig("", repo, cfg))
	assert.Equal(t, "codex", ResolveAgentFromConfig("codex", repo, cfg))
}

func TestResolveReviewContextCount(t *testing.T) {
	tests := []struct {
		name   string
		repo   *RepoConfig
		global *Config
		want   int
	}{
		{"no configs", nil, nil, DefaultReviewContextCount},
		{"repo unset uses global", &RepoConfig{}, &Config{ReviewContextCount: 7}, 7},
		{"nil repo uses global", nil, &Config{ReviewContextCount: 7}, 7},
		{"global zero disables", &RepoConfig{}, &Config{ReviewContextCount: 0}, 0},
		{"repo zero overrides positive global", &RepoConfig{ReviewContextCount: new(0)}, &Config{ReviewContextCount: 3}, 0},
		{"repo positive overrides global", &RepoConfig{ReviewContextCount: new(10)}, &Config{ReviewContextCount: 3}, 10},
		{"repo set with nil global", &RepoConfig{ReviewContextCount: new(5)}, nil, 5},
		{"negative repo clamps to zero", &RepoConfig{ReviewContextCount: new(-2)}, &Config{ReviewContextCount: 3}, 0},
		{"negative global clamps to zero", &RepoConfig{}, &Config{ReviewContextCount: -1}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveReviewContextCount(tt.repo, tt.global))
		})
	}
}

func TestReviewContextCountFromRepoFile(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want int
	}{
		{"absent inherits global", "agent = \"codex\"\n", 5},
		{"explicit zero disables", "review_context_count = 0\n", 0},
		{"explicit value overrides", "review_context_count = 9\n", 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.toml)
			repoCfg, err := LoadRepoConfig(dir)
			require.NoError(t, err)
			assert.Equal(t, tt.want, ResolveReviewContextCount(repoCfg, &Config{ReviewContextCount: 5}))
		})
	}
}

func TestWriteGlobalFileValidationPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	err := writeGlobalFile(path, []byte("default_agent = ["), true)
	require.ErrorContains(t, err, path)
	assert.NotContains(t, err.Error(), ".roborev-config-")
}

func TestSaveAndLoadGlobal(t *testing.T) {
	testenv.SetDataDir(t)

	cfg := DefaultConfig()
	cfg.DefaultAgent = "claude-code"
	cfg.MaxWorkers = 8
	cfg.TUI.FilterBranch = new(true)
	cfg.MouseEnabled = false
	require.NoError(t, SaveGlobalTo(GlobalConfigPath(), cfg))

	loaded, err := LoadGlobal()
	require.NoError(t, err)
	assert.Equal(t, "claude-code", loaded.DefaultAgent)
	assert.Equal(t, 8, loaded.MaxWorkers)
	assert.Equal(t, new(true), loaded.TUI.FilterBranch)
	assert.False(t, loaded.MouseEnabled, "MouseEnabled should be false after round-trip")
}

func TestLoadGlobalDecodesSections(t *testing.T) {
	cfg := loadGlobalTOML(t, `
default_agent = "codex"
review_guidelines = "Prefer small, focused changes."

[agent.pi]
jsonschemaextension = "/opt/roborev/pi-json-schema/index.ts"
launch_args = ["--extension", "npm:@example/pi-provider"]

[cost]
endpoint = "https://usage.example.test/api/v1/sessions/{session_id}/usage"
timeout = "250ms"

[sync]
enabled = true
postgres_url = "postgres://roborev:pass@localhost:5432/roborev"
interval = "10m"
machine_name = "test-machine"
connect_timeout = "10s"
`)
	assert := assert.New(t)
	assert.Equal("Prefer small, focused changes.", cfg.ReviewGuidelines)
	assert.Equal("/opt/roborev/pi-json-schema/index.ts", cfg.Agent.Pi.JSONSchemaExtension)
	assert.Equal([]string{"--extension", "npm:@example/pi-provider"}, cfg.Agent.Pi.LaunchArgs)
	assert.Equal("https://usage.example.test/api/v1/sessions/{session_id}/usage", cfg.Cost.Endpoint)
	assert.Equal("250ms", cfg.Cost.Timeout)
	assert.Equal(250*time.Millisecond, cfg.Cost.ResolvedTimeout())
	assert.Equal(SyncConfig{
		Enabled:        true,
		PostgresURL:    "postgres://roborev:pass@localhost:5432/roborev",
		Interval:       "10m",
		MachineName:    "test-machine",
		ConnectTimeout: "10s",
	}, cfg.Sync)
}

func TestCostConfigResolvedTimeoutFallsBackToDefault(t *testing.T) {
	tests := []struct {
		name    string
		timeout string
	}{
		{name: "empty", timeout: ""},
		{name: "invalid", timeout: "tomorrow"},
		{name: "zero", timeout: "0"},
		{name: "negative", timeout: "-1s"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := CostConfig{Timeout: tt.timeout}
			assert.Equal(t, 10*time.Second, cfg.ResolvedTimeout())
		})
	}
}

func TestLoadGlobalIgnoresLegacyAutoFilterKeys(t *testing.T) {
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	legacy := "auto_filter_repo = false\nauto_filter_branch = false\n"
	require.NoError(t, os.WriteFile(path, []byte(legacy), 0o644))

	cfg, err := LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Nil(cfg.TUI.FilterRepo)
	assert.Nil(cfg.TUI.FilterBranch)

	require.NoError(t, SaveGlobalTo(path, cfg))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(string(data), "auto_filter_")
	assert.NotContains(string(data), "filter_repo")
	assert.NotContains(string(data), "filter_branch")
}

// If global fix policy loading breaks, autofix agents silently lose the user's
// review-handling policy and fall back to applying every finding.
func TestLoadGlobalConfigWithFixGuidelines(t *testing.T) {
	testenv.SetDataDir(t)
	path := GlobalConfigPath()
	require.NoError(t, os.WriteFile(path, []byte(`fix_guidelines = "Verify findings before editing."`), 0o600))

	cfg, err := LoadGlobal()
	require.NoError(t, err)
	assert.Equal(t, "Verify findings before editing.", cfg.FixGuidelines)
}

// Both repository loaders reject settings that only apply globally.
func TestRepoConfigLoadersRejectGlobalOnlyFixGuidelines(t *testing.T) {
	for key, contents := range map[string]string{
		"fix_guidelines":             `fix_guidelines = "Repo policy"`,
		"ci.check_log_dir":           "[ci]\ncheck_log_dir = \"/logs\"\n",
		"ci.check_model":             "[ci]\ncheck_model = \"high\"\n",
		"ci.label_model":             "[ci]\nlabel_model = \"high\"\n",
		"ci.check_reasoning":         "[ci]\ncheck_reasoning = \"high\"\n",
		"ci.label_reasoning":         "[ci]\nlabel_reasoning = \"high\"\n",
		"ci.complete_merged_reviews": "[ci]\ncomplete_merged_reviews = true\n",
		"ci.sandbox_reviews":         "[ci]\nsandbox_reviews = true\n",
	} {
		t.Run(key, func(t *testing.T) {
			dir := newCommittedRepo(t, ".roborev.toml", contents)
			for _, loader := range []struct {
				name string
				load func() (*RepoConfig, error)
			}{
				{name: "filesystem", load: func() (*RepoConfig, error) { return LoadRepoConfig(dir) }},
				{name: "git ref", load: func() (*RepoConfig, error) { return LoadRepoConfigFromRef(dir, "HEAD") }},
			} {
				t.Run(loader.name, func(t *testing.T) {
					_, err := loader.load()
					require.ErrorContains(t, err, key)
					assert.ErrorContains(t, err, "global-only")
				})
			}
		})
	}
}

func TestLoadRepoConfigDecodesKeys(t *testing.T) {
	assert := assert.New(t)
	cfg, err := LoadRepoConfig(newTempRepo(t, `
agent = "claude-code"
review_guidelines = """
We are not doing database migrations because there are no production databases yet.
Prefer composition over inheritance.
"""
review_guidelines_supersede_global = true
excluded_branches = ["wip"]
excluded_branch_patterns = ["worktree-agent-*", "release/*"]

[ci]
agents = ["gemini", "claude"]
review_types = ["security", "review"]
reasoning = "standard"

[ci.reviews]
codex = ["security"]
gemini = ["default"]
`))
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal("claude-code", cfg.Agent)
	assert.Contains(cfg.ReviewGuidelines, "database migrations")
	assert.Contains(cfg.ReviewGuidelines, "composition over inheritance")
	assert.True(cfg.ReviewGuidelinesSupersedeGlobal)
	assert.Equal([]string{"wip"}, cfg.ExcludedBranches)
	assert.Equal([]string{"worktree-agent-*", "release/*"}, cfg.ExcludedBranchPatterns)
	assert.Equal([]string{"gemini", "claude"}, cfg.CI.Agents)
	assert.Equal([]string{"security", "review"}, cfg.CI.ReviewTypes)
	assert.Equal("standard", cfg.CI.Reasoning)
	assert.Equal(map[string][]string{"codex": {"security"}, "gemini": {"default"}}, cfg.CI.Reviews)

	unset, err := LoadRepoConfig(newTempRepo(t, `agent = "codex"`))
	require.NoError(t, err)
	require.NotNil(t, unset)
	assert.Empty(unset.ReviewGuidelines)
	assert.Empty(unset.CI.Agents)
	assert.Empty(unset.CI.ReviewTypes)
	assert.Empty(unset.CI.Reasoning)
}

func TestLoadRepoConfigMissing(t *testing.T) {
	tmpDir := t.TempDir()

	// Test loading from directory with no config file
	cfg, err := LoadRepoConfig(tmpDir)
	require.NoError(t, err, "LoadRepoConfig failed")
	assert.Nil(t, cfg)
}

// TestLoadRepoConfigWorktreeFallback verifies that a .roborev.toml living only
// in the main checkout (e.g. gitignored, so absent from a linked worktree's
// working tree) is still loaded when LoadRepoConfig is called against the
// worktree directory.
func TestLoadRepoConfigWorktreeFallback(t *testing.T) {
	_, wt := newIgnoredConfigWorktree(t, `agent = "claude-code"`)
	require.NoFileExists(t, filepath.Join(wt, ".roborev.toml"))

	cfg, err := LoadRepoConfig(wt)
	require.NoError(t, err)
	require.NotNil(t, cfg, "expected fallback to main checkout config")
	assert.Equal(t, "claude-code", cfg.Agent)
}

// TestLoadRepoConfigWorktreeNoFallbackForTracked verifies that a tracked
// .roborev.toml in the main checkout is NOT inherited by a worktree on a
// branch that lacks it. A tracked file is branch-specific, so the worktree's
// own absence must win.
func TestLoadRepoConfigWorktreeNoFallbackForTracked(t *testing.T) {
	main := newCommittedRepo(t, "base.txt", "base\n")

	// Create the worktree from a commit that has no .roborev.toml, then add a
	// tracked .roborev.toml only on the main checkout's branch.
	wt := filepath.Join(t.TempDir(), "wt")
	execGit(t, main, "worktree", "add", "-b", "feature", wt, "HEAD")

	writeRepoConfigStr(t, main, `agent = "claude-code"`)
	execGit(t, main, "add", ".roborev.toml")
	execGit(t, main, "commit", "-m", "add config on main")
	require.NoFileExists(t, filepath.Join(wt, ".roborev.toml"))

	cfg, err := LoadRepoConfig(wt)
	require.NoError(t, err)
	assert.Nil(t, cfg, "tracked main config must not leak into a worktree on a branch that lacks it")
}

// TestLoadRepoConfigWorktreeLocalWins verifies that a worktree's own
// .roborev.toml takes precedence over the main checkout's config.
func TestLoadRepoConfigWorktreeLocalWins(t *testing.T) {
	_, wt := newIgnoredConfigWorktree(t, `agent = "codex"`)
	writeRepoConfigStr(t, wt, `agent = "gemini"`)

	cfg, err := LoadRepoConfig(wt)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "gemini", cfg.Agent, "worktree-local config should win over main")
}

// TestLoadRepoConfigSymlink verifies that a .roborev.toml that is a symlink to
// a config file elsewhere is followed and loaded.
func TestLoadRepoConfigSymlink(t *testing.T) {
	target := t.TempDir()
	writeTestFile(t, target, "shared.toml", `agent = "copilot"`)

	repo := t.TempDir()
	require.NoError(t, os.Symlink(
		filepath.Join(target, "shared.toml"),
		filepath.Join(repo, ".roborev.toml"),
	))

	cfg, err := LoadRepoConfig(repo)
	require.NoError(t, err)
	require.NotNil(t, cfg, "expected symlinked config to be loaded")
	assert.Equal(t, "copilot", cfg.Agent)
}

// TestLoadRawRepoWorktreeFallback verifies that raw-config loading (used for
// explicit-key detection) applies the same main-checkout fallback as
// LoadRepoConfig when .roborev.toml exists only in the main checkout.
func TestLoadRawRepoWorktreeFallback(t *testing.T) {
	_, wt := newIgnoredConfigWorktree(t, "reuse_review_session_lookback = 5\n")

	raw, err := LoadRawRepo(wt)
	require.NoError(t, err)
	require.NotNil(t, raw, "expected raw config to fall back to main checkout")
	assert.True(t, IsKeyInTOMLFile(raw, "reuse_review_session_lookback"),
		"explicit key should be detected via the main-checkout fallback")
}

func TestSaveRepoConfigWorktreePreservesInheritedExplicitFixCommitClears(t *testing.T) {
	_, wt := newIgnoredConfigWorktree(t, "fix_commit_author = \"\"\nfix_commit_co_authored_by = []\n")

	repoCfg, err := LoadRepoConfig(wt)
	require.NoError(t, err)
	require.NotNil(t, repoCfg)
	repoCfg.DisplayName = "worktree"
	err = SaveRepoConfigTo(filepath.Join(wt, ".roborev.toml"), repoCfg)
	require.NoError(t, err)

	rawLocal, err := LoadRawTOML(filepath.Join(wt, ".roborev.toml"))
	require.NoError(t, err)
	assert.True(t, IsKeyInTOMLFile(rawLocal, "fix_commit_author"))
	assert.True(t, IsKeyInTOMLFile(rawLocal, "fix_commit_co_authored_by"))

	got, err := ResolveFixCommitMetadata(wt, &Config{
		FixCommitAuthor:       "Global User <global@example.com>",
		FixCommitCoAuthoredBy: []string{"Global Bot <bot@example.com>"},
	})
	require.NoError(t, err)
	assert.Equal(t, FixCommitMetadata{}, got)
}

func TestResolveJobTimeout(t *testing.T) {
	tests := []struct {
		name         string
		repoConfig   string
		globalConfig *Config
		want         int
	}{
		{
			name: "default when no config",
			want: 30,
		},
		{
			name:         "default when global config has zero",
			globalConfig: &Config{JobTimeoutMinutes: 0},
			want:         30,
		},
		{
			name:         "negative global config falls through to default",
			globalConfig: &Config{JobTimeoutMinutes: -10},
			want:         30,
		},
		{
			name:         "global config takes precedence over default",
			globalConfig: &Config{JobTimeoutMinutes: 45},
			want:         45,
		},
		{
			name:         "repo config takes precedence over global",
			repoConfig:   `job_timeout_minutes = 15`,
			globalConfig: &Config{JobTimeoutMinutes: 45},
			want:         15,
		},
		{
			name:         "repo config zero falls through to global",
			repoConfig:   `job_timeout_minutes = 0`,
			globalConfig: &Config{JobTimeoutMinutes: 45},
			want:         45,
		},
		{
			name:         "repo config negative falls through to global",
			repoConfig:   `job_timeout_minutes = -5`,
			globalConfig: &Config{JobTimeoutMinutes: 45},
			want:         45,
		},
		{
			name:         "repo config without timeout falls through to global",
			repoConfig:   `agent = "codex"`,
			globalConfig: &Config{JobTimeoutMinutes: 60},
			want:         60,
		},
		{
			name:         "malformed repo config falls through to global",
			repoConfig:   `this is not valid toml {{{`,
			globalConfig: &Config{JobTimeoutMinutes: 45},
			want:         45,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := newTempRepo(t, tt.repoConfig)
			got := ResolveJobTimeout(tmpDir, tt.globalConfig)
			assert.Equal(t, tt.want, got, "ResolveJobTimeout() = %v, want %v", got, tt.want)
		})
	}
}

func TestResolveAgentQuotaCooldown(t *testing.T) {
	tests := []struct {
		name         string
		globalConfig *Config
		want         time.Duration
	}{
		{name: "default when no config", want: 30 * time.Minute},
		{name: "default when global config has empty value", globalConfig: &Config{AgentQuotaCooldown: ""}, want: 30 * time.Minute},
		{name: "default when global config is invalid", globalConfig: &Config{AgentQuotaCooldown: "soon"}, want: 30 * time.Minute},
		{name: "default when global config is non-positive", globalConfig: &Config{AgentQuotaCooldown: "-1m"}, want: 30 * time.Minute},
		{name: "global config takes precedence over default", globalConfig: &Config{AgentQuotaCooldown: "5m"}, want: 5 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveAgentQuotaCooldown(tt.globalConfig)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveRepoOverridableBools(t *testing.T) {
	for _, r := range []struct {
		key     string
		resolve func(repoPath string, globalCfg *Config) bool
		global  func(bool) *Config
	}{
		{"auto_close_passing_reviews", ResolveAutoClosePassingReviews, func(v bool) *Config { return &Config{AutoClosePassingReviews: v} }},
		{"show_classify_jobs", ResolveShowClassifyJobs, func(v bool) *Config { return &Config{ShowClassifyJobs: v} }},
	} {
		t.Run(r.key, func(t *testing.T) {
			assert := assert.New(t)
			assert.False(r.resolve(t.TempDir(), nil), "default")
			assert.True(r.resolve(t.TempDir(), r.global(true)), "global enabled")
			assert.True(r.resolve(newTempRepo(t, r.key+" = true"), r.global(false)), "repo overrides global to true")
			assert.False(r.resolve(newTempRepo(t, r.key+" = false"), r.global(true)), "repo overrides global to false")
		})
	}
}

func TestResolveReasoning(t *testing.T) {
	type resolverFunc func(explicit string, dir string, globalCfg *Config) (string, error)

	runTests := func(t *testing.T, name string, fn resolverFunc, configKey, defaultVal, repoVal string) {
		t.Run(name, func(t *testing.T) {
			tests := []struct {
				testName     string
				explicit     string
				repoConfig   string
				globalConfig string
				want         string
				wantErr      bool
			}{
				{"default when no config", "", "", "", defaultVal, false},
				{"global config when explicit and repo empty", "", "", fmt.Sprintf(`%s = "%s"`, configKey, repoVal), repoVal, false},
				{"repo config when explicit empty", "", fmt.Sprintf(`%s = "%s"`, configKey, repoVal), "", repoVal, false},
				{"repo config overrides global config", "", fmt.Sprintf(`%s = "%s"`, configKey, repoVal), fmt.Sprintf(`%s = "%s"`, configKey, defaultVal), repoVal, false},
				{"explicit overrides repo config", "fast", fmt.Sprintf(`%s = "%s"`, configKey, repoVal), fmt.Sprintf(`%s = "%s"`, configKey, defaultVal), "fast", false},
				{"explicit normalization", "FAST", "", "", "fast", false},
				{"explicit with valid repo config but no reasoning override", "fast", "# valid config", "", "fast", false},
				{"explicit bypasses malformed repo config", "fast", fmt.Sprintf(`%s = [`, configKey), "", "fast", false},
				{"explicit does not bypass invalid repo config", "fast", fmt.Sprintf(`%s = "invalid"`, configKey), "", "", true},
				{"invalid explicit", "unknown", "", "", "", true},
				{"invalid repo config", "", fmt.Sprintf(`%s = "invalid"`, configKey), "", "", true},
				{"malformed repo config does not fall back to global", "", fmt.Sprintf(`%s = [`, configKey), fmt.Sprintf(`%s = "%s"`, configKey, repoVal), "", true},
				{"invalid global config", "", "", fmt.Sprintf(`%s = "invalid"`, configKey), "", true},
			}

			for _, tt := range tests {
				t.Run(tt.testName, func(t *testing.T) {
					dataDir := t.TempDir()
					t.Setenv("ROBOREV_DATA_DIR", dataDir)
					if tt.globalConfig != "" {
						err := os.WriteFile(
							filepath.Join(dataDir, "config.toml"),
							[]byte(tt.globalConfig),
							0o644,
						)
						require.NoError(t, err)
					}
					var globalCfg *Config
					if tt.globalConfig != "" {
						cfg, loadErr := LoadGlobalFrom(filepath.Join(dataDir, "config.toml"))
						require.NoError(t, loadErr)
						globalCfg = cfg
					}
					tmpDir := newTempRepo(t, tt.repoConfig)
					got, err := fn(tt.explicit, tmpDir, globalCfg)
					assert.Equal(t, tt.wantErr, err != nil, "error = %v, wantErr %v", err, tt.wantErr)
					assert.False(t, !tt.wantErr && got != tt.want, "got %q, want %q", got, tt.want)
				})
			}
		})
	}

	runTests(t, "Review", ResolveReviewReasoning, "review_reasoning", "thorough", "standard")
	runTests(t, "Fix", ResolveFixReasoning, "fix_reasoning", "standard", "thorough")
}

func TestFixEmptyReasoningSelectsStandardAgent(t *testing.T) {
	// End-to-end: empty --reasoning resolves to "standard" via ResolveFixReasoning,
	// then ResolveAgentForWorkflow selects fix_agent_standard over fix_agent.
	tmpDir := t.TempDir()
	writeRepoConfig(t, tmpDir, M{
		"fix_agent":          "codex",
		"fix_agent_standard": "claude",
		"fix_agent_fast":     "gemini",
	})

	reasoning, err := ResolveFixReasoning("", tmpDir, nil)
	require.NoError(t, err, "ResolveFixReasoning")
	require.Equal(t, "standard", reasoning)

	agent := ResolveAgentForWorkflow("", tmpDir, nil, "fix", reasoning)
	assert.Equal(t, "claude", agent)

	repoCfg, err := LoadRepoConfig(tmpDir)
	require.NoError(t, err)
	model := ResolveModelForWorkflowFromConfig("", repoCfg, nil, "fix", reasoning)
	assert.Empty(t, model)
}

func TestIsBranchExcluded(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		branch     string
		want       bool
	}{
		{
			name:   "no config file",
			branch: "main",
			want:   false,
		},
		{
			name:       "empty excluded_branches",
			repoConfig: `agent = "codex"`,
			branch:     "main",
			want:       false,
		},
		{
			name:       "branch is excluded (wip)",
			repoConfig: `excluded_branches = ["wip", "scratch", "test-branch"]`,
			branch:     "wip",
			want:       true,
		},
		{
			name:       "branch is excluded (scratch)",
			repoConfig: `excluded_branches = ["wip", "scratch", "test-branch"]`,
			branch:     "scratch",
			want:       true,
		},
		{
			name:       "branch is excluded (test-branch)",
			repoConfig: `excluded_branches = ["wip", "scratch", "test-branch"]`,
			branch:     "test-branch",
			want:       true,
		},
		{
			name:       "branch is not excluded",
			repoConfig: `excluded_branches = ["wip", "scratch"]`,
			branch:     "main",
			want:       false,
		},
		{
			name:       "branch is not excluded (feature/foo)",
			repoConfig: `excluded_branches = ["wip", "scratch"]`,
			branch:     "feature/foo",
			want:       false,
		},
		{
			name:       "exact match required (prefix mismatch)",
			repoConfig: `excluded_branches = ["wip"]`,
			branch:     "wip-feature",
			want:       false,
		},
		{
			name:       "exact match required (suffix mismatch)",
			repoConfig: `excluded_branches = ["wip"]`,
			branch:     "my-wip",
			want:       false,
		},
		{
			name:       "branch patterns do not change exact matching",
			repoConfig: `excluded_branch_patterns = ["wip-*"]`,
			branch:     "wip-feature",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := newTempRepo(t, tt.repoConfig)
			// For "no config file", we just don't write anything.

			assert.Equal(t, tt.want, IsBranchExcluded(tmpDir, tt.branch))
		})
	}
}

func TestResolveExcludePatterns(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		global     []string
		reviewType string
		want       []string
	}{
		{name: "no config"},
		{name: "repo only", repoConfig: `exclude_patterns = ["custom.lock", "*.min.js"]`, want: []string{"custom.lock", "*.min.js"}},
		{name: "global only", global: []string{"global.lock"}, want: []string{"global.lock"}},
		{
			name:       "repo patterns come first and duplicates are dropped",
			repoConfig: `exclude_patterns = ["repo.lock"]`, global: []string{"global.lock", "repo.lock"},
			want: []string{"repo.lock", "global.lock"},
		},
		{name: "whitespace-only patterns skipped", global: []string{" ", "keep"}, want: []string{"keep"}},
		{
			name:       "security reviews skip repo patterns",
			repoConfig: `exclude_patterns = ["repo.lock"]`, global: []string{"global.lock"},
			reviewType: "security", want: []string{"global.lock"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.repoConfig)
			var cfg *Config
			if tt.global != nil {
				cfg = &Config{ExcludePatterns: tt.global}
			}
			assert.Equal(t, tt.want, ResolveExcludePatterns(t.Context(), dir, cfg, tt.reviewType))
			assert.Equal(t, tt.want, ResolveExcludePatternsLocal(dir, cfg, tt.reviewType), "working-tree config")
		})
	}
}

func TestResolveACPAgentConfigFromConfigMergesByName(t *testing.T) {
	global := &Config{ACP: ACPAgentConfigs{
		"goose": {Command: "global-goose", Model: "global-model"},
		"foo":   {Command: "foo-acp"},
	}}
	repo := &RepoConfig{ACP: ACPAgentConfigs{
		"goose": {Command: "repo-goose"},
	}}

	goose, ok := ResolveACPAgentConfigFromConfig("goose", repo, global)
	require.True(t, ok)
	assert.Equal(t, "repo-goose", goose.Command)
	assert.Empty(t, goose.Model)

	foo, ok := ResolveACPAgentConfigFromConfig("foo", repo, global)
	require.True(t, ok)
	assert.Equal(t, "foo-acp", foo.Command)

	_, ok = ResolveACPAgentConfigFromConfig("missing", repo, global)
	assert.False(t, ok)
}

func TestResolveACPAgentConfigsFromConfigReturnsIndependentMerge(t *testing.T) {
	global := &Config{ACP: ACPAgentConfigs{
		"goose": {Command: "global-goose"},
		"foo":   {Command: "foo-acp", Args: []string{"serve"}},
	}}
	repo := &RepoConfig{ACP: ACPAgentConfigs{
		"goose": {Command: "repo-goose"},
	}}

	merged := ResolveACPAgentConfigsFromConfig(repo, global)
	assert.Equal(t, ACPAgentConfigs{
		"goose": {Command: "repo-goose"},
		"foo":   {Command: "foo-acp", Args: []string{"serve"}},
	}, merged)

	merged["foo"] = ACPAgentConfig{Command: "changed"}
	assert.Equal(t, "foo-acp", global.ACP["foo"].Command)
	merged = ResolveACPAgentConfigsFromConfig(repo, global)
	merged["foo"].Args[0] = "changed"
	assert.Equal(t, "serve", global.ACP["foo"].Args[0])
}

func TestLoadConfigRejectsLegacyACPShapeWithMigrationHint(t *testing.T) {
	legacy := []byte("[acp]\nname = \"goose\"\ncommand = \"goose\"\n")

	globalPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(globalPath, legacy, 0o600))
	_, err := LoadGlobalFrom(globalPath)
	require.ErrorContains(t, err, "move it to [acp.goose]")

	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), legacy, 0o644))
	_, err = LoadRepoConfig(repo)
	require.ErrorContains(t, err, "move it to [acp.goose]")
}

func TestLoadGlobalNamedACPAgent(t *testing.T) {
	cfg := loadGlobalTOML(t, `
fix_agent = "acp.goose"

[acp.goose]
command = "goose"
args = ["acp"]
model = "configured-model"
`)
	assert.Equal(t, "acp.goose", cfg.FixAgent)
	goose, ok := ResolveACPAgentConfigFromConfig("goose", nil, cfg)
	require.True(t, ok)
	assert.Equal(t, "goose", goose.Command)
	assert.Equal(t, []string{"acp"}, goose.Args)
	assert.Equal(t, "configured-model", goose.Model)
}

func TestLoadGlobalNamedACPAgentCanShareBuiltInName(t *testing.T) {
	cfg := loadGlobalTOML(t, `
fix_agent = "acp.grok"

[acp.grok]
command = "grok"
args = ["agent", "--always-approve", "stdio"]
`)
	assert.Equal(t, "acp.grok", cfg.FixAgent)
	grok, ok := ResolveACPAgentConfigFromConfig("acp.grok", nil, cfg)
	require.True(t, ok)
	assert.Equal(t, "grok", grok.Command)
	assert.Equal(t, []string{"agent", "--always-approve", "stdio"}, grok.Args)
}

func TestLoadConfigRejectsInvalidNamedACPAgents(t *testing.T) {
	tests := []struct {
		name      string
		toml      string
		wantError string
	}{
		{name: "empty name", toml: "[acp.\"\"]\ncommand = \"goose\"\n", wantError: "empty ACP agent name"},
		{name: "missing command", toml: "[acp.goose]\nargs = [\"acp\"]\n", wantError: "requires a command"},
		{name: "dotted name", toml: "[acp.\"foo.bar\"]\ncommand = \"foo-acp\"\n", wantError: "must not contain dots"},
		{name: "bare custom reference", toml: "fix_agent = \"goose\"\n", wantError: `must use "acp.goose"`},
		{name: "bare nested panel reference", toml: "[review.subagents.only]\nagent = \"goose\"\n", wantError: `must use "acp.goose"`},
		{name: "bare CI agent reference", toml: "[ci]\nagents = [\"goose\"]\n", wantError: `must use "acp.goose"`},
		{name: "bare CI reviews key", toml: "[ci.reviews]\ngoose = [\"default\"]\n", wantError: `must use "acp.goose"`},
	}

	for _, scope := range []string{"global", "repository"} {
		for _, tc := range tests {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.toml")
				if scope == "repository" {
					path = filepath.Join(dir, ".roborev.toml")
				}
				require.NoError(t, os.WriteFile(path, []byte(tc.toml), 0o600))

				var err error
				if scope == "global" {
					_, err = LoadGlobalFrom(path)
				} else {
					_, err = LoadRepoConfig(dir)
				}
				require.ErrorContains(t, err, tc.wantError)
			})
		}
	}
}

func TestIsCommitMessageExcluded(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		message    string
		want       bool
	}{
		{
			name:    "no config file",
			message: "fix: update handler",
			want:    false,
		},
		{
			name:       "empty excluded_commit_patterns",
			repoConfig: `agent = "codex"`,
			message:    "fix: update handler",
			want:       false,
		},
		{
			name:       "message matches pattern",
			repoConfig: `excluded_commit_patterns = ["[skip review]"]`,
			message:    "wip: quick fix [skip review]",
			want:       true,
		},
		{
			name:       "message matches one of several patterns",
			repoConfig: `excluded_commit_patterns = ["[skip review]", "[wip]", "[no review]"]`,
			message:    "checkpoint [wip]",
			want:       true,
		},
		{
			name:       "message does not match",
			repoConfig: `excluded_commit_patterns = ["[skip review]", "[wip]"]`,
			message:    "feat: add new endpoint",
			want:       false,
		},
		{
			name:       "case insensitive match",
			repoConfig: `excluded_commit_patterns = ["[Skip Review]"]`,
			message:    "wip: quick fix [SKIP REVIEW]",
			want:       true,
		},
		{
			name:       "pattern in body not just subject",
			repoConfig: `excluded_commit_patterns = ["[skip review]"]`,
			message:    "feat: add feature\n\nsome details [skip review]",
			want:       true,
		},
		{
			name:       "empty pattern is ignored",
			repoConfig: `excluded_commit_patterns = [""]`,
			message:    "any commit message",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := newTempRepo(t, tt.repoConfig)
			got := IsCommitMessageExcluded(tmpDir, tt.message)
			assert.Equal(t, tt.want, got, "IsCommitMessageExcluded(%q) = %v, want %v", tt.message, got, tt.want)
		})
	}
}

func TestAllCommitMessagesExcluded(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		messages   []string
		want       bool
	}{
		{
			name:     "empty messages returns false",
			messages: nil,
			want:     false,
		},
		{
			name:       "all match",
			repoConfig: `excluded_commit_patterns = ["[wip]"]`,
			messages: []string{
				"[wip] checkpoint 1",
				"[wip] checkpoint 2",
			},
			want: true,
		},
		{
			name:       "one does not match",
			repoConfig: `excluded_commit_patterns = ["[wip]"]`,
			messages: []string{
				"[wip] checkpoint",
				"feat: real work",
			},
			want: false,
		},
		{
			name:     "no config file",
			messages: []string{"[wip] anything"},
			want:     false,
		},
		{
			name:       "no patterns configured",
			repoConfig: `agent = "codex"`,
			messages:   []string{"[wip] anything"},
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := newTempRepo(t, tt.repoConfig)
			got := AllCommitMessagesExcluded(tmpDir, tt.messages)
			assert.Equal(t, tt.want, got, "AllCommitMessagesExcluded() = %v, want %v", got, tt.want)
		})
	}
}

func TestSyncConfigPostgresURLExpanded(t *testing.T) {
	t.Setenv("TEST_PG_PASS", "secret123")
	t.Setenv("NONEXISTENT_VAR", "")
	for _, tt := range []struct{ name, url, want string }{
		{"empty URL returns empty", "", ""},
		{"URL without env vars unchanged", "postgres://user:pass@localhost:5432/db", "postgres://user:pass@localhost:5432/db"},
		{"URL with env var is expanded", "postgres://user:${TEST_PG_PASS}@localhost:5432/db", "postgres://user:secret123@localhost:5432/db"},
		{"missing env var becomes empty", "postgres://user:${NONEXISTENT_VAR}@localhost:5432/db", "postgres://user:@localhost:5432/db"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := SyncConfig{PostgresURL: tt.url}
			got, err := cfg.PostgresURLExpanded()
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSyncConfigPostgresURLExpandedFileRef(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pg.pw")
	writeSecretFixture(t, pwFile, "s3cr3t\n")

	t.Run("file ref is read and trimmed", func(t *testing.T) {
		cfg := SyncConfig{PostgresURL: "postgres://user:${file:" + pwFile + "}@localhost:5432/db"}
		got, err := cfg.PostgresURLExpanded()
		require.NoError(t, err)
		assert.Equal(t, "postgres://user:s3cr3t@localhost:5432/db", got)
	})

	t.Run("file ref escapes reserved URL characters", func(t *testing.T) {
		reservedPWFile := filepath.Join(dir, "reserved.pw")
		writeSecretFixture(t, reservedPWFile, "p/a#s?s%@word:\n")

		cfg := SyncConfig{PostgresURL: "postgres://user:${file:" + reservedPWFile + "}@localhost:5432/db"}
		expanded, err := cfg.PostgresURLExpanded()
		require.NoError(t, err)
		assert.Equal(t, "postgres://user:p%2Fa%23s%3Fs%25%40word%3A@localhost:5432/db", expanded)

		parsed, err := url.Parse(expanded)
		require.NoError(t, err)
		require.NotNil(t, parsed.User)
		password, present := parsed.User.Password()
		require.True(t, present)
		assert.Equal(t, "p/a#s?s%@word:", password)
	})

	t.Run("file ref and env var expand together", func(t *testing.T) {
		t.Setenv("PG_HOST", "hub.example")
		cfg := SyncConfig{PostgresURL: "postgres://user:${file:" + pwFile + "}@${PG_HOST}:5432/db"}
		got, err := cfg.PostgresURLExpanded()
		require.NoError(t, err)
		assert.Equal(t, "postgres://user:s3cr3t@hub.example:5432/db", got)
	})

	t.Run("missing file ref is an error", func(t *testing.T) {
		cfg := SyncConfig{PostgresURL: "postgres://user:${file:" + filepath.Join(dir, "missing") + "}@localhost:5432/db"}
		got, err := cfg.PostgresURLExpanded()
		require.ErrorContains(t, err, "sync.postgres_url")
		assert.Empty(t, got)
		assert.NotContains(t, err.Error(), dir)
	})

	t.Run("Validate warns when the password file is refused", func(t *testing.T) {
		assertWarns := func(t *testing.T, path string) {
			t.Helper()
			cfg := SyncConfig{Enabled: true, PostgresURL: "postgres://user:${file:" + path + "}@localhost:5432/db"}
			warnings := cfg.Validate()
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "file that cannot be read")
			assert.NotContains(t, warnings[0], path)
		}
		t.Run("missing", func(t *testing.T) {
			assertWarns(t, filepath.Join(dir, "nope"))
		})
		t.Run("world-readable", func(t *testing.T) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs POSIX modes on a file not owned by root")
			}
			shared := filepath.Join(dir, "shared.pw")
			require.NoError(t, os.WriteFile(shared, []byte("s3cr3t"), 0o600))
			require.NoError(t, os.Chmod(shared, 0o644))
			assertWarns(t, shared)
		})
	})

	t.Run("empty file selector is refused", func(t *testing.T) {
		cfg := SyncConfig{Enabled: true, PostgresURL: "postgres://user:${file:}@localhost:5432/db"}
		_, err := cfg.PostgresURLExpanded()
		require.ErrorContains(t, err, "file selector is empty")
		assert.Len(t, cfg.Validate(), 1)
	})

	t.Run("Validate is quiet when the file exists", func(t *testing.T) {
		cfg := SyncConfig{Enabled: true, PostgresURL: "postgres://user:${file:" + pwFile + "}@localhost:5432/db"}
		assert.Empty(t, cfg.Validate())
	})
}

func TestSyncConfigGetRepoDisplayName(t *testing.T) {
	named := &SyncConfig{RepoNames: map[string]string{"git@github.com:org/repo.git": "my-custom-name"}}
	for _, tt := range []struct {
		name     string
		cfg      *SyncConfig
		identity string
		want     string
	}{
		{"nil receiver returns empty", nil, "any", ""},
		{"nil map returns empty", &SyncConfig{}, "any", ""},
		{"missing key returns empty", named, "unknown", ""},
		{"returns configured name", named, "git@github.com:org/repo.git", "my-custom-name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.GetRepoDisplayName(tt.identity))
		})
	}
}

func TestSyncConfigValidate(t *testing.T) {
	t.Setenv("MISSING_VAR", "")
	t.Setenv("TEST_PG_PASS2", "secret")
	for _, tt := range []struct {
		name string
		cfg  SyncConfig
		want string // substring of the single warning; empty means no warnings
	}{
		{"disabled returns no warnings", SyncConfig{Enabled: false}, ""},
		{"enabled without URL warns", SyncConfig{Enabled: true}, "postgres_url is not set"},
		{"valid config no warnings", SyncConfig{Enabled: true, PostgresURL: "postgres://user:pass@localhost:5432/db"}, ""},
		{"unexpanded env var warns", SyncConfig{Enabled: true, PostgresURL: "postgres://user:${MISSING_VAR}@localhost:5432/db"}, "unexpanded"},
		{"expanded env var no warning", SyncConfig{Enabled: true, PostgresURL: "postgres://user:${TEST_PG_PASS2}@localhost:5432/db"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			warnings := tt.cfg.Validate()
			if tt.want == "" {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], tt.want)
		})
	}
}

func TestGetDisplayName(t *testing.T) {
	for _, tt := range []struct{ name, repoConfig, want string }{
		{"no config file", "", ""},
		{"display_name not set", `agent = "codex"`, ""},
		{"display_name is set", `display_name = "My Cool Project"`, "My Cool Project"},
		{"display_name with other config", "agent = \"claude-code\"\ndisplay_name = \"Backend Service\"\nexcluded_branches = [\"wip\"]\n", "Backend Service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GetDisplayName(newTempRepo(t, tt.repoConfig), nil))
		})
	}
}

func TestValidateRoborevID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"valid simple", "my-project", false},
		{"valid with dots", "my.project.name", false},
		{"valid with underscores", "my_project_name", false},
		{"valid with colons", "org:my-project", false},
		{"valid with slashes", "org/repo/name", false},
		{"valid with at", "user@host", false},
		{"valid URL-like", "github.com/user/repo", false},
		{"valid numeric start", "123project", false},
		{"empty", "", true},
		{"whitespace only", "   ", true},
		{"starts with dot", ".hidden", true},
		{"starts with dash", "-invalid", true},
		{"starts with underscore", "_invalid", true},
		{"contains spaces", "my project", true},
		{"contains newline", "my\nproject", true},
		{"too long", strings.Repeat("a", 257), true},
		{"max length", strings.Repeat("a", 256), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errMsg := ValidateRoborevID(tt.id)
			gotErr := errMsg != ""
			assert.Equal(t, tt.wantErr, gotErr, "ValidateRoborevID(%q) error = %q, wantErr = %v", tt.id, errMsg, tt.wantErr)
		})
	}
}

func TestReadRoborevID(t *testing.T) {
	id, err := ReadRoborevID(t.TempDir())
	require.NoError(t, err, "a missing file is not an error")
	assert.Empty(t, id)

	for _, tt := range []struct{ name, content, want string }{
		{"valid file", "my-project\n", "my-project"},
		{"valid file with whitespace", "  my-project  \n\n", "my-project"},
		{"invalid file content", ".invalid-start", ""},
		{"empty file", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, dir, ".roborev-id", tt.content)
			id, err := ReadRoborevID(dir)
			assert.Equal(t, tt.want == "", err != nil, "error: %v", err)
			assert.Equal(t, tt.want, id)
		})
	}
}

func TestResolveRepoIdentity(t *testing.T) {
	const origin = "https://github.com/user/repo.git"
	remote := func(url string) func(repoPath, remoteName string) string {
		return func(string, string) string { return url }
	}
	for _, tt := range []struct {
		name   string
		idFile string
		remote func(repoPath, remoteName string) string
		want   string // empty means local://<repo path>
	}{
		{"uses roborev-id when present", "my-custom-id", remote(origin), "my-custom-id"},
		{"falls back to git remote when no roborev-id", "", remote(origin), origin},
		{"falls back to local path when no remote", "", remote(""), ""},
		{"falls back to local path when nil and no git remote", "", nil, ""},
		{"skips invalid roborev-id and uses remote", ".invalid", remote(origin), origin},
		{"strips credentials from remote URL", "", remote("https://user:token@github.com/org/repo.git"), "https://github.com/org/repo.git"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.idFile != "" {
				writeTestFile(t, dir, ".roborev-id", tt.idFile)
			}
			want := tt.want
			if want == "" {
				want = "local://" + dir
			}
			assert.Equal(t, want, ResolveRepoIdentity(dir, tt.remote))
		})
	}

	t.Run("uses default git.GetRemoteURL when getRemoteURL is nil", func(t *testing.T) {
		dir := t.TempDir()
		execGit(t, dir, "init")
		execGit(t, dir, "remote", "add", "origin", "https://github.com/test/repo.git")
		assert.Equal(t, "https://github.com/test/repo.git", ResolveRepoIdentity(dir, nil))
	})
}

func TestResolveModel(t *testing.T) {
	tests := []struct {
		name         string
		explicit     string
		repo         *RepoConfig
		globalConfig *Config
		want         string
	}{
		{
			name:         "explicit model takes precedence",
			explicit:     "explicit-model",
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "explicit-model",
		},
		{
			name:         "explicit with whitespace is trimmed",
			explicit:     "  explicit-model  ",
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "explicit-model",
		},
		{
			name:         "empty explicit falls back to repo config",
			explicit:     "",
			repo:         &RepoConfig{Model: "repo-model"},
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "repo-model",
		},
		{
			name: "repo config with whitespace is trimmed",
			repo: &RepoConfig{Model: "  repo-model  "},
			want: "repo-model",
		},
		{
			name:         "no repo config falls back to global config",
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "global-model",
		},
		{
			name:         "global config with whitespace is trimmed",
			globalConfig: &Config{DefaultModel: "  global-model  "},
			want:         "global-model",
		},
		{
			name: "no config returns empty",
			want: "",
		},
		{
			name:         "empty global config returns empty",
			globalConfig: &Config{DefaultModel: ""},
			want:         "",
		},
		{
			name:         "whitespace-only explicit falls through to repo config",
			explicit:     "   ",
			repo:         &RepoConfig{Model: "repo-model"},
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "repo-model",
		},
		{
			name:         "whitespace-only repo config falls through to global",
			repo:         &RepoConfig{Model: "   "},
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "global-model",
		},
		{
			name:         "explicit overrides repo config",
			explicit:     "explicit-model",
			repo:         &RepoConfig{Model: "repo-model"},
			globalConfig: &Config{DefaultModel: "global-model"},
			want:         "explicit-model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveModelFromConfig(tt.explicit, tt.repo, tt.globalConfig)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveMaxPromptSize(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		global     *Config
		want       int
	}{
		{"default when no config", "", nil, DefaultMaxPromptSize},
		{"default when global config has zero", "", &Config{DefaultMaxPromptSize: 0}, DefaultMaxPromptSize},
		{"global config takes precedence over default", "", &Config{DefaultMaxPromptSize: 500 * 1024}, 500 * 1024},
		{"repo config takes precedence over global", `max_prompt_size = 300000`, &Config{DefaultMaxPromptSize: 500 * 1024}, 300000},
		{"repo config zero falls through to global", `max_prompt_size = 0`, &Config{DefaultMaxPromptSize: 500 * 1024}, 500 * 1024},
		{"repo config without max_prompt_size falls through to global", `agent = "codex"`, &Config{DefaultMaxPromptSize: 600 * 1024}, 600 * 1024},
		{"malformed repo config falls through to global", `this is not valid toml {{{`, &Config{DefaultMaxPromptSize: 500 * 1024}, 500 * 1024},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.repoConfig)
			assert.Equal(t, tt.want, ResolveMaxPromptSize(dir, tt.global))
		})
	}
}

func TestResolveSnapshotDir(t *testing.T) {
	tests := []struct {
		name       string
		repoConfig string
		want       string
		wantErr    string
	}{
		{name: "default under repo .roborev", want: DefaultSnapshotDir},
		{name: "repo config override", repoConfig: `snapshot_dir = "var/roborev"`, want: filepath.Join("var", "roborev")},
		{name: "accepts local path", repoConfig: `snapshot_dir = "cache/roborev"`, want: filepath.Join("cache", "roborev")},
		{name: "rejects absolute path", repoConfig: `snapshot_dir = "/tmp/roborev"`, wantErr: "relative path"},
		{name: "rejects parent traversal", repoConfig: `snapshot_dir = "../tmp"`, wantErr: "repo root"},
		{name: "rejects traversal after clean", repoConfig: `snapshot_dir = "tmp/../../tmp"`, wantErr: "repo root"},
		{name: "rejects git dir", repoConfig: `snapshot_dir = ".git/roborev"`, wantErr: ".git"},
		{name: "rejects control characters", repoConfig: "snapshot_dir = \"tmp\\nbad\"", wantErr: "control characters"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoPath := newTempRepo(t, tt.repoConfig)

			dir, err := ResolveSnapshotDir(repoPath)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Empty(t, dir)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(repoPath, tt.want), dir)
		})
	}
}

func TestResolveAgentForWorkflow(t *testing.T) {
	tests := []struct {
		name     string
		cli      string
		repo     map[string]string
		global   *Config
		workflow string
		level    string
		expect   string
	}{
		// Defaults
		{"empty config", "", nil, nil, "review", "fast", "codex"},
		{"global default only", "", nil, &Config{DefaultAgent: "claude"}, "review", "fast", "claude"},

		// Global specificity ladder
		{"global workflow > global default", "", nil, &Config{DefaultAgent: "codex", ReviewAgent: "claude"}, "review", "fast", "claude"},
		{"global level > global workflow", "", nil, &Config{ReviewAgent: "codex", ReviewAgentFast: "claude"}, "review", "fast", "claude"},
		{"global level ignored for wrong level", "", nil, &Config{ReviewAgent: "codex", ReviewAgentFast: "claude"}, "review", "thorough", "codex"},

		// Repo specificity ladder
		{"repo generic only", "", M{"agent": "claude"}, nil, "review", "fast", "claude"},
		{"repo workflow > repo generic", "", M{"agent": "codex", "review_agent": "claude"}, nil, "review", "fast", "claude"},
		{"repo level > repo workflow", "", M{"review_agent": "codex", "review_agent_fast": "claude"}, nil, "review", "fast", "claude"},

		// Layer beats specificity (Option A)
		{"repo generic > global level-specific", "", M{"agent": "claude"}, &Config{ReviewAgentFast: "gemini"}, "review", "fast", "claude"},
		{"repo generic > global workflow-specific", "", M{"agent": "claude"}, &Config{ReviewAgent: "gemini"}, "review", "fast", "claude"},
		{"repo workflow > global level-specific", "", M{"review_agent": "claude"}, &Config{ReviewAgentFast: "gemini"}, "review", "fast", "claude"},

		// CLI wins all
		{"cli > repo level-specific", "droid", M{"review_agent_fast": "claude"}, nil, "review", "fast", "droid"},
		{"cli > everything", "droid", M{"review_agent_fast": "claude"}, &Config{ReviewAgentFast: "gemini"}, "review", "fast", "droid"},

		// Level isolation
		{"fast config ignored for standard", "", M{"review_agent_fast": "claude", "review_agent": "codex"}, nil, "review", "standard", "codex"},
		{"standard config used for standard", "", M{"review_agent_standard": "claude"}, nil, "review", "standard", "claude"},
		{"thorough config used for thorough", "", M{"review_agent_thorough": "claude"}, nil, "review", "thorough", "claude"},

		// Mixed layers
		{"repo workflow + global level (repo wins)", "", M{"review_agent": "claude"}, &Config{ReviewAgentFast: "gemini", ReviewAgentThorough: "droid"}, "review", "fast", "claude"},
		{"global fills gaps repo doesn't set", "", M{"agent": "codex"}, &Config{ReviewAgentFast: "claude"}, "review", "standard", "codex"},

		// Fix workflow
		{"fix uses fix_agent", "", M{"fix_agent": "claude"}, nil, "fix", "fast", "claude"},
		{"fix level-specific", "", M{"fix_agent": "codex", "fix_agent_fast": "claude"}, nil, "fix", "fast", "claude"},
		{"fix falls back to generic agent", "", M{"agent": "claude"}, nil, "fix", "fast", "claude"},
		{"fix falls back to global fix_agent", "", nil, &Config{FixAgent: "claude"}, "fix", "fast", "claude"},
		{"fix global level-specific", "", nil, &Config{FixAgent: "codex", FixAgentFast: "claude"}, "fix", "fast", "claude"},
		{"fix standard level selects fix_agent_standard", "", M{"fix_agent_standard": "claude", "fix_agent": "codex"}, nil, "fix", "standard", "claude"},
		{"fix default reasoning (standard) selects level-specific", "", nil, &Config{FixAgentStandard: "claude", FixAgent: "codex"}, "fix", "standard", "claude"},
		{"fix isolated from review", "", M{"review_agent": "claude"}, &Config{DefaultAgent: "codex"}, "fix", "fast", "codex"},

		// Design workflow
		{"design uses design_agent", "", M{"design_agent": "claude"}, nil, "design", "fast", "claude"},
		{"design level-specific", "", M{"design_agent": "codex", "design_agent_fast": "claude"}, nil, "design", "fast", "claude"},
		{"design falls back to generic agent", "", M{"agent": "claude"}, nil, "design", "fast", "claude"},
		{"design falls back to global design_agent", "", nil, &Config{DesignAgent: "claude"}, "design", "fast", "claude"},
		{"design global level-specific", "", nil, &Config{DesignAgent: "codex", DesignAgentThorough: "claude"}, "design", "thorough", "claude"},
		{"design isolated from review", "", M{"review_agent": "claude"}, &Config{DefaultAgent: "codex"}, "design", "fast", "codex"},
		{"design isolated from security", "", M{"security_agent": "claude"}, &Config{DefaultAgent: "codex"}, "design", "fast", "codex"},

		// Maximum level
		{"maximum repo level-specific", "", M{"review_agent_maximum": "claude"}, nil, "review", "maximum", "claude"},
		{"maximum global level-specific", "", nil, &Config{ReviewAgentMaximum: "claude"}, "review", "maximum", "claude"},
		{"maximum falls back to workflow", "", M{"review_agent": "claude"}, nil, "review", "maximum", "claude"},
		{"maximum falls back to generic", "", M{"agent": "claude"}, nil, "review", "maximum", "claude"},
		{"fix maximum level-specific", "", M{"fix_agent_maximum": "claude"}, nil, "fix", "maximum", "claude"},

		// Medium level
		{"medium repo level-specific", "", M{"review_agent_medium": "claude"}, nil, "review", "medium", "claude"},
		{"medium global level-specific", "", nil, &Config{ReviewAgentMedium: "claude"}, "review", "medium", "claude"},
		{"medium falls back to workflow", "", M{"review_agent": "claude"}, nil, "review", "medium", "claude"},
		{"medium falls back to generic", "", M{"agent": "claude"}, nil, "review", "medium", "claude"},

		// Exact native levels
		{"low repo level-specific", "", M{"review_agent_low": "claude"}, nil, "review", "low", "claude"},
		{"low global level-specific", "", nil, &Config{ReviewAgentLow: "claude"}, "review", "low", "claude"},
		{"high repo level-specific", "", M{"review_agent_high": "claude"}, nil, "review", "high", "claude"},
		{"xhigh global level-specific", "", nil, &Config{ReviewAgentXHigh: "claude"}, "review", "xhigh", "claude"},
		{"max repo level-specific", "", M{"review_agent_max": "claude"}, nil, "review", "max", "claude"},
		{"low falls back to legacy fast key", "", M{"review_agent_fast": "claude"}, nil, "review", "low", "claude"},
		{"high falls back to legacy thorough key", "", nil, &Config{ReviewAgentThorough: "claude"}, "review", "high", "claude"},
		{"xhigh falls back to legacy maximum key", "", M{"review_agent_maximum": "claude"}, nil, "review", "xhigh", "claude"},
		{"max falls back to legacy maximum key", "", nil, &Config{ReviewAgentMaximum: "claude"}, "review", "max", "claude"},
		{"exact key overrides legacy fallback", "", M{"review_agent_low": "droid", "review_agent_fast": "claude"}, nil, "review", "low", "droid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveAgentForWorkflowFromConfig(tt.cli, decodeRepoConfigMap(t, tt.repo), tt.global, tt.workflow, tt.level)
			assert.Equal(t, tt.expect, got)
		})
	}

	t.Run("loads repo config from disk", func(t *testing.T) {
		tmpDir := t.TempDir()
		writeRepoConfig(t, tmpDir, M{"review_agent_fast": "claude"})
		assert.Equal(t, "claude", ResolveAgentForWorkflow("", tmpDir, &Config{ReviewAgentFast: "gemini"}, "review", "fast"))
	})
}

// TestResolveWorkflowAnalyzeOverride covers the generic per-type
// [analyze.<workflow>] override. Review types such as "lookahead" carry no
// bespoke {workflow}_agent/{workflow}_model fields, so they are configured
// entirely through this map.
func TestResolveWorkflowAnalyzeOverride(t *testing.T) {
	assert := assert.New(t)

	lookahead := map[string]AnalyzeConfig{
		"lookahead": {Agent: "claude-code", Model: "sonnet"},
	}

	// Repo [analyze.lookahead] drives the lookahead workflow agent/model.
	repoCfg := &RepoConfig{Analyze: lookahead}
	assert.Equal("claude-code",
		ResolveAgentForWorkflowFromConfig("", repoCfg, nil, "lookahead", "thorough"))
	assert.Equal("sonnet",
		ResolveModelForWorkflowFromConfig("", repoCfg, nil, "lookahead", "thorough"))

	// Global [analyze.lookahead] applies when the repo does not override it.
	globalCfg := &Config{Analyze: lookahead}
	assert.Equal("claude-code",
		ResolveAgentForWorkflowFromConfig("", nil, globalCfg, "lookahead", "thorough"))
	assert.Equal("sonnet",
		ResolveModelForWorkflowFromConfig("", nil, globalCfg, "lookahead", "thorough"))

	// The override is keyed by type and does not leak into other workflows.
	assert.Equal("codex",
		ResolveAgentForWorkflowFromConfig("", repoCfg, nil, "review", "thorough"))
	assert.Empty(
		ResolveModelForWorkflowFromConfig("", repoCfg, nil, "review", "thorough"))

	// CLI still wins over the analyze override.
	assert.Equal("gemini",
		ResolveAgentForWorkflowFromConfig("gemini", repoCfg, nil, "lookahead", "thorough"))

	// A per-type agent pin counts as a strict workflow override.
	assert.True(HasWorkflowAgentOverrideFromConfig(repoCfg, nil, "lookahead", "thorough"))
	assert.False(HasWorkflowAgentOverrideFromConfig(&RepoConfig{}, nil, "lookahead", "thorough"))

	// Dedicated {type}_agent/{type}_model fields win over the analyze map, so a
	// legacy [analyze.security] (intended for `roborev analyze security`) never
	// hijacks a security review configured the legacy way.
	secAnalyze := map[string]AnalyzeConfig{
		"security": {Agent: "claude-code", Model: "sonnet"},
	}
	legacySecurity := &RepoConfig{
		SecurityAgent: "codex",
		SecurityModel: "o3",
		Analyze:       secAnalyze,
	}
	assert.Equal("codex",
		ResolveAgentForWorkflowFromConfig("", legacySecurity, nil, "security", "thorough"))
	assert.Equal("o3",
		ResolveModelForWorkflowFromConfig("", legacySecurity, nil, "security", "thorough"))

	// Native review workflows do not fall back to [analyze.<workflow>] when the
	// dedicated fields are unset; those tables belong to `roborev analyze`.
	for _, workflow := range []string{"security", "design"} {
		repoOnlyAnalyze := &RepoConfig{
			Agent: "repo-default",
			Model: "repo-default-model",
			Analyze: map[string]AnalyzeConfig{
				workflow: {Agent: "analyze-agent", Model: "analyze-model"},
			},
		}
		assert.Equal("repo-default",
			ResolveAgentForWorkflowFromConfig("", repoOnlyAnalyze, nil, workflow, "thorough"))
		assert.Equal("repo-default-model",
			ResolveModelForWorkflowFromConfig("", repoOnlyAnalyze, nil, workflow, "thorough"))
		assert.Empty(
			ResolveWorkflowModelFromConfig(repoOnlyAnalyze, nil, workflow, "thorough"))
		assert.False(
			HasWorkflowAgentOverrideFromConfig(repoOnlyAnalyze, nil, workflow, "thorough"))

		globalOnlyAnalyze := &Config{
			DefaultAgent: "global-default",
			DefaultModel: "global-default-model",
			Analyze: map[string]AnalyzeConfig{
				workflow: {Agent: "analyze-agent", Model: "analyze-model"},
			},
		}
		assert.Equal("global-default",
			ResolveAgentForWorkflowFromConfig("", nil, globalOnlyAnalyze, workflow, "thorough"))
		assert.Equal("global-default-model",
			ResolveModelForWorkflowFromConfig("", nil, globalOnlyAnalyze, workflow, "thorough"))
		assert.Empty(
			ResolveWorkflowModelFromConfig(nil, globalOnlyAnalyze, workflow, "thorough"))
		assert.False(
			HasWorkflowAgentOverrideFromConfig(nil, globalOnlyAnalyze, workflow, "thorough"))
	}
}

func TestHasWorkflowAgentOverrideFromConfig(t *testing.T) {
	tests := []struct {
		name     string
		repo     *RepoConfig
		global   *Config
		workflow string
		level    string
		want     bool
	}{
		{
			name:     "repo generic is not workflow specific",
			repo:     &RepoConfig{Agent: "claude-code"},
			workflow: "review",
			level:    "thorough",
			want:     false,
		},
		{
			name:     "repo generic shadows global workflow",
			repo:     &RepoConfig{Agent: "claude-code"},
			global:   &Config{ReviewAgent: "gemini"},
			workflow: "review",
			level:    "thorough",
			want:     false,
		},
		{
			name:     "repo workflow specific",
			repo:     &RepoConfig{ReviewAgent: "claude-code"},
			workflow: "review",
			level:    "thorough",
			want:     true,
		},
		{
			name:     "repo level specific",
			repo:     &RepoConfig{ReviewAgentThorough: "claude-code"},
			workflow: "review",
			level:    "thorough",
			want:     true,
		},
		{
			name:     "global workflow specific",
			global:   &Config{ReviewAgent: "gemini"},
			workflow: "review",
			level:    "thorough",
			want:     true,
		},
		{
			name:     "global level specific",
			global:   &Config{ReviewAgentThorough: "gemini"},
			workflow: "review",
			level:    "thorough",
			want:     true,
		},
		{
			name:     "global default is not workflow specific",
			global:   &Config{DefaultAgent: "gemini"},
			workflow: "review",
			level:    "thorough",
			want:     false,
		},
		{
			name:     "repo generic shadows global design",
			repo:     &RepoConfig{Agent: "claude-code"},
			global:   &Config{DesignAgent: "gemini"},
			workflow: "design",
			level:    "thorough",
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HasWorkflowAgentOverrideFromConfig(
				tt.repo, tt.global, tt.workflow, tt.level,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveAnalyzeConfig(t *testing.T) {
	tests := []struct {
		name      string
		cliAgent  string
		cliModel  string
		repo      string
		global    *Config
		analysis  string
		fallback  string
		reasoning string
		wantAgent string
		wantModel string
	}{
		{
			name:     "repo analysis table overrides workflow fallback",
			repo:     "[analyze.refactor]\nagent = \"gemini\"\nmodel = \"repo-model\"\n",
			global:   &Config{ReviewAgent: "global-review", ReviewModel: "global-review-model"},
			analysis: "refactor", fallback: "review", reasoning: "standard",
			wantAgent: "gemini", wantModel: "repo-model",
		},
		{
			name:     "global analysis table used when repo lacks entry",
			repo:     "review_agent = \"gemini\"\n",
			global:   &Config{Analyze: map[string]AnalyzeConfig{"refactor": {Agent: "global-agent", Model: "global-model"}}},
			analysis: "refactor", fallback: "review", reasoning: "standard",
			wantAgent: "gemini", wantModel: "global-model",
		},
		{
			name:     "cli agent and model override analysis table",
			cliAgent: "cli-agent", cliModel: "cli-model",
			repo:     "[analyze.refactor]\nagent = \"gemini\"\nmodel = \"repo-model\"\n",
			analysis: "refactor", fallback: "review", reasoning: "standard",
			wantAgent: "cli-agent", wantModel: "cli-model",
		},
		{
			name:     "missing analysis table falls back to workflow",
			repo:     "review_agent = \"gemini\"\nreview_model = \"repo-review-model\"\n",
			analysis: "duplication", fallback: "review", reasoning: "standard",
			wantAgent: "gemini", wantModel: "repo-review-model",
		},
		{
			name:     "security analysis falls back to security workflow",
			repo:     "review_agent = \"gemini\"\nsecurity_agent = \"claude-code\"\n",
			analysis: "security", fallback: "security", reasoning: "standard",
			wantAgent: "claude-code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoPath := newTempRepo(t, tt.repo)

			got, err := ResolveAnalyzeConfig(
				tt.cliAgent, tt.cliModel, "", repoPath, tt.global,
				tt.analysis, tt.fallback, tt.reasoning,
			)
			require.NoError(t, err)

			assert.Equal(t, tt.wantAgent, got.Agent)
			assert.Equal(t, tt.wantModel, got.Model)
		})
	}
	t.Run("analysis defaults precedence", func(t *testing.T) {
		global := &Config{DefaultAgent: "default", AnalyzeAgent: "global-analysis", AnalyzeModel: "global-model", AnalyzeReasoning: "low", Analyze: map[string]AnalyzeConfig{"refactor": {Agent: "global-type", Model: "global-type-model", Reasoning: "medium"}}}
		repo := &RepoConfig{AnalyzeAgent: "repo-analysis", AnalyzeModel: "repo-model", AnalyzeReasoning: "high", Analyze: map[string]AnalyzeConfig{"refactor": {Agent: "repo-type", Model: "repo-type-model", Reasoning: "max"}}}
		got, err := ResolveAnalyzeConfigFromConfig("", "", "", repo, global, "refactor", "review", "")
		require.NoError(t, err)
		assert.Equal(t, AnalyzeConfig{Agent: "repo-type", Model: "repo-type-model", Reasoning: "max"}, got)
		got, err = ResolveAnalyzeConfigFromConfig("", "", "", nil, global, "refactor", "review", "")
		require.NoError(t, err)
		assert.Equal(t, AnalyzeConfig{Agent: "global-type", Model: "global-type-model", Reasoning: "medium"}, got)
		got, err = ResolveAnalyzeConfigFromConfig("", "", "", repo, global, "complexity", "review", "")
		require.NoError(t, err)
		assert.Equal(t, AnalyzeConfig{Agent: "repo-analysis", Model: "repo-model", Reasoning: "high"}, got)
		got, err = ResolveAnalyzeConfigFromConfig("", "", "", nil, global, "complexity", "review", "")
		require.NoError(t, err)
		assert.Equal(t, AnalyzeConfig{Agent: "global-analysis", Model: "global-model", Reasoning: "low"}, got)
		got, err = ResolveAnalyzeConfigFromConfig("", "", "medium", repo, global, "refactor", "review", "")
		require.NoError(t, err)
		assert.Equal(t, AnalyzeConfig{Agent: "repo-type", Model: "repo-type-model", Reasoning: "medium"}, got)
		repo.Analyze, repo.AnalyzeModel, repo.ReviewModel = nil, "", "repo-review-model"
		assert.Empty(t, ResolveAnalyzeModelOverrideFromConfig(repo, global, "refactor", "review", "high"))
		repo.AnalyzeModel = "repo-analysis-model"
		assert.Equal(t, "repo-analysis-model", ResolveAnalyzeModelOverrideFromConfig(repo, global, "refactor", "review", "high"))
	})
}

func TestResolveModelForWorkflow(t *testing.T) {
	tests := []struct {
		name     string
		cli      string
		repo     map[string]string
		global   *Config
		workflow string
		level    string
		expect   string
	}{
		// Defaults (model defaults to empty, not "codex")
		{"empty config", "", nil, nil, "review", "fast", ""},
		{"global default only", "", nil, &Config{DefaultModel: "gpt-4"}, "review", "fast", "gpt-4"},

		// Global specificity ladder
		{"global workflow > global default", "", nil, &Config{DefaultModel: "gpt-4", ReviewModel: "claude-3"}, "review", "fast", "claude-3"},
		{"global level > global workflow", "", nil, &Config{ReviewModel: "gpt-4", ReviewModelFast: "claude-3"}, "review", "fast", "claude-3"},

		// Repo specificity ladder
		{"repo generic only", "", M{"model": "gpt-4"}, nil, "review", "fast", "gpt-4"},
		{"repo workflow > repo generic", "", M{"model": "gpt-4", "review_model": "claude-3"}, nil, "review", "fast", "claude-3"},
		{"repo level > repo workflow", "", M{"review_model": "gpt-4", "review_model_fast": "claude-3"}, nil, "review", "fast", "claude-3"},

		// Layer beats specificity (Option A)
		{"repo generic > global level-specific", "", M{"model": "gpt-4"}, &Config{ReviewModelFast: "claude-3"}, "review", "fast", "gpt-4"},

		// CLI wins all
		{"cli > everything", "o1", M{"review_model_fast": "gpt-4"}, &Config{ReviewModelFast: "claude-3"}, "review", "fast", "o1"},

		// Fix workflow
		{"fix uses fix_model", "", M{"fix_model": "gpt-4"}, nil, "fix", "fast", "gpt-4"},
		{"fix level-specific model", "", M{"fix_model": "gpt-4", "fix_model_fast": "claude-3"}, nil, "fix", "fast", "claude-3"},
		{"fix falls back to generic model", "", M{"model": "gpt-4"}, nil, "fix", "fast", "gpt-4"},
		{"fix isolated from review model", "", M{"review_model": "gpt-4"}, nil, "fix", "fast", ""},

		// Design workflow
		{"design uses design_model", "", M{"design_model": "gpt-4"}, nil, "design", "fast", "gpt-4"},
		{"design level-specific model", "", M{"design_model": "gpt-4", "design_model_fast": "claude-3"}, nil, "design", "fast", "claude-3"},
		{"design falls back to generic model", "", M{"model": "gpt-4"}, nil, "design", "fast", "gpt-4"},
		{"design isolated from review model", "", M{"review_model": "gpt-4"}, nil, "design", "fast", ""},

		// Exact native levels
		{"low repo level-specific", "", M{"review_model_low": "gpt-low"}, nil, "review", "low", "gpt-low"},
		{"high global level-specific", "", nil, &Config{ReviewModelHigh: "gpt-high"}, "review", "high", "gpt-high"},
		{"xhigh repo level-specific", "", M{"review_model_xhigh": "gpt-xhigh"}, nil, "review", "xhigh", "gpt-xhigh"},
		{"max global level-specific", "", nil, &Config{ReviewModelMax: "gpt-max"}, "review", "max", "gpt-max"},
		{"xhigh falls back to legacy maximum key", "", M{"review_model_maximum": "legacy-model"}, nil, "review", "xhigh", "legacy-model"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveModelForWorkflowFromConfig(tt.cli, decodeRepoConfigMap(t, tt.repo), tt.global, tt.workflow, tt.level)
			assert.Equal(t, tt.expect, got)
		})
	}
}

func TestResolveWorkflowModel(t *testing.T) {
	tests := []struct {
		name     string
		repo     map[string]string
		global   *Config
		workflow string
		level    string
		expect   string
	}{
		// Empty config returns empty
		{
			"empty config",
			nil, nil,
			"fix", "fast", "",
		},
		// Skips generic global default_model
		{
			"skips global default_model",
			nil, &Config{DefaultModel: "gpt-5.4"},
			"fix", "fast", "",
		},
		// Skips generic repo model
		{
			"skips repo generic model",
			M{"model": "gpt-5.4"},
			nil,
			"fix", "fast", "",
		},
		// Uses workflow-specific model from global config
		{
			"global fix_model",
			nil, &Config{DefaultModel: "gpt-5.4", FixModel: "gemini-2.5-pro"},
			"fix", "fast", "gemini-2.5-pro",
		},
		// Uses level-specific model from global config
		{
			"global fix_model_fast",
			nil, &Config{DefaultModel: "gpt-5.4", FixModelFast: "gemini-2.5-flash"},
			"fix", "fast", "gemini-2.5-flash",
		},
		// Level-specific beats workflow-level in global
		{
			"global level > global workflow",
			nil, &Config{FixModel: "gpt-4", FixModelFast: "claude-3"},
			"fix", "fast", "claude-3",
		},
		// Uses workflow-specific model from repo config
		{
			"repo fix_model",
			M{"model": "gpt-5.4", "fix_model": "gemini-2.5-pro"},
			nil,
			"fix", "fast", "gemini-2.5-pro",
		},
		// Uses level-specific model from repo config
		{
			"repo fix_model_fast",
			M{"fix_model_fast": "claude-3"},
			nil,
			"fix", "fast", "claude-3",
		},
		// Repo beats global for workflow-specific
		{
			"repo workflow > global workflow",
			M{"fix_model": "repo-model"},
			&Config{FixModel: "global-model"},
			"fix", "fast", "repo-model",
		},
		// Review workflow isolation
		{
			"review workflow uses review_model",
			M{"fix_model": "fix-only", "review_model": "review-only"},
			nil,
			"review", "standard", "review-only",
		},
		// Skips both global default_model and repo generic model
		{
			"skips both generic defaults",
			M{"model": "repo-generic"},
			&Config{DefaultModel: "global-generic"},
			"fix", "fast", "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveWorkflowModelFromConfig(decodeRepoConfigMap(t, tt.repo), tt.global, tt.workflow, tt.level)
			assert.Equal(t, tt.expect, got)
		})
	}
}

func TestResolveBackupAgentForWorkflow(t *testing.T) {
	tests := []struct {
		name     string
		repo     map[string]string
		global   *Config
		workflow string
		expect   string
	}{
		// No backup configured
		{"empty config", nil, nil, "review", ""},
		{"only primary agent configured", M{"review_agent": "claude"}, nil, "review", ""},

		// Global backup agent
		{"global backup only", nil, &Config{ReviewBackupAgent: "test"}, "review", "test"},
		{"global backup for fix", nil, &Config{FixBackupAgent: "codex"}, "fix", "codex"},
		{"global backup for security", nil, &Config{SecurityBackupAgent: "gemini"}, "security", "gemini"},
		{"global backup for design", nil, &Config{DesignBackupAgent: "droid"}, "design", "droid"},

		// Repo backup agent overrides global
		{"repo overrides global", M{"review_backup_agent": "test"}, &Config{ReviewBackupAgent: "global-test"}, "review", "test"},
		{"repo backup only", M{"review_backup_agent": "test"}, nil, "review", "test"},

		// Different workflows resolve independently

		{"unknown workflow", M{"review_backup_agent": "test"}, nil, "unknown", "test"},

		// No reasoning level support for backup agents
		{"no level variants recognized", M{"review_backup_agent_fast": "claude"}, nil, "review", ""},
		{"backup agent doesn't use levels", M{"review_backup_agent": "claude"}, nil, "review", "claude"},

		// Default/generic backup agent fallback
		{"global default_backup_agent", nil, &Config{DefaultBackupAgent: "test"}, "review", "test"},
		{"global default_backup_agent for any workflow", nil, &Config{DefaultBackupAgent: "test"}, "fix", "test"},
		{"global workflow-specific overrides default", nil, &Config{DefaultBackupAgent: "test", ReviewBackupAgent: "claude"}, "review", "claude"},
		{"global default used when workflow not set", nil, &Config{DefaultBackupAgent: "test", ReviewBackupAgent: "claude"}, "fix", "test"},
		{"repo backup_agent generic", M{"backup_agent": "gemini"}, nil, "review", "gemini"},
		{"repo workflow-specific overrides repo generic", M{"backup_agent": "codex", "review_backup_agent": "gemini"}, nil, "review", "gemini"},
		{"repo generic overrides global workflow-specific", M{"backup_agent": "gemini"}, &Config{ReviewBackupAgent: "global"}, "review", "gemini"},
		{"repo generic overrides global default", M{"backup_agent": "gemini"}, &Config{DefaultBackupAgent: "global"}, "review", "gemini"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ResolveBackupAgentForWorkflowFromConfig(decodeRepoConfigMap(t, tt.repo), tt.global, tt.workflow)
			assert.Equal(t, tt.expect, result)
		})
	}
}

func TestResolveBackupModelForWorkflow(t *testing.T) {
	tests := []struct {
		name     string
		repo     map[string]string
		global   *Config
		workflow string
		expect   string
	}{
		// No backup model configured
		{"empty config", nil, nil, "review", ""},
		{"only backup agent configured", M{"review_backup_agent": "claude"}, nil, "review", ""},

		// Global backup model
		{"global backup model only", nil, &Config{ReviewBackupModel: "gpt-4"}, "review", "gpt-4"},
		{"global backup model for fix", nil, &Config{FixBackupModel: "o3-mini"}, "fix", "o3-mini"},
		{"global backup model for security", nil, &Config{SecurityBackupModel: "gpt-4"}, "security", "gpt-4"},
		{"global backup model for design", nil, &Config{DesignBackupModel: "claude-3"}, "design", "claude-3"},

		// Repo backup model overrides global
		{"repo overrides global", M{"review_backup_model": "repo-model"}, &Config{ReviewBackupModel: "global-model"}, "review", "repo-model"},
		{"repo backup model only", M{"review_backup_model": "gpt-4"}, nil, "review", "gpt-4"},

		// Different workflows resolve independently

		{"unknown workflow", M{"review_backup_model": "gpt-4"}, nil, "unknown", "gpt-4"},

		// Default/generic backup model fallback
		{"global default_backup_model", nil, &Config{DefaultBackupModel: "gpt-4"}, "review", "gpt-4"},
		{"global default_backup_model for any workflow", nil, &Config{DefaultBackupModel: "gpt-4"}, "fix", "gpt-4"},
		{"global workflow-specific overrides default", nil, &Config{DefaultBackupModel: "gpt-4", ReviewBackupModel: "claude-3"}, "review", "claude-3"},
		{"global default used when workflow not set", nil, &Config{DefaultBackupModel: "gpt-4", ReviewBackupModel: "claude-3"}, "fix", "gpt-4"},
		{"repo backup_model generic", M{"backup_model": "repo-model"}, nil, "review", "repo-model"},
		{"repo workflow-specific overrides repo generic", M{"backup_model": "generic", "review_backup_model": "specific"}, nil, "review", "specific"},
		{"repo generic overrides global workflow-specific", M{"backup_model": "repo"}, &Config{ReviewBackupModel: "global"}, "review", "repo"},
		{"repo generic overrides global default", M{"backup_model": "repo"}, &Config{DefaultBackupModel: "global"}, "review", "repo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ResolveBackupModelForWorkflowFromConfig(decodeRepoConfigMap(t, tt.repo), tt.global, tt.workflow)
			assert.Equal(t, tt.expect, result)
		})
	}

	t.Run("loads repo config from disk", func(t *testing.T) {
		repoDir := t.TempDir()
		writeRepoConfig(t, repoDir, M{"review_backup_model": "repo-model"})
		assert.Equal(t, "repo-model", ResolveBackupModelForWorkflow(repoDir, &Config{ReviewBackupModel: "global-model"}, "review"))
	})

	// The workflow-scoped resolver stops before the global
	// default_backup_model, which pairs with default_backup_agent instead.
	for _, tt := range []struct {
		name   string
		repo   map[string]string
		global *Config
		expect string
	}{
		{"global default excluded", nil, &Config{DefaultBackupModel: "gpt-4"}, ""},
		{"global workflow-specific", nil, &Config{DefaultBackupModel: "gpt-4", ReviewBackupModel: "claude-3"}, "claude-3"},
		{"repo workflow-specific", M{"review_backup_model": "specific", "backup_model": "generic"}, &Config{DefaultBackupModel: "gpt-4"}, "specific"},
		{"repo generic", M{"backup_model": "repo"}, &Config{DefaultBackupModel: "gpt-4"}, "repo"},
	} {
		t.Run("workflow scoped "+tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expect, ResolveWorkflowScopedBackupModelFromConfig(decodeRepoConfigMap(t, tt.repo), tt.global, "review"))
		})
	}
}

func TestCIConfigResolvedReviewTypesAndAgents(t *testing.T) {
	ci := CIConfig{ReviewTypes: []string{"security", "review"}, Agents: []string{"codex", "gemini"}}
	assert.Equal(t, []string{"security", "review"}, ci.ResolvedReviewTypes())
	assert.Equal(t, []string{"codex", "gemini"}, ci.ResolvedAgents())

	var unset CIConfig
	assert.Equal(t, []string{"security"}, unset.ResolvedReviewTypes(), "defaults to security")
	assert.Equal(t, []string{""}, unset.ResolvedAgents(), "defaults to auto-detect")
}

func TestResolvedMaxRepos(t *testing.T) {
	tests := []struct {
		name     string
		maxRepos int
		want     int
	}{
		{"default when zero", 0, 100},
		{"default when negative", -5, 100},
		{"custom value", 50, 50},
		{"custom large value", 500, 500},
		{"value of 1", 1, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{MaxRepos: tt.maxRepos}
			got := ci.ResolvedMaxRepos()
			assert.Equal(t, tt.want, got, "ResolvedMaxRepos() = %d, want %d", got, tt.want)
		})
	}
}

func TestResolvedRepoRefreshInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"default when empty", "", 5 * time.Minute},
		{"minimum allowed", "30s", 30 * time.Second},
		{"custom minutes", "2m", 2 * time.Minute},
		{"custom hours", "1h", time.Hour},
		{"below minimum falls back to default", "29s", 5 * time.Minute},
		{"zero falls back to default", "0", 5 * time.Minute},
		{"negative falls back to default", "-5m", 5 * time.Minute},
		{"invalid falls back to default", "not-a-duration", 5 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{RepoRefreshInterval: tt.value}
			assert.Equal(t, tt.want, ci.ResolvedRepoRefreshInterval())
		})
	}

	var nilCI *CIConfig
	assert.Equal(t, 5*time.Minute, nilCI.ResolvedRepoRefreshInterval())
}

func TestLoadGlobalDecodesCIConfig(t *testing.T) {
	ci := loadGlobalTOML(t, `
[ci]
enabled = true
repos = ["myorg/*", "other/repo"]
exclude_repos = ["myorg/archived-*", "myorg/internal-*"]
max_repos = 50
skip_labels = ["skip-review", "dependencies"]
allowed_authors = ["alice"]
allowed_author_associations = ["member", "OWNER"]
allow_codeowners = true
include_branches = ["feature/*"]
exclude_branches = ["feature/wip-*"]
discord_webhook_url = "https://discord.com/api/webhooks/123/token"
github_api_url = "https://github.example.com/api/v3"
throttle_interval = "30m"
github_app_id = 12345
github_app_private_key = "~/.roborev/app.pem"

[ci.reviews]
codex = ["security", "default"]
gemini = ["default"]

[ci.github_app_installations]
Wesm = 111111
RoboRev-Dev = 222222
`).CI
	assert := assert.New(t)
	assert.Equal([]string{"myorg/*", "other/repo"}, ci.Repos)
	assert.Equal([]string{"myorg/archived-*", "myorg/internal-*"}, ci.ExcludeRepos)
	assert.Equal(50, ci.MaxRepos)
	assert.Equal(50, ci.ResolvedMaxRepos())
	assert.Equal([]string{"skip-review", "dependencies"}, ci.SkipLabels)
	assert.Equal([]string{"alice"}, ci.AllowedAuthors)
	assert.Equal([]string{"member", "OWNER"}, ci.AllowedAuthorAssociations)
	assert.True(ci.AllowCodeowners)
	assert.Equal([]string{"feature/*"}, ci.IncludeBranches)
	assert.Equal([]string{"feature/wip-*"}, ci.ExcludeBranches)
	assert.Equal("https://discord.com/api/webhooks/123/token", ci.DiscordWebhookURL)
	assert.Equal("https://github.example.com/api/v3", ci.GitHubAPIURL)
	assert.Equal("30m", ci.ThrottleInterval)
	assert.Equal(map[string][]string{"codex": {"security", "default"}, "gemini": {"default"}}, ci.Reviews)
	// Installation owners are lowercased on load.
	assert.Equal(int64(111111), ci.InstallationIDForOwner("wesm"))
	assert.Equal(int64(222222), ci.InstallationIDForOwner("roborev-dev"))
}

func TestCIConfigPRFiltersValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		toml    string
		wantErr string
	}{
		{name: "bad include pattern", toml: `include_branches = ["feature/["]`, wantErr: "[ci]: include_branches"},
		{name: "bad exclude pattern", toml: `exclude_branches = ["x\\"]`, wantErr: "[ci]: exclude_branches"},
		{name: "unknown association", toml: `allowed_author_associations = ["MAINTAINER"]`, wantErr: "[ci]: allowed_author_associations"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(configPath, []byte("[ci]\n"+tt.toml+"\n"), 0o644))
			_, err := LoadGlobalFrom(configPath)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCIConfigIsPRAuthorAllowed(t *testing.T) {
	for _, tt := range []struct {
		name         string
		authors      []string
		associations []string
		codeowners   bool
		login        string
		association  string
		want         bool
	}{
		{name: "no filter allows everyone", login: "stranger", association: "NONE", want: true},
		{name: "listed login", authors: []string{"Alice"}, login: "alice", association: "NONE", want: true},
		{name: "unlisted login", authors: []string{"alice"}, login: "bob", association: "MEMBER", want: false},
		{name: "allowed association", associations: []string{"OWNER", "member"}, login: "bob", association: "MEMBER", want: true},
		{name: "outside association", associations: []string{"OWNER", "MEMBER"}, login: "bob", association: "CONTRIBUTOR", want: false},
		{name: "either list admits", authors: []string{"dependabot[bot]"}, associations: []string{"MEMBER"}, login: "dependabot[bot]", association: "NONE", want: true},
		{name: "unknown association fails closed", associations: []string{"MEMBER"}, login: "bob", association: "", want: false},
		{name: "codeowners alone leaves the decision to CODEOWNERS", codeowners: true, login: "bob", association: "OWNER", want: false},
		{name: "codeowners with listed login", authors: []string{"bob"}, codeowners: true, login: "bob", association: "NONE", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{AllowedAuthors: tt.authors, AllowedAuthorAssociations: tt.associations, AllowCodeowners: tt.codeowners}
			assert.Equal(t, tt.want, ci.IsPRAuthorAllowed(tt.login, tt.association))
		})
	}
}

func TestCIConfigIsPRBranchAllowed(t *testing.T) {
	for _, tt := range []struct {
		name    string
		include []string
		exclude []string
		branch  string
		want    bool
	}{
		{name: "no filter allows every branch", branch: "anything/goes", want: true},
		{name: "star crosses slashes", exclude: []string{"dependabot/*"}, branch: "dependabot/npm_and_yarn/lodash-4.17.21", want: false},
		{name: "exclude does not match other branch", exclude: []string{"dependabot/*", "renovate/*"}, branch: "feature/login", want: true},
		{name: "include matches", include: []string{"feature/*", "fix/*"}, branch: "fix/crash", want: true},
		{name: "include misses", include: []string{"feature/*", "fix/*"}, branch: "chore/cleanup", want: false},
		{name: "exclude wins over include", include: []string{"feature/*"}, exclude: []string{"feature/wip-*"}, branch: "feature/wip-login", want: false},
		{name: "exact name", include: []string{"main"}, branch: "main", want: true},
		{name: "empty branch fails include", include: []string{"*"}, branch: "", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{IncludeBranches: tt.include, ExcludeBranches: tt.exclude}
			assert.Equal(t, tt.want, ci.IsPRBranchAllowed(tt.branch))
		})
	}
}

func TestNormalizeReasoning(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "legacy fast", input: "fast", want: "fast"},
		{name: "legacy standard", input: "standard", want: "standard"},
		{name: "legacy thorough", input: "thorough", want: "thorough"},
		{name: "legacy maximum", input: "maximum", want: "maximum"},
		{name: "exact low", input: "low", want: "low"},
		{name: "exact medium", input: "medium", want: "medium"},
		{name: "exact high", input: "high", want: "high"},
		{name: "exact xhigh", input: "xhigh", want: "xhigh"},
		{name: "exact max", input: "max", want: "max"},
		{name: "normalizes case and space", input: "  XHIGH  ", want: "xhigh"},
		{name: "empty", input: "", want: ""},
		{name: "unknown", input: "ultra", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeReasoning(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNormalizeMinSeverity(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"critical", "critical", false},
		{"high", "high", false},
		{"medium", "medium", false},
		{"low", "low", false},
		{"CRITICAL", "critical", false},
		{"  High  ", "high", false},
		{"Medium", "medium", false},
		{"invalid", "", true},
		{"thorough", "", true},
	}

	for _, tt := range tests {
		t.Run("input_"+tt.input, func(t *testing.T) {
			got, err := NormalizeMinSeverity(tt.input)
			require.Equal(t, tt.wantErr, err != nil, "NormalizeMinSeverity(%q) error = %v, wantErr = %v", tt.input, err, tt.wantErr)
			assert.Equal(t, tt.want, got, "NormalizeMinSeverity(%q) = %q, want %q", tt.input, got, tt.want)
		})
	}
}

func TestRepoConfigValidateRejectsInvalidMinSeverity(t *testing.T) {
	tests := []struct {
		name string
		key  string
		set  func(*RepoConfig)
	}{
		{
			name: "review", key: "review_min_severity",
			set: func(cfg *RepoConfig) { cfg.ReviewMinSeverity = "urgent" },
		},
		{
			name: "ci", key: "ci.min_severity",
			set: func(cfg *RepoConfig) { cfg.CI.MinSeverity = "urgent" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &RepoConfig{}
			tt.set(cfg)

			err := cfg.Validate()

			require.Error(t, err)
			assert.ErrorContains(t, err, tt.key)
		})
	}
}

func TestConfigValidateRejectsInvalidReasoningAndSeverity(t *testing.T) {
	tests := []struct {
		name string
		key  string
		set  func(*Config)
	}{
		{name: "review reasoning", key: "review_reasoning", set: func(cfg *Config) { cfg.ReviewReasoning = "urgent" }},
		{name: "fix reasoning", key: "fix_reasoning", set: func(cfg *Config) { cfg.FixReasoning = "urgent" }},
		{name: "classify reasoning", key: "classify_reasoning", set: func(cfg *Config) { cfg.ClassifyReasoning = "urgent" }},
		{name: "analysis default reasoning", key: "analyze_reasoning", set: func(cfg *Config) { cfg.AnalyzeReasoning = "urgent" }},
		{name: "analyze reasoning", key: "analyze.refactor.reasoning", set: func(cfg *Config) {
			cfg.Analyze = map[string]AnalyzeConfig{"refactor": {Reasoning: "urgent"}}
		}},
		{name: "review severity", key: "review_min_severity", set: func(cfg *Config) { cfg.ReviewMinSeverity = "urgent" }},
		{name: "ci check reasoning", key: "ci.check_reasoning", set: func(cfg *Config) { cfg.CI.CheckReasoning = "invalid" }},
		{name: "ci label reasoning", key: "ci.label_reasoning", set: func(cfg *Config) { cfg.CI.LabelReasoning = "invalid" }},
		{name: "ci severity", key: "ci.min_severity", set: func(cfg *Config) { cfg.CI.MinSeverity = "urgent" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			tt.set(cfg)

			err := cfg.Validate()

			require.Error(t, err)
			assert.ErrorContains(t, err, tt.key)
		})
	}
}

// The daemon loads and reloads its configuration through LoadGlobalFrom; a
// negative limit there used to load and silently disable enforcement.
func TestLoadGlobalFromAgentMemoryLimit(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		wantErr bool
	}{{"-1", 0, true}, {"0", 0, false}, {"16384", 16384, false}} {
		t.Run(tc.value, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("agent_memory_max_mb = "+tc.value+"\n"), 0o600))
			cfg, err := LoadGlobalFrom(path)
			if tc.wantErr {
				require.ErrorContains(t, err, "agent_memory_max_mb must be 0 or more, got -1")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.AgentMemoryMaxMB)
		})
	}
}

func TestConfigValidateAgentMemoryLimit(t *testing.T) {
	require.ErrorContains(t, (&Config{AgentMemoryMaxMB: -1}).Validate(), "agent_memory_max_mb")
	require.NoError(t, (&Config{AgentMemoryMaxMB: 0}).Validate())
	require.NoError(t, (&Config{AgentMemoryMaxMB: 16384}).Validate())
}

func TestRepoConfigValidateRejectsInvalidReasoning(t *testing.T) {
	tests := []struct {
		name string
		key  string
		set  func(*RepoConfig)
	}{
		{name: "review", key: "review_reasoning", set: func(cfg *RepoConfig) { cfg.ReviewReasoning = "urgent" }},
		{name: "fix", key: "fix_reasoning", set: func(cfg *RepoConfig) { cfg.FixReasoning = "urgent" }},
		{name: "classify", key: "classify_reasoning", set: func(cfg *RepoConfig) { cfg.ClassifyReasoning = "urgent" }},
		{name: "ci", key: "ci.reasoning", set: func(cfg *RepoConfig) { cfg.CI.Reasoning = "urgent" }},
		{name: "analysis default", key: "analyze_reasoning", set: func(cfg *RepoConfig) { cfg.AnalyzeReasoning = "urgent" }},
		{name: "analyze", key: "analyze.refactor.reasoning", set: func(cfg *RepoConfig) {
			cfg.Analyze = map[string]AnalyzeConfig{"refactor": {Reasoning: "urgent"}}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &RepoConfig{}
			tt.set(cfg)

			err := cfg.Validate()

			require.Error(t, err)
			assert.ErrorContains(t, err, tt.key)
		})
	}
}

func TestInstallationIDForOwner(t *testing.T) {
	mapped := CIConfig{
		GitHubAppInstallations:  map[string]int64{"wesm": 111111, "roborev-dev": 222222},
		GitHubAppInstallationID: 999999,
	}
	for _, tt := range []struct {
		name  string
		ci    CIConfig
		owner string
		want  int64
	}{
		{"map lookup", mapped, "wesm", 111111},
		{"map lookup of another owner", mapped, "roborev-dev", 222222},
		{"falls back to singular", mapped, "unknown-org", 999999},
		{"zero when unset", CIConfig{}, "wesm", 0},
		{"zero mapped value falls back to singular", CIConfig{GitHubAppInstallations: map[string]int64{"wesm": 0}, GitHubAppInstallationID: 999999}, "wesm", 999999},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ci.InstallationIDForOwner(tt.owner))
		})
	}
}

func TestNormalizeInstallations(t *testing.T) {
	t.Run("lowercases keys so lookups ignore case", func(t *testing.T) {
		ci := CIConfig{GitHubAppInstallations: map[string]int64{"Wesm": 111111, "RoboRev-Dev": 222222}}
		require.NoError(t, ci.NormalizeInstallations())
		assert.Equal(t, map[string]int64{"wesm": 111111, "roborev-dev": 222222}, ci.GitHubAppInstallations)
		assert.Equal(t, int64(111111), ci.InstallationIDForOwner("wesm"))
		assert.Equal(t, int64(111111), ci.InstallationIDForOwner("WESM"))
		assert.Equal(t, int64(222222), ci.InstallationIDForOwner("roborev-dev"))
	})

	t.Run("noop on nil map", func(t *testing.T) {
		ci := CIConfig{}
		require.NoError(t, ci.NormalizeInstallations())
	})

	t.Run("case-colliding keys returns error", func(t *testing.T) {
		ci := CIConfig{GitHubAppInstallations: map[string]int64{"wesm": 111111, "Wesm": 222222}}
		require.ErrorContains(t, ci.NormalizeInstallations(), "case-colliding")
	})
}

func TestGitHubAppConfigured_MultiInstall(t *testing.T) {
	const key = "~/.roborev/app.pem"
	for _, tt := range []struct {
		name string
		ci   CIConfig
		want bool
	}{
		{"configured with map only", CIConfig{GitHubAppID: 12345, GitHubAppPrivateKey: key, GitHubAppInstallations: map[string]int64{"wesm": 111111}}, true},
		{"configured with singular only", CIConfig{GitHubAppID: 12345, GitHubAppPrivateKey: key, GitHubAppInstallationID: 111111}, true},
		{"not configured without any installation", CIConfig{GitHubAppID: 12345, GitHubAppPrivateKey: key}, false},
		{"not configured without private key", CIConfig{GitHubAppID: 12345, GitHubAppInstallationID: 111111}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ci.GitHubAppConfigured())
		})
	}
}

func TestGitHubAppPrivateKeyResolved_TildeExpansion(t *testing.T) {
	// Create a temp PEM file
	dir := t.TempDir()
	pemFile := filepath.Join(dir, "test.pem")
	pemContent := "-----BEGIN RSA PRIVATE KEY-----\nfakekey\n-----END RSA PRIVATE KEY-----"
	writeSecretFixture(t, pemFile, pemContent)

	t.Run("inline PEM returned directly", func(t *testing.T) {
		ci := CIConfig{GitHubAppPrivateKey: pemContent}
		got, err := ci.GitHubAppPrivateKeyResolved()
		require.NoError(t, err)
		assert.Equal(t, pemContent, got)
	})

	t.Run("absolute path reads file", func(t *testing.T) {
		ci := CIConfig{GitHubAppPrivateKey: pemFile}
		got, err := ci.GitHubAppPrivateKeyResolved()
		require.NoError(t, err)
		assert.Equal(t, pemContent, got)
	})

	t.Run("tilde path expands to home", func(t *testing.T) {
		// Use a fake HOME so we don't touch the real home directory
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		t.Setenv("USERPROFILE", fakeHome) // Windows compatibility

		fakePem := filepath.Join(fakeHome, ".roborev", "test.pem")
		require.NoError(t, os.MkdirAll(filepath.Dir(fakePem), 0o700))
		writeSecretFixture(t, fakePem, pemContent)

		ci := CIConfig{GitHubAppPrivateKey: "~/.roborev/test.pem"}
		got, err := ci.GitHubAppPrivateKeyResolved()
		require.NoError(t, err, "tilde expansion failed")
		assert.Equal(t, pemContent, got)
	})

	t.Run("empty after expansion returns error", func(t *testing.T) {
		ci := CIConfig{GitHubAppPrivateKey: ""}
		_, err := ci.GitHubAppPrivateKeyResolved()
		assert.Error(t, err)
	})
}

func TestStripURLCredentials(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "HTTPS URL with user:password",
			input:    "https://user:password@github.com/org/repo.git",
			expected: "https://github.com/org/repo.git",
		},
		{
			name:     "HTTPS URL with token only",
			input:    "https://token@github.com/org/repo.git",
			expected: "https://github.com/org/repo.git",
		},
		{
			name:     "HTTPS URL without credentials",
			input:    "https://github.com/org/repo.git",
			expected: "https://github.com/org/repo.git",
		},
		{
			name:     "SSH URL unchanged",
			input:    "git@github.com:org/repo.git",
			expected: "git@github.com:org/repo.git",
		},
		{
			name:     "HTTP URL with credentials",
			input:    "http://user:pass@gitlab.example.com/project.git",
			expected: "http://gitlab.example.com/project.git",
		},
		{
			name:     "URL with only username",
			input:    "https://user@bitbucket.org/team/repo.git",
			expected: "https://bitbucket.org/team/repo.git",
		},
		{
			name:     "Local path unchanged",
			input:    "/path/to/repo",
			expected: "/path/to/repo",
		},
		{
			name:     "File URL unchanged",
			input:    "file:///path/to/repo",
			expected: "file:///path/to/repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stripURLCredentials(tt.input)
			assert.Equal(t, tt.expected, result, "stripURLCredentials(%q) = %q, want %q", tt.input, result, tt.expected)
		})
	}
}

func TestSaveGlobalPersistsBoolsSetBackToFalse(t *testing.T) {
	testenv.SetDataDir(t)

	cfg := &Config{HideClosedByDefault: true}
	require.NoError(t, SaveGlobalTo(GlobalConfigPath(), cfg))
	loaded, err := LoadGlobal()
	require.NoError(t, err)
	assert.True(t, loaded.HideClosedByDefault)

	loaded.HideClosedByDefault = false
	require.NoError(t, SaveGlobalTo(GlobalConfigPath(), loaded))
	reloaded, err := LoadGlobal()
	require.NoError(t, err)
	assert.False(t, reloaded.HideClosedByDefault)
}

func TestSaveGlobalWritesDocumentedSettings(t *testing.T) {
	testenv.SetDataDir(t)

	cfg := DefaultConfig()
	cfg.DefaultAgent = "claude-code"
	cfg.HideClosedByDefault = true
	cfg.MouseEnabled = false
	require.NoError(t, SaveGlobalTo(GlobalConfigPath(), cfg))

	data, err := os.ReadFile(GlobalConfigPath())
	require.NoError(t, err)
	got := string(data)
	for _, want := range []string{
		"default_agent = 'claude-code'",
		"# Hide closed reviews by default in the TUI queue.\nhide_closed_by_default = true",
		"# Enable mouse support in the TUI.\nmouse_enabled = false",
		"max_workers = 4",
	} {
		require.Contains(t, got, want, "saved config missing documented setting %q:\n%s", want, got)
	}
}

func TestHideAddressedDeprecatedMigration(t *testing.T) {
	loaded := loadGlobalTOML(t, "hide_addressed_by_default = true\n")
	assert.True(t, loaded.HideClosedByDefault, "deprecated hide_addressed_by_default should migrate to HideClosedByDefault")
	assert.False(t, loaded.HideAddressedByDefault, "HideAddressedByDefault should be cleared after migration")

	loaded = loadGlobalTOML(t, "hide_addressed_by_default = true\nhide_closed_by_default = false\n")
	assert.False(t, loaded.HideClosedByDefault, "deprecated key should not override explicit hide_closed_by_default = false")
	assert.False(t, loaded.HideAddressedByDefault, "HideAddressedByDefault should be cleared after migration")
}

func TestHiddenColumnsMigration(t *testing.T) {
	assert.Equal(t, []string{HiddenColumnsNoneSentinel}, loadGlobalTOML(t, "hidden_columns = []\n").HiddenColumns,
		"explicit hidden_columns = [] should become sentinel")
	assert.Equal(t, []string{"closed"}, loadGlobalTOML(t, "hidden_columns = [\"handled\"]\n").HiddenColumns,
		"hidden_columns with renamed entries should migrate, not become sentinel")
}

func TestIsDefaultReviewType(t *testing.T) {
	defaults := []string{"", "default", "general", "review"}
	for _, rt := range defaults {
		assert.True(t, IsDefaultReviewType(rt), "expected %q to be default review type", rt)
	}
	nonDefaults := []string{"security", "design", "bogus"}
	for _, rt := range nonDefaults {
		assert.False(t, IsDefaultReviewType(rt), "expected %q to NOT be default review type", rt)
	}
}

func TestLoadRepoConfigFromRef(t *testing.T) {
	dir := newCommittedRepo(t, ".roborev.toml", `review_guidelines = "Use descriptive variable names."`+"\n")
	sha := execGit(t, dir, "rev-parse", "HEAD")

	t.Run("loads config from ref", func(t *testing.T) {
		cfg, err := LoadRepoConfigFromRef(dir, sha)
		require.NoError(t, err, "LoadRepoConfigFromRef")
		require.NotNil(t, cfg, "expected non-nil config")
		assert.Equal(t, "Use descriptive variable names.", cfg.ReviewGuidelines, "got review guidelines")
	})

	t.Run("classifies invalid ACP config as parse error", func(t *testing.T) {
		writeTestFile(t, dir, ".roborev.toml", "[acp.goose]\nargs = [\"acp\"]\n")
		execGit(t, dir, "add", ".roborev.toml")
		execGit(t, dir, "commit", "-m", "add invalid ACP config")
		invalidSHA := execGit(t, dir, "rev-parse", "HEAD")

		_, err := LoadRepoConfigFromRef(dir, invalidSHA)
		require.Error(t, err)
		assert.True(t, IsConfigParseError(err))
	})

	t.Run("returns an error for nonexistent ref", func(t *testing.T) {
		cfg, err := LoadRepoConfigFromRef(dir, "0000000000000000000000000000000000000000")
		require.Error(t, err)
		assert.Nil(t, cfg)
	})

	t.Run("returns nil when file missing from ref", func(t *testing.T) {
		execGit(t, dir, "rm", ".roborev.toml")
		execGit(t, dir, "commit", "-m", "remove config")
		headSHA := execGit(t, dir, "rev-parse", "HEAD")

		cfg, err := LoadRepoConfigFromRef(dir, headSHA)
		require.NoError(t, err)
		assert.Nil(t, cfg)
	})
}

func TestLoadRepoConfigWithFallback(t *testing.T) {
	dir := newCommittedRepo(t, "README.md", "test\n")
	refWithoutConfig := execGit(t, dir, "rev-parse", "HEAD")

	writeTestFile(t, dir, ".roborev.toml", `review_guidelines = "Filesystem"`+"\n")
	source, err := LoadRepoConfigWithFallback(dir, refWithoutConfig)
	require.NoError(t, err)
	require.NotNil(t, source.Config)
	assert.Equal(t, "Filesystem", source.Config.ReviewGuidelines)
	assert.Empty(t, source.Ref)

	writeTestFile(t, dir, ".roborev.toml", "invalid = [\n")
	execGit(t, dir, "add", ".roborev.toml")
	execGit(t, dir, "commit", "-m", "add invalid config")
	invalidRef := execGit(t, dir, "rev-parse", "HEAD")

	source, err = LoadRepoConfigWithFallback(dir, invalidRef)
	require.Error(t, err)
	assert.True(t, IsConfigParseError(err))
	assert.Nil(t, source.Config)
	assert.Equal(t, invalidRef, source.Ref)
}

func TestValidateReviewTypes(t *testing.T) {
	tests := []struct {
		name    string
		input   []string
		want    []string
		wantErr bool
	}{
		{
			name:  "valid types pass through",
			input: []string{"default", "security", "design", "lookahead", "test-value"},
			want:  []string{"default", "security", "design", "lookahead", "test-value"},
		},
		{
			name:  "alias review canonicalizes",
			input: []string{"review"},
			want:  []string{"default"},
		},
		{
			name:  "alias general canonicalizes",
			input: []string{"general"},
			want:  []string{"default"},
		},
		{
			name:  "duplicates removed",
			input: []string{"default", "review", "general"},
			want:  []string{"default"},
		},
		{
			name:  "mixed valid with dedup",
			input: []string{"security", "review", "lookahead", "security"},
			want:  []string{"security", "default", "lookahead"},
		},
		{
			name:    "invalid type returns error",
			input:   []string{"typo"},
			wantErr: true,
		},
		{
			name:    "empty string returns error",
			input:   []string{""},
			wantErr: true,
		},
		{
			name:    "invalid among valid",
			input:   []string{"security", "bogus"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateReviewTypesFromConfig(tt.input, nil, nil)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolvedReviewMatrix(t *testing.T) {
	t.Run("falls back to cross-product", func(t *testing.T) {
		ci := CIConfig{Agents: []string{"codex", "gemini"}, ReviewTypes: []string{"security", "default"}}
		// Cross-product: reviewTypes outer, agents inner
		assert.Equal(t, []AgentReviewType{
			{"codex", "security"},
			{"gemini", "security"},
			{"codex", "default"},
			{"gemini", "default"},
		}, ci.ResolvedReviewMatrix())
	})

	t.Run("uses reviews map when set", func(t *testing.T) {
		ci := CIConfig{
			Reviews: map[string][]string{"codex": {"security", "default"}, "gemini": {"default"}},
			// These should be ignored when Reviews is set
			Agents:      []string{"ignored"},
			ReviewTypes: []string{"ignored"},
		}
		// Map iteration order is not deterministic.
		assert.ElementsMatch(t, []AgentReviewType{
			{"codex", "default"},
			{"codex", "security"},
			{"gemini", "default"},
		}, ci.ResolvedReviewMatrix())
	})

	t.Run("defaults when empty", func(t *testing.T) {
		ci := CIConfig{}
		assert.Equal(t, []AgentReviewType{{"", "security"}}, ci.ResolvedReviewMatrix())
	})
}

func TestRepoCIConfigResolvedReviewMatrix(t *testing.T) {
	notSet := RepoCIConfig{Agents: []string{"codex"}, ReviewTypes: []string{"security"}}
	assert.Nil(t, notSet.ResolvedReviewMatrix(), "nil when Reviews is not set")

	set := RepoCIConfig{Reviews: map[string][]string{"codex": {"security"}}}
	assert.Equal(t, []AgentReviewType{{"codex", "security"}}, set.ResolvedReviewMatrix())

	// A Reviews table without any review type disables reviews; it is not "unset".
	for _, reviews := range []map[string][]string{{}, {"codex": {}}} {
		matrix := (&RepoCIConfig{Reviews: reviews}).ResolvedReviewMatrix()
		require.NotNil(t, matrix)
		assert.Empty(t, matrix)
	}
}

func TestResolvePostCommitReview(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   string
	}{
		{"no config file", "", "commit"},
		{"field not set", `agent = "claude-code"`, "commit"},
		{"explicit commit", `post_commit_review = "commit"`, "commit"},
		{"branch", `post_commit_review = "branch"`, "branch"},
		{"unknown value falls back to commit", `post_commit_review = "auto"`, "commit"},
		{"empty string falls back to commit", `post_commit_review = ""`, "commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.config)
			got := ResolvePostCommitReview(dir)
			assert.Equal(t, tt.want, got, "ResolvePostCommitReview() = %q, want %q", got, tt.want)
		})
	}
}

func TestResolvePostCommitBatchSize(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   int
	}{
		{"no config file", "", 1},
		{"field not set", `agent = "claude-code"`, 1},
		{"one preserves current behavior", `post_commit_batch_size = 1`, 1},
		{"five enables batching", `post_commit_batch_size = 5`, 5},
		{"zero falls back", `post_commit_batch_size = 0`, 1},
		{"negative falls back", `post_commit_batch_size = -3`, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.config)
			assert.Equal(t, tt.want, ResolvePostCommitBatchSize(dir))
		})
	}
}

func TestResolveReuseReviewSession(t *testing.T) {
	tests := []struct {
		name   string
		global *Config
		repo   *RepoConfig
		want   bool
	}{
		{"default false", DefaultConfig(), nil, false},
		{"global true", &Config{ReuseReviewSession: new(true)}, nil, true},
		{"repo overrides global true to false", &Config{ReuseReviewSession: new(true)}, &RepoConfig{ReuseReviewSession: new(false)}, false},
		{"repo true", &Config{ReuseReviewSession: new(false)}, &RepoConfig{ReuseReviewSession: new(true)}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveReuseReviewSessionFromConfig(tt.repo, tt.global))
		})
	}

	t.Run("loads repo config from disk", func(t *testing.T) {
		dir := t.TempDir()
		writeRepoConfigStr(t, dir, `reuse_review_session = false`)
		repoCfg, err := LoadRepoConfig(dir)
		require.NoError(t, err)
		assert.False(t, ResolveReuseReviewSessionFromConfig(repoCfg, &Config{ReuseReviewSession: new(true)}))
	})
}

func TestResolveCodexReviewToggles(t *testing.T) {
	for _, r := range []struct {
		name    string
		resolve func(repoPath string, globalCfg *Config) bool
		global  func(bool) *Config
	}{
		{"disable review skills", ResolveDisableCodexReviewSkills, func(v bool) *Config {
			return &Config{Agent: AgentConfig{Codex: CodexConfig{DisableReviewSkills: v}}}
		}},
		{"ignore review user config", ResolveIgnoreCodexReviewUserConfig, func(v bool) *Config {
			return &Config{Agent: AgentConfig{Codex: CodexConfig{IgnoreReviewUserConfig: v}}}
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			assert.True(t, r.resolve(t.TempDir(), nil), "default")
			assert.False(t, r.resolve(t.TempDir(), r.global(false)), "global false")
			assert.True(t, r.resolve(t.TempDir(), r.global(true)), "global true")
		})
	}
}

func TestResolveReuseReviewSessionLookback(t *testing.T) {
	rawSet := map[string]any{"reuse_review_session_lookback": int64(1)}
	tests := []struct {
		name    string
		global  *Config
		repo    *RepoConfig
		rawRepo map[string]any
		want    int
	}{
		{"default", DefaultConfig(), nil, nil, 0},
		{"global override", &Config{ReuseReviewSessionLookback: 25}, nil, nil, 25},
		{"repo overrides global", &Config{ReuseReviewSessionLookback: 25}, &RepoConfig{ReuseReviewSessionLookback: 5}, rawSet, 5},
		{"repo zero disables cap", &Config{ReuseReviewSessionLookback: 25}, &RepoConfig{ReuseReviewSessionLookback: 0}, rawSet, 0},
		{"repo negative disables cap", &Config{ReuseReviewSessionLookback: 25}, &RepoConfig{ReuseReviewSessionLookback: -1}, rawSet, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveReuseReviewSessionLookbackFromConfig(tt.repo, tt.rawRepo, tt.global))
		})
	}

	t.Run("loads repo config from disk", func(t *testing.T) {
		dir := t.TempDir()
		writeRepoConfigStr(t, dir, `reuse_review_session_lookback = 5`)
		repoCfg, rawRepo, err := LoadRepoConfigWithRaw(dir)
		require.NoError(t, err)
		assert.Equal(t, 5, ResolveReuseReviewSessionLookbackFromConfig(repoCfg, rawRepo, &Config{ReuseReviewSessionLookback: 25}))
	})
}

func TestResolveReuseReviewSessionLookbackInheritsGlobalAfterUnrelatedRepoSave(t *testing.T) {
	dir := t.TempDir()
	err := SaveRepoConfigTo(filepath.Join(dir, ".roborev.toml"), &RepoConfig{
		DisplayName: "backend",
	})
	require.NoError(t, err)

	repoCfg, rawRepo, err := LoadRepoConfigWithRaw(dir)
	require.NoError(t, err)
	assert.False(t, IsKeyInTOMLFile(rawRepo, "reuse_review_session_lookback"))

	got := ResolveReuseReviewSessionLookbackFromConfig(repoCfg, rawRepo, &Config{ReuseReviewSessionLookback: 25})
	assert.Equal(t, 25, got)
}

func TestSaveRepoConfigKeepsReviewGuidelinesAbsentAfterUnrelatedEdit(t *testing.T) {
	dir := t.TempDir()
	err := SaveRepoConfigTo(filepath.Join(dir, ".roborev.toml"), &RepoConfig{
		DisplayName: "backend",
	})
	require.NoError(t, err)

	rawRepo, err := LoadRawRepo(dir)
	require.NoError(t, err)
	assert.False(t, IsKeyInTOMLFile(rawRepo, "review_guidelines"))

	cfg, err := LoadRepoConfig(dir)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.UsesReviewMDFallback())
}

func TestSaveRepoConfigPreservesReviewMDFallbackOptOut(t *testing.T) {
	dir := t.TempDir()
	disabled := false
	err := SaveRepoConfigTo(filepath.Join(dir, ".roborev.toml"), &RepoConfig{
		ReviewMDFallback: &disabled,
	})
	require.NoError(t, err)

	cfg, err := LoadRepoConfig(dir)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.False(t, cfg.UsesReviewMDFallback())
}

func TestResolvedThrottleInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"empty defaults to 1h", "", time.Hour},
		{"zero disables", "0", 0},
		{"valid duration", "30m", 30 * time.Minute},
		{"valid seconds", "3600s", time.Hour},
		{"invalid falls back to 1h", "not-a-duration", time.Hour},
		{"negative falls back to 1h", "-5m", time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{ThrottleInterval: tt.value}
			got := ci.ResolvedThrottleInterval()
			assert.Equal(t, tt.want, got, "ResolvedThrottleInterval() = %v, want %v", got, tt.want)
		})
	}
}

func TestResolveCIIncludeCosts(t *testing.T) {
	global := func(v bool) *Config { return &Config{CI: CIConfig{IncludeCosts: v}} }
	repo := func(v bool) *RepoConfig { return &RepoConfig{CI: RepoCIConfig{IncludeCosts: &v}} }
	assert.False(t, ResolveCIIncludeCosts(nil, global(false)), "default false")
	assert.True(t, ResolveCIIncludeCosts(nil, global(true)), "global true")
	assert.False(t, ResolveCIIncludeCosts(repo(false), global(true)), "repo false overrides global true")
	assert.True(t, ResolveCIIncludeCosts(repo(true), global(false)), "repo true overrides global false")
}

func TestIsThrottleBypassed(t *testing.T) {
	ci := CIConfig{
		ThrottleBypassUsers: []string{"wesm", "mariusvniekerk"},
	}

	tests := []struct {
		login string
		want  bool
	}{
		{"wesm", true},
		{"mariusvniekerk", true},
		{"Wesm", true}, // case-insensitive
		{"WESM", true}, // all caps
		{"MariusVNiekerk", true},
		{"someone-else", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.login, func(t *testing.T) {
			got := ci.IsThrottleBypassed(tt.login)
			assert.Equal(t, tt.want, got, "IsThrottleBypassed(%q) = %v, want %v", tt.login, got, tt.want)
		})
	}

	t.Run("empty list", func(t *testing.T) {
		empty := CIConfig{}
		assert.False(t, empty.IsThrottleBypassed("wesm"), "expected false for empty bypass list")
	})

	t.Run("default config has no hardcoded bypass users", func(t *testing.T) {
		cfg := DefaultConfig()
		assert.Empty(t, cfg.CI.ThrottleBypassUsers)
		assert.False(t, cfg.CI.IsThrottleBypassed("maintainer"))
	})
}

func TestResolvedPollInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "empty defaults to 5m", value: "", want: 5 * time.Minute},
		{name: "below minimum defaults to 5m", value: "10s", want: 5 * time.Minute},
		{name: "just below minimum defaults to 5m", value: "29s", want: 5 * time.Minute},
		{name: "at minimum honored", value: "30s", want: 30 * time.Second},
		{name: "above minimum honored", value: "2m", want: 2 * time.Minute},
		{name: "invalid defaults to 5m", value: "not-a-duration", want: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci := CIConfig{PollInterval: tt.value}
			assert.Equal(t, tt.want, ci.ResolvedPollInterval())
		})
	}
	var nilCI *CIConfig
	assert.Equal(t, 5*time.Minute, nilCI.ResolvedPollInterval())
}

func TestValidateCIRepoPatterns(t *testing.T) {
	validTOML := `
[ci]
repos = ["myorg/repo", "myorg/*", "myorg/service-*"]
exclude_repos = ["myorg/archived-*", "*/legacy-*"]
`
	dir := t.TempDir()
	validPath := filepath.Join(dir, "valid.toml")
	require.NoError(t, os.WriteFile(validPath, []byte(validTOML), 0o600))
	cfg, err := LoadGlobalFrom(validPath)
	require.NoError(t, err)
	require.NoError(t, CheckGlobalSettings(cfg))

	for _, tc := range []struct {
		name    string
		toml    string
		wantErr string
	}{
		{name: "repos missing owner", toml: "[ci]\nrepos = [\"myproject\"]\n", wantErr: "expected owner/repo"},
		{name: "repos empty repo", toml: "[ci]\nrepos = [\"myorg/\"]\n", wantErr: "expected owner/repo"},
		{name: "repos empty owner", toml: "[ci]\nrepos = [\"/myproject\"]\n", wantErr: "expected owner/repo"},
		{name: "repos extra slash", toml: "[ci]\nrepos = [\"a/b/c\"]\n", wantErr: "expected owner/repo"},
		{name: "repos whitespace", toml: "[ci]\nrepos = [\"myorg/my project\"]\n", wantErr: "expected owner/repo"},
		{name: "repos wildcard owner", toml: "[ci]\nrepos = [\"*/myproject\"]\n", wantErr: "owner must not contain wildcards"},
		{name: "repos bad glob", toml: "[ci]\nrepos = [\"myorg/[\"]\n", wantErr: "invalid pattern"},
		{name: "exclude_repos missing owner", toml: "[ci]\nexclude_repos = [\"myproject\"]\n", wantErr: "expected owner/repo"},
		{name: "exclude_repos empty repo", toml: "[ci]\nexclude_repos = [\"myorg/\"]\n", wantErr: "expected owner/repo"},
		{name: "exclude_repos empty owner", toml: "[ci]\nexclude_repos = [\"/myproject\"]\n", wantErr: "expected owner/repo"},
		{name: "exclude_repos extra slash", toml: "[ci]\nexclude_repos = [\"a/b/c\"]\n", wantErr: "expected owner/repo"},
		{name: "exclude_repos bad glob", toml: "[ci]\nexclude_repos = [\"myorg/[\"]\n", wantErr: "invalid pattern"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.toml), 0o600))
			_, err := LoadGlobalFrom(path)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	// CheckGlobalSettings also rejects invalid repo patterns on in-memory configs.
	bad := DefaultConfig()
	bad.CI.Repos = []string{"myproject"}
	require.ErrorContains(t, CheckGlobalSettings(bad), "expected owner/repo")
}

func TestResolveMinSeverity(t *testing.T) {
	type resolverFunc func(explicit string, dir string, globalCfg *Config) (string, error)

	runTests := func(
		t *testing.T, name string, fn resolverFunc,
		configKey string, makeGlobal func(string) *Config,
	) {
		t.Run(name, func(t *testing.T) {
			tests := []struct {
				testName     string
				explicit     string
				repoConfig   string
				globalConfig *Config
				want         string
				wantErr      bool
			}{
				{"default when no config", "", "", nil, "", false},
				{"repo config when explicit empty", "", fmt.Sprintf(`%s = "high"`, configKey), nil, "high", false},
				{"explicit overrides repo config", "critical", fmt.Sprintf(`%s = "medium"`, configKey), nil, "critical", false},
				{"explicit normalization", "HIGH", "", nil, "high", false},
				{"invalid explicit", "bogus", "", nil, "", true},
				{"invalid repo config", "", fmt.Sprintf(`%s = "invalid"`, configKey), nil, "", true},
				{"global wins when repo empty", "", "", makeGlobal("medium"), "medium", false},
				{"repo wins over global", "", fmt.Sprintf(`%s = "high"`, configKey), makeGlobal("medium"), "high", false},
				{"explicit wins over both", "critical", fmt.Sprintf(`%s = "high"`, configKey), makeGlobal("medium"), "critical", false},
				{"empty everywhere returns empty", "", "", &Config{}, "", false},
			}
			for _, tt := range tests {
				t.Run(tt.testName, func(t *testing.T) {
					tmpDir := newTempRepo(t, tt.repoConfig)
					got, err := fn(tt.explicit, tmpDir, tt.globalConfig)
					assert.Equal(t, tt.wantErr, err != nil, "error = %v, wantErr %v", err, tt.wantErr)
					assert.False(t, !tt.wantErr && got != tt.want, "got %q, want %q", got, tt.want)
				})
			}
		})
	}

	runTests(t, "Review", ResolveReviewMinSeverity, "review_min_severity",
		func(v string) *Config { return &Config{ReviewMinSeverity: v} })
}

func TestResolveFixCommitMetadataFrom(t *testing.T) {
	tests := []struct {
		name      string
		repo      *RepoConfig
		global    *Config
		rawRepo   map[string]any
		rawGlobal map[string]any
		want      FixCommitMetadata
		wantErr   string
	}{
		{
			name: "empty config",
			want: FixCommitMetadata{},
		},
		{
			name: "global values",
			global: &Config{
				FixCommitAuthor:       "Global User <global+git@example.com>",
				FixCommitCoAuthoredBy: []string{"Global Bot <bot@example.com>"},
			},
			rawGlobal: map[string]any{
				"fix_commit_author":         "Global User <global+git@example.com>",
				"fix_commit_co_authored_by": []any{"Global Bot <bot@example.com>"},
			},
			want: FixCommitMetadata{
				Author:    "Global User <global+git@example.com>",
				CoAuthors: []string{"Global Bot <bot@example.com>"},
			},
		},
		{
			name: "repo author overrides global while coauthors inherit",
			repo: &RepoConfig{
				FixCommitAuthor: "Repo User <repo@example.com>",
			},
			global: &Config{
				FixCommitAuthor:       "Global User <global@example.com>",
				FixCommitCoAuthoredBy: []string{"Global Bot <bot@example.com>"},
			},
			rawRepo: map[string]any{
				"fix_commit_author": "Repo User <repo@example.com>",
			},
			rawGlobal: map[string]any{
				"fix_commit_author":         "Global User <global@example.com>",
				"fix_commit_co_authored_by": []any{"Global Bot <bot@example.com>"},
			},
			want: FixCommitMetadata{
				Author:    "Repo User <repo@example.com>",
				CoAuthors: []string{"Global Bot <bot@example.com>"},
			},
		},
		{
			name: "repo coauthors override global while author inherits",
			repo: &RepoConfig{
				FixCommitCoAuthoredBy: []string{"Repo Bot <repo-bot@example.com>"},
			},
			global: &Config{
				FixCommitAuthor:       "Global User <global@example.com>",
				FixCommitCoAuthoredBy: []string{"Global Bot <bot@example.com>"},
			},
			rawRepo: map[string]any{
				"fix_commit_co_authored_by": []any{"Repo Bot <repo-bot@example.com>"},
			},
			rawGlobal: map[string]any{
				"fix_commit_author":         "Global User <global@example.com>",
				"fix_commit_co_authored_by": []any{"Global Bot <bot@example.com>"},
			},
			want: FixCommitMetadata{
				Author:    "Global User <global@example.com>",
				CoAuthors: []string{"Repo Bot <repo-bot@example.com>"},
			},
		},
		{
			name: "repo explicit empty author clears global",
			repo: &RepoConfig{
				FixCommitAuthor: "",
			},
			global: &Config{
				FixCommitAuthor: "Global User <global@example.com>",
			},
			rawRepo: map[string]any{
				"fix_commit_author": "",
			},
			rawGlobal: map[string]any{
				"fix_commit_author": "Global User <global@example.com>",
			},
			want: FixCommitMetadata{},
		},
		{
			name: "repo explicit empty coauthors clears global",
			repo: &RepoConfig{
				FixCommitCoAuthoredBy: []string{},
			},
			global: &Config{
				FixCommitCoAuthoredBy: []string{"Global Bot <bot@example.com>"},
			},
			rawRepo: map[string]any{
				"fix_commit_co_authored_by": []any{},
			},
			rawGlobal: map[string]any{
				"fix_commit_co_authored_by": []any{"Global Bot <bot@example.com>"},
			},
			want: FixCommitMetadata{},
		},
		{
			name: "malformed author",
			global: &Config{
				FixCommitAuthor: "not an address",
			},
			rawGlobal: map[string]any{
				"fix_commit_author": "not an address",
			},
			wantErr: "fix_commit_author",
		},
		{
			name: "malformed coauthor",
			global: &Config{
				FixCommitCoAuthoredBy: []string{"not an address"},
			},
			rawGlobal: map[string]any{
				"fix_commit_co_authored_by": []any{"not an address"},
			},
			wantErr: "fix_commit_co_authored_by",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveFixCommitMetadataFrom(tt.repo, tt.global, tt.rawRepo, tt.rawGlobal)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveFixCommitMetadataInheritsGlobalAfterUnrelatedRepoSave(t *testing.T) {
	testenv.SetDataDir(t)

	repoPath := t.TempDir()
	globalCfg := DefaultConfig()
	globalCfg.FixCommitAuthor = "Global User <global@example.com>"
	globalCfg.FixCommitCoAuthoredBy = []string{"Global Bot <bot@example.com>"}
	err := SaveGlobalTo(GlobalConfigPath(), globalCfg)
	require.NoError(t, err)

	err = SaveRepoConfigTo(filepath.Join(repoPath, ".roborev.toml"), &RepoConfig{
		DisplayName: "backend",
	})
	require.NoError(t, err)
	rawRepo, err := LoadRawRepo(repoPath)
	require.NoError(t, err)
	assert.False(t, IsKeyInTOMLFile(rawRepo, "fix_commit_author"))
	assert.False(t, IsKeyInTOMLFile(rawRepo, "fix_commit_co_authored_by"))
	saved, err := os.ReadFile(filepath.Join(repoPath, ".roborev.toml"))
	require.NoError(t, err)
	assert.NotContains(t, string(saved), "fix_commit_author")
	assert.NotContains(t, string(saved), "fix_commit_co_authored_by")
	assert.NotContains(t, string(saved), "Author for roborev-owned fix commits")
	assert.NotContains(t, string(saved), "Co-authored-by trailers")

	got, err := ResolveFixCommitMetadata(repoPath, globalCfg)
	require.NoError(t, err)
	assert.Equal(t, FixCommitMetadata{
		Author:    "Global User <global@example.com>",
		CoAuthors: []string{"Global Bot <bot@example.com>"},
	}, got)
}

func TestValidateFixCommitIdentity(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    string
		wantErr string
	}{
		{name: "valid", value: "Example User <user@example.com>", want: "Example User <user@example.com>"},
		{name: "plus address", value: "Example User <user+git@example.com>", want: "Example User <user+git@example.com>"},
		{name: "bare name rejected", value: "Example User", wantErr: "Name <email>"},
		{name: "bare email rejected", value: "user@example.com", wantErr: "Name <email>"},
		{name: "empty rejected", value: " ", wantErr: "empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateFixCommitIdentity(tt.value)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSeverityRank(t *testing.T) {
	assert := assert.New(t)
	assert.Equal(4, SeverityRank("critical"))
	assert.Equal(3, SeverityRank(" High "))
	assert.Equal(2, SeverityRank("medium"))
	assert.Equal(1, SeverityRank("low"))
	assert.Equal(0, SeverityRank(""))
	assert.Equal(0, SeverityRank("urgent"))
}

func TestIsMarkerOnlyOutput(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{"empty", "", false},
		{"whitespace only", "   \n\t  ", false},
		{"marker alone", "SEVERITY_THRESHOLD_MET", true},
		{"marker with surrounding whitespace", "  SEVERITY_THRESHOLD_MET\n", true},
		{"marker with newlines", "\n\nSEVERITY_THRESHOLD_MET\n\n", true},
		{"marker with trailing period", "SEVERITY_THRESHOLD_MET.", true},
		{"marker bold star", "**SEVERITY_THRESHOLD_MET**", true},
		{"marker bold underscore", "__SEVERITY_THRESHOLD_MET__", true},
		{"marker italic star", "*SEVERITY_THRESHOLD_MET*", true},
		{"marker italic underscore", "_SEVERITY_THRESHOLD_MET_", true},
		{"marker bold italic", "***SEVERITY_THRESHOLD_MET***", true},
		{"marker bold with period", "**SEVERITY_THRESHOLD_MET**.", false},
		{"marker as bullet", "- SEVERITY_THRESHOLD_MET", true},
		{"marker as star bullet", "* SEVERITY_THRESHOLD_MET", true},
		{"marker in fenced block", "```\nSEVERITY_THRESHOLD_MET\n```", true},
		{"marker in fenced block with language", "```text\nSEVERITY_THRESHOLD_MET\n```", true},
		{"marker plus prose finding", "SEVERITY_THRESHOLD_MET\n\nThe auth module leaks tokens.", false},
		{"marker plus narration before", "All findings below threshold.\nSEVERITY_THRESHOLD_MET", false},
		{"marker plus narration after", "SEVERITY_THRESHOLD_MET\nNo code changes needed.", false},
		{"marker buried in prose", "I checked the code and SEVERITY_THRESHOLD_MET applies here.", false},
		{"marker plus severity label", "SEVERITY_THRESHOLD_MET\n- High: critical bug", false},
		{"different text only", "All good, no issues.", false},
		{"marker substring inside another word", "PRESEVERITY_THRESHOLD_MET", false},
		{"marker split by newline (gemini quirk)", "SEVERITY_THRESHOLD\n_MET", true},
		{"marker split by double newline (gemini quirk)", "SEVERITY_THRESHOLD\n\n_MET", true},
		{"timestamped marker", "[2026-10-08 07:53am] SEVERITY_THRESHOLD_MET", true},
		{"timestamped marker in fenced block", "```\n[2026-10-08T14:53:00Z] **SEVERITY_THRESHOLD_MET**\n```", true},
		{"timestamped marker as bullet", "- [07:53] SEVERITY_THRESHOLD_MET", true},
		{"timestamped marker plus stamped prose", "[2026-10-08 07:53am] SEVERITY_THRESHOLD_MET\n[2026-10-08 07:53am] The auth module leaks tokens.", false},
		{"non-timestamp bracket before marker", "[note] SEVERITY_THRESHOLD_MET", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsMarkerOnlyOutput(tt.output),
				"IsMarkerOnlyOutput(%q)", tt.output)
		})
	}
}

func TestCIConfig_ResolvedBatchTimeout(t *testing.T) {
	for _, tt := range []struct {
		name, value string
		want        time.Duration
	}{
		{"default", "", 15 * time.Minute},
		{"custom", "5m", 5 * time.Minute},
		{"disabled", "0", 0},
		{"invalid_falls_back", "garbage", 15 * time.Minute},
		{"negative_falls_back", "-5m", 15 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := CIConfig{BatchTimeout: tt.value}
			assert.Equal(t, tt.want, c.ResolvedBatchTimeout())
		})
	}
}

func TestResolveAutoDesignEnabled(t *testing.T) {
	tests := []struct {
		name          string
		repoTOML      string
		globalEnabled bool
		want          bool
	}{
		{name: "disabled by default", globalEnabled: false, want: false},
		{name: "global enabled", globalEnabled: true, want: true},
		{name: "repo enables over global off", repoTOML: "[auto_design_review]\nenabled = true\n", globalEnabled: false, want: true},
		{name: "repo disables over global on", repoTOML: "[auto_design_review]\nenabled = false\n", globalEnabled: true, want: false},
		{name: "repo unset inherits global", repoTOML: "[auto_design_review]\nmin_diff_lines = 5\n", globalEnabled: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := newTempRepo(t, tt.repoTOML)
			cfg := &Config{AutoDesignReview: AutoDesignReviewConfig{Enabled: tt.globalEnabled}}
			assert.Equal(t, tt.want, ResolveAutoDesignEnabled(tmp, cfg))
		})
	}
}

func TestResolveAutoDesignHeuristics_Defaults(t *testing.T) {
	h := ResolveAutoDesignHeuristics(t.TempDir(), &Config{})
	assert := assert.New(t)
	assert.Equal(10, h.MinDiffLines)
	assert.Equal(500, h.LargeDiffLines)
	assert.NotEmpty(h.TriggerPaths)
}

func TestResolveAutoDesignHeuristics_GlobalOverride(t *testing.T) {
	cfg := &Config{AutoDesignReview: AutoDesignReviewConfig{
		AutoDesignHeuristicsConfig: AutoDesignHeuristicsConfig{
			MinDiffLines:   new(20),
			LargeDiffLines: new(1000),
			TriggerPaths:   []string{"foo/**"},
		},
	}}
	h := ResolveAutoDesignHeuristics(t.TempDir(), cfg)
	assert := assert.New(t)
	assert.Equal(20, h.MinDiffLines)
	assert.Equal(1000, h.LargeDiffLines)
	assert.Equal([]string{"foo/**"}, h.TriggerPaths)
}

func TestResolveAutoDesignHeuristics_ZeroDisablesThreshold(t *testing.T) {
	assert := assert.New(t)

	// Repo TOML setting thresholds to 0 must override both defaults and
	// non-zero global settings.
	repoDir := newTempRepo(t, `[auto_design_review]
min_diff_lines = 0
large_diff_lines = 0
large_file_count = 0
`)
	globalCfg := &Config{AutoDesignReview: AutoDesignReviewConfig{
		AutoDesignHeuristicsConfig: AutoDesignHeuristicsConfig{
			MinDiffLines:   new(25),
			LargeDiffLines: new(800),
			LargeFileCount: new(15),
		},
	}}
	h := ResolveAutoDesignHeuristics(repoDir, globalCfg)
	assert.Equal(0, h.MinDiffLines)
	assert.Equal(0, h.LargeDiffLines)
	assert.Equal(0, h.LargeFileCount)
	require.NoError(t, h.Validate())

	// Global TOML setting min_diff_lines = 0 must override built-in defaults.
	globalDir := t.TempDir()
	globalPath := filepath.Join(globalDir, "config.toml")
	require.NoError(t, os.WriteFile(globalPath, []byte("[auto_design_review]\nmin_diff_lines = 0\n"), 0o600))
	loaded, err := LoadGlobalFrom(globalPath)
	require.NoError(t, err)
	h = ResolveAutoDesignHeuristics(t.TempDir(), loaded)
	assert.Equal(0, h.MinDiffLines)
	assert.Equal(500, h.LargeDiffLines, "unset sibling thresholds keep defaults")
}

func TestAutoDesignHeuristics_Validate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*AutoDesignHeuristics)
		wantErr string
	}{
		{name: "defaults valid"},
		{name: "invalid trigger glob", mutate: func(h *AutoDesignHeuristics) { h.TriggerPaths = []string{"["} }, wantErr: "trigger_paths"},
		{name: "invalid skip glob", mutate: func(h *AutoDesignHeuristics) { h.SkipPaths = []string{"["} }, wantErr: "skip_paths"},
		{name: "invalid trigger regex", mutate: func(h *AutoDesignHeuristics) { h.TriggerMessagePatterns = []string{"(unclosed"} }, wantErr: "trigger_message_patterns"},
		{name: "invalid skip regex", mutate: func(h *AutoDesignHeuristics) { h.SkipMessagePatterns = []string{"(unclosed"} }, wantErr: "skip_message_patterns"},
		{name: "negative min_diff_lines", mutate: func(h *AutoDesignHeuristics) { h.MinDiffLines = -1 }, wantErr: "min_diff_lines"},
		{name: "negative large_diff_lines", mutate: func(h *AutoDesignHeuristics) { h.LargeDiffLines = -1 }, wantErr: "large_diff_lines"},
		{name: "negative large_file_count", mutate: func(h *AutoDesignHeuristics) { h.LargeFileCount = -1 }, wantErr: "large_file_count"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := DefaultAutoDesignHeuristics()
			if tt.mutate != nil {
				tt.mutate(&h)
			}
			err := h.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestResolveGlobalAutoDesignHeuristics_IgnoresPerRepo(t *testing.T) {
	cfg := &Config{AutoDesignReview: AutoDesignReviewConfig{
		AutoDesignHeuristicsConfig: AutoDesignHeuristicsConfig{TriggerPaths: []string{"foo/**"}},
	}}
	h := ResolveGlobalAutoDesignHeuristics(cfg)
	assert.Equal(t, []string{"foo/**"}, h.TriggerPaths)
	require.NoError(t, h.Validate())
}

func TestClassifyAgentValidator(t *testing.T) {
	RegisterClassifyAgentValidator(func(name string) error {
		if name != "claude-code" {
			return fmt.Errorf("agent %q does not support structured output; valid: claude-code, codex", name)
		}
		return nil
	})
	t.Cleanup(func() { RegisterClassifyAgentValidator(nil) })
	dir := t.TempDir()

	_, err := ResolveClassifyAgent("gemini", dir, &Config{})
	require.ErrorContains(t, err, "structured output")

	_, err = ResolveBackupClassifyAgent(dir, &Config{ClassifyBackupAgent: "gemini"})
	require.ErrorContains(t, err, "structured output")

	name, err := ResolveBackupClassifyAgent(dir, &Config{ClassifyBackupAgent: "claude-code"})
	require.NoError(t, err)
	assert.Equal(t, "claude-code", name)

	name, err = ResolveBackupClassifyAgent(dir, &Config{})
	require.NoError(t, err, "an unset backup is not validated")
	assert.Empty(t, name)
}

func TestResolveClassifierLimits(t *testing.T) {
	dir := t.TempDir()
	assert.Equal(t, 60*time.Second, ResolveClassifierTimeout(dir, &Config{}), "default timeout")
	assert.Equal(t, 45*time.Second, ResolveClassifierTimeout(dir,
		&Config{AutoDesignReview: AutoDesignReviewConfig{ClassifierTimeoutSeconds: 45}}), "global timeout")
	assert.Equal(t, 20*1024, ResolveClassifierMaxPromptSize(dir, &Config{}), "default prompt size")
	repo := newTempRepo(t, "[auto_design_review]\nclassifier_max_prompt_size = 8192\n")
	assert.Equal(t, 8192, ResolveClassifierMaxPromptSize(repo, &Config{}), "repo prompt size")
}

func TestResolveAutoDesignHeuristics_EmptyListClearsDefaults(t *testing.T) {
	// Explicit empty TOML list (trigger_paths = []) must clear the
	// built-in defaults. Using len(...) > 0 in the overlay would
	// conflate empty-override with unset-inherit and leave the baked-in
	// rules active, preventing users from disabling a heuristic family.
	tmp := newTempRepo(t, `[auto_design_review]
trigger_paths = []
`)
	h := ResolveAutoDesignHeuristics(tmp, &Config{})
	assert.Empty(t, h.TriggerPaths, "explicit empty list must clear defaults")
	// Sibling lists untouched by the repo config still inherit.
	assert.NotEmpty(t, h.SkipPaths)
}

func TestResolveAutoDesignHeuristics_RepoWins(t *testing.T) {
	tmp := newTempRepo(t, `[auto_design_review]
min_diff_lines = 5
trigger_paths = ["bar/**"]
`)
	cfg := &Config{AutoDesignReview: AutoDesignReviewConfig{
		AutoDesignHeuristicsConfig: AutoDesignHeuristicsConfig{
			MinDiffLines: new(20),
			TriggerPaths: []string{"foo/**"},
		},
	}}
	h := ResolveAutoDesignHeuristics(tmp, cfg)
	assert.Equal(t, 5, h.MinDiffLines)
	assert.Equal(t, []string{"bar/**"}, h.TriggerPaths)
}

func TestClassifyWorkflowConfig_FoundByReflectionTag(t *testing.T) {
	cfg := &Config{
		ClassifyAgent:       "claude-code",
		ClassifyModel:       "haiku",
		ClassifyBackupAgent: "codex",
		ClassifyBackupModel: "o-mini",
	}
	assert.Equal(t, "claude-code", lookupFieldByTag(reflect.ValueOf(*cfg), "classify_agent"))
	assert.Equal(t, "haiku", lookupFieldByTag(reflect.ValueOf(*cfg), "classify_model"))
	assert.Equal(t, "codex", lookupFieldByTag(reflect.ValueOf(*cfg), "classify_backup_agent"))
	assert.Equal(t, "o-mini", lookupFieldByTag(reflect.ValueOf(*cfg), "classify_backup_model"))
}

func TestResolveKataContext(t *testing.T) {
	tests := []struct {
		name         string
		repoTOML     string
		globalMode   string
		globalMax    int
		wantMode     string
		wantMaxChars int
	}{
		{name: "defaults", wantMode: KataModeOff, wantMaxChars: 50000},
		{name: "global", globalMode: "current", globalMax: 1234, wantMode: KataModeCurrent, wantMaxChars: 1234},
		{name: "repo overrides global", repoTOML: "[kata_context]\nmode = \"open\"\n", globalMode: "current", globalMax: 999, wantMode: KataModeOpen, wantMaxChars: 999},
		{name: "normalizes unknown and clamps non-positive max", globalMode: "bogus", globalMax: -5, wantMode: KataModeOff, wantMaxChars: 50000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newTempRepo(t, tt.repoTOML)
			g := &Config{}
			g.KataContext.Mode = tt.globalMode
			g.KataContext.MaxChars = tt.globalMax
			kc := ResolveKataContext(dir, g)
			assert.Equal(t, tt.wantMode, kc.Mode)
			assert.Equal(t, tt.wantMaxChars, kc.MaxChars)
		})
	}
}

func TestEmptyHooksOmittedFromMarshal(t *testing.T) {
	data, err := tomlv2.Marshal(DefaultConfig())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "hooks = []",
		"empty hooks must not marshal to a value array that collides with [[hooks]]")
}

func TestNonEmptyHooksRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Hooks = []HookConfig{{Event: "review.*", Type: "kata", Project: "myproj"}}

	data, err := tomlv2.Marshal(cfg)
	require.NoError(t, err)

	var got Config
	require.NoError(t, tomlv2.Unmarshal(data, &got))
	require.Len(t, got.Hooks, 1)
	assert.Equal(t, "review.*", got.Hooks[0].Event)
	assert.Equal(t, "kata", got.Hooks[0].Type)
	assert.Equal(t, "myproj", got.Hooks[0].Project)
}

func TestUserAddedHooksBlockParses(t *testing.T) {
	// Regression: default config + hand-added [[hooks]] must not collide.
	data, err := tomlv2.Marshal(DefaultConfig())
	require.NoError(t, err)
	combined := string(data) + "\n[[hooks]]\nevent = \"review.*\"\ntype = \"kata\"\n"

	var got Config
	require.NoError(t, tomlv2.Unmarshal([]byte(combined), &got))
	require.Len(t, got.Hooks, 1)
}

func TestWriteDefaultGlobalConfigTo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	require.NoError(t, WriteDefaultGlobalConfigTo(path, DefaultConfig()))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(raw)

	// Commented example present, but does not break parsing.
	assert.Contains(t, content, "# [[hooks]]")
	assert.NotContains(t, content, "\nhooks = []")
	var parsed Config
	require.NoError(t, tomlv2.Unmarshal(raw, &parsed))

	// 0600 permissions (Unix mode bits are not preserved on Windows).
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestSaveGlobalToHasNoCommentedExample(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, SaveGlobalTo(path, DefaultConfig()))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "# [[hooks]]",
		"normal rewrites must not reintroduce the commented example")
}

func TestSaveGlobalToRejectsInvalidWebConfig(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*WebConfig)
		wantErr string
	}{
		{
			name: "weak token",
			mutate: func(web *WebConfig) {
				web.AuthToken = "weak"
			},
			wantErr: "base64url-encoded 32-byte",
		},
		{
			name: "non-loopback listener without origins",
			mutate: func(web *WebConfig) {
				web.Listen = "0.0.0.0:7374"
			},
			wantErr: "allowed_origins",
		},
		{
			name: "unauthenticated public origin",
			mutate: func(web *WebConfig) {
				web.PublicOrigin = "https://reviews.example.com"
			},
			wantErr: "auth token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, SaveGlobalTo(path, DefaultConfig()))
			before, err := os.ReadFile(path)
			require.NoError(t, err)

			cfg := DefaultConfig()
			tt.mutate(&cfg.Web)
			err = SaveGlobalTo(path, cfg)

			require.ErrorContains(t, err, tt.wantErr)
			after, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, before, after)
		})
	}
}

func TestWebConfigDefaultsAndSensitiveToken(t *testing.T) {
	cfg := DefaultConfig()
	assert.True(t, cfg.Web.Enabled)
	assert.Equal(t, "127.0.0.1:0", cfg.Web.Listen)
	assert.True(t, IsSensitiveKey("web.auth_token"))
	assert.Equal(t, "****cret", MaskValue("test-secret"))
}

func TestWebConfigNormalization(t *testing.T) {
	const strongToken = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
	const remote = "[web]\nlisten = '0.0.0.0:7374'\n"
	const token = "auth_token = '" + strongToken + "'\n"
	const listed = "allowed_origins = ['http://server.local:7374']\n"
	tests := []struct {
		name         string
		contents     string
		wantOrigin   string
		wantAllowed  []string
		wantAuthMode string
		wantErr      string
	}{
		{
			name: "canonical listed origins", contents: remote + token +
				"allowed_origins = ['HTTP://SERVER.LOCAL:80', 'https://reviews.example.com:443', 'http://192.0.2.10:7374', 'http://server.local:08080', 'http://server.local:080', 'https://server.local:0443']",
			wantAllowed: []string{"http://server.local", "https://reviews.example.com", "http://192.0.2.10:7374", "http://server.local:8080", "http://server.local", "https://server.local"},
		},
		{
			name: "shared key remote bind", contents: "auth_key = '" + strings.Repeat("a", 64) + "'\n" + remote + listed,
			wantAllowed: []string{"http://server.local:7374"},
		},
		{name: "no credential", contents: remote + listed, wantErr: "auth token"},
		{name: "loopback bind without token", contents: "[web]\n" + listed, wantErr: "auth token"},
		{name: "proxy with list", contents: "[web]\nauth_mode = 'proxy'\npublic_origin = 'https://reviews.example.com'\n" + listed, wantErr: "allowed_origins"},
		{name: "listed loopback", contents: remote + token + "allowed_origins = ['http://[::1]']", wantAllowed: []string{"http://[::1]"}},
		{name: "canonical IPv6", contents: remote + token + "allowed_origins = ['http://[2001:0db8:0:0:0:0:0:1]:7374']", wantAllowed: []string{"http://[2001:db8::1]:7374"}},
		{name: "international hostname", contents: remote + token + "allowed_origins = ['https://bücher.example']", wantErr: "punycode"},
		{name: "listed path", contents: remote + token + "allowed_origins = ['http://server.local/path']", wantErr: "web origin must be an exact"},
		{name: "listed wildcard", contents: remote + token + "allowed_origins = ['https://*.example.com']", wantErr: "expected an exact"},
		{name: "listed invalid port", contents: remote + token + "allowed_origins = ['http://server.local:65536']", wantErr: "port"},
		{name: "loopback defaults", contents: "[web]\nlisten = \"127.0.0.1:0\"\n"},
		{name: "canonical public origin", contents: "[web]\npublic_origin = \"HTTPS://REVIEWS.EXAMPLE.COM:443\"\nauth_token = \"" + strongToken + "\"\n", wantOrigin: "https://reviews.example.com"},
		{name: "shared key public origin", contents: "auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n[web]\npublic_origin = \"https://reviews.example.com\"\n", wantOrigin: "https://reviews.example.com"},
		{name: "reject shared key remote HTTP", contents: "auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n[web]\npublic_origin = \"http://reviews.example.com\"\n", wantErr: "HTTPS"},
		{name: "proxy authentication", contents: "[web]\nlisten = \"127.0.0.1:7374\"\npublic_origin = \"https://reviews.example.com\"\nauth_mode = \"proxy\"\n", wantOrigin: "https://reviews.example.com", wantAuthMode: WebAuthModeProxy},
		{name: "reject unknown auth mode", contents: "[web]\nauth_mode = \"trusted\"\n", wantErr: "auth mode"},
		{name: "reject proxy mode without origin", contents: "[web]\nauth_mode = \"proxy\"\n", wantErr: "public origin"},
		{name: "reject proxy mode over HTTP", contents: "[web]\npublic_origin = \"http://127.0.0.1:7374\"\nauth_mode = \"proxy\"\n", wantErr: "HTTPS"},
		{name: "reject proxy mode with inline token", contents: "[web]\npublic_origin = \"https://reviews.example.com\"\nauth_mode = \"proxy\"\nauth_token = \"" + strongToken + "\"\n", wantErr: "must not configure"},
		{name: "reject proxy mode with token file", contents: "[web]\npublic_origin = \"https://reviews.example.com\"\nauth_mode = \"proxy\"\nauth_token_file = \"/does/not/need/to/exist\"\n", wantErr: "must not configure"},
		{name: "reject origin path", contents: "[web]\npublic_origin = \"https://reviews.example.com/path\"\n", wantErr: "origin"},
		{name: "reject origin userinfo", contents: "[web]\npublic_origin = \"https://user@reviews.example.com\"\n", wantErr: "origin"},
		{name: "reject remote HTTP", contents: "[web]\npublic_origin = \"http://reviews.example.com\"\n", wantErr: "HTTPS"},
		{name: "reject unauthenticated proxy origin", contents: "[web]\nlisten = \"127.0.0.1:7374\"\npublic_origin = \"https://reviews.example.com\"\n", wantErr: "auth token"},
		{name: "reject unauthenticated remote bind", contents: "[web]\nlisten = \"0.0.0.0:7374\"\npublic_origin = \"https://reviews.example.com\"\n", wantErr: "allowed_origins"},
		{name: "reject weak remote token", contents: "[web]\nlisten = \"127.0.0.1:7374\"\npublic_origin = \"https://reviews.example.com\"\nauth_token = \"secret\"\n", wantErr: "base64url-encoded 32-byte"},
		{name: "reject empty origin hostname", contents: "[web]\npublic_origin = \"https://:443\"\nauth_token = \"" + strongToken + "\"\n", wantErr: "origin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tt.contents), 0o600))
			cfg, err := LoadGlobalFrom(path)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOrigin, cfg.Web.PublicOrigin)
			assert.Equal(t, tt.wantAllowed, cfg.Web.AllowedOrigins)
			assert.Equal(t, tt.wantAuthMode, cfg.Web.AuthMode)
		})
	}
}

func TestWebAllowedOriginsCredentialSources(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	keyFile := filepath.Join(dir, "key")
	key := strings.Repeat("a", 64)
	writeSecretFixture(t, tokenFile, "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY")
	writeSecretFixture(t, keyFile, key)
	for _, tc := range []struct{ name, global, web string }{
		{"token file", "", fmt.Sprintf("auth_token_file = %q", tokenFile)},
		{"key file", fmt.Sprintf("auth_key_file = %q", keyFile), ""},
		{"environment", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "environment" {
				t.Setenv("ROBOREV_AUTH_KEY", key)
			}
			path := filepath.Join(t.TempDir(), "config.toml")
			contents := tc.global + "\n[web]\nlisten = '0.0.0.0:7374'\nallowed_origins = ['http://server.local']\n" + tc.web
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			cfg, err := LoadGlobalFrom(path)
			require.NoError(t, err)
			assert.Equal(t, []string{"http://server.local"}, cfg.Web.AllowedOrigins)
		})
	}
}

func TestWebConfigBasePathNormalization(t *testing.T) {
	tests := []struct {
		name         string
		basePath     string
		wantBasePath string
		wantErr      string
	}{
		{name: "empty", basePath: "", wantBasePath: ""},
		{name: "canonical", basePath: "/roborev-ci", wantBasePath: "/roborev-ci"},
		{name: "missing leading slash", basePath: "roborev-ci", wantErr: "absolute"},
		{name: "trailing slash", basePath: "/roborev-ci/", wantErr: "trailing"},
		{name: "query", basePath: "/roborev-ci?tab=all", wantErr: "query"},
		{name: "fragment", basePath: "/roborev-ci#reviews", wantErr: "fragment"},
		{name: "dot segment", basePath: "/roborev/./ci", wantErr: "canonical"},
		{name: "dot dot segment", basePath: "/roborev/../ci", wantErr: "canonical"},
		{name: "percent escape", basePath: "/ui%2Freviews", wantErr: "percent escapes"},
		{name: "backslash", basePath: `/ui\reviews`, wantErr: "backslashes"},
		{name: "control character", basePath: "/ui\t/reviews", wantErr: "control characters"},
		{name: "leading whitespace", basePath: " /ui", wantErr: "surrounding whitespace"},
		{name: "trailing whitespace", basePath: "/ui ", wantErr: "surrounding whitespace"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			contents := "[web]\nbase_path = " + fmt.Sprintf("%q", tt.basePath) + "\n"
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))

			cfg, err := LoadGlobalFrom(path)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBasePath, cfg.Web.BasePath)
		})
	}
}

func TestWebAuthTokenFile(t *testing.T) {
	const strongToken = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
	terminalToken := strongToken + "\n"
	emptyToken := ""
	multipleLineToken := strongToken + "\nsecond-line\n"
	whitespaceToken := strongToken + " "
	malformedToken := "not-a-token"
	inlineToken := strongToken

	tests := []struct {
		name         string
		fileContents *string
		inlineToken  string
		wantToken    string
		wantErr      string
	}{
		{name: "terminal newline is accepted", fileContents: &terminalToken, wantToken: strongToken},
		{name: "missing file fails closed", fileContents: nil, wantErr: "read web auth token file"},
		{name: "empty file fails closed", fileContents: &emptyToken, wantErr: "file is empty"},
		{name: "multiple lines fail closed", fileContents: &multipleLineToken, wantErr: "single token"},
		{name: "whitespace fails closed", fileContents: &whitespaceToken, wantErr: "single token"},
		{name: "malformed token fails closed", fileContents: &malformedToken, wantErr: "base64url-encoded 32-byte"},
		{name: "inline and file are mutually exclusive", fileContents: &inlineToken, inlineToken: strongToken, wantErr: "mutually exclusive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokenPath := filepath.Join(t.TempDir(), "web-token")
			if tt.fileContents != nil {
				writeSecretFixture(t, tokenPath, *tt.fileContents)
			}
			configPath := filepath.Join(t.TempDir(), "config.toml")
			contents := "[web]\nlisten = \"127.0.0.1:7374\"\nauth_token_file = " + fmt.Sprintf("%q", tokenPath) + "\n"
			if tt.inlineToken != "" {
				contents += "auth_token = " + fmt.Sprintf("%q", tt.inlineToken) + "\n"
			}
			require.NoError(t, os.WriteFile(configPath, []byte(contents), 0o600))

			cfg, err := LoadGlobalFrom(configPath)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, cfg.Web.AuthToken)
			assert.Equal(t, tokenPath, cfg.Web.AuthTokenFile)
			resolved, err := cfg.Web.ResolveAuthToken()
			require.NoError(t, err)
			assert.Equal(t, tt.wantToken, resolved)
		})
	}
}

func TestRemoteWebConfigAcceptsTokenFile(t *testing.T) {
	const strongToken = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeSecretFixture(t, filepath.Join(home, "web-token"), strongToken+"\n")
	tokenPath := "~/web-token"
	cfg := loadGlobalTOML(t, "[web]\npublic_origin = \"https://reviews.example.com\"\nauth_token_file = "+fmt.Sprintf("%q", tokenPath)+"\n")
	resolved, err := cfg.Web.ResolveAuthToken()
	require.NoError(t, err)
	assert.Equal(t, strongToken, resolved)
}

func TestDisabledWebConfigIgnoresInactiveSettings(t *testing.T) {
	for _, settings := range []string{
		"base_path = \"not-an-absolute-path/\"\nauth_token_file = \"/path/that/does/not/exist\"\n",
		"listen = \"not-a-listener\"\npublic_origin = \"not-an-origin\"\nauth_mode = \"unknown\"\nauth_token = \"weak\"\n",
	} {
		assert.False(t, loadGlobalTOML(t, "[web]\nenabled = false\n"+settings).Web.Enabled)
	}
}

func TestPostCommitBatchGlobalDefaults(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`post_commit_batch_size = 5`), 0o600))
	for _, tt := range []struct {
		name, repo string
		want       int
	}{
		{"global", "", 5},
		{"unrelated repo setting inherits", `agent = "test"`, 5},
		{"repo overrides", `post_commit_batch_size = 3`, 3},
		{"repo disables", `post_commit_batch_size = 1`, 1},
		{"explicit zero disables", `post_commit_batch_size = 0`, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newTempRepo(t, tt.repo)
			got, err := ResolvePostCommitBatchSizeWithError(repo)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolvePostCommitQuietPeriod(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`post_commit_quiet_period = "5m"`), 0o600))
	for _, tt := range []struct {
		name, repo string
		want       time.Duration
		invalid    bool
	}{
		{"global", "", 5 * time.Minute, false},
		{"repo overrides", `post_commit_quiet_period = "30s"`, 30 * time.Second, false},
		{"repo zero disables", `post_commit_quiet_period = "0"`, 0, false},
		{"repo empty disables", `post_commit_quiet_period = ""`, 0, false},
		{"negative rejected", `post_commit_quiet_period = "-1m"`, 0, true},
		{"invalid rejected", `post_commit_quiet_period = "soon"`, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolvePostCommitQuietPeriod(newTempRepo(t, tt.repo))
			if tt.invalid {
				require.ErrorContains(t, err, "post_commit_quiet_period")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPostCommitQuietPeriodValidation(t *testing.T) {
	for _, value := range []string{"-1m", "soon"} {
		t.Run(value, func(t *testing.T) {
			require.ErrorContains(t, (&Config{PostCommitQuietPeriod: value}).Validate(), "post_commit_quiet_period")
			require.ErrorContains(t, (&RepoConfig{PostCommitQuietPeriod: value}).Validate(), "post_commit_quiet_period")
		})
	}
}

func TestPostCommitBatchingInheritsGlobalAfterRepoSave(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("post_commit_batch_size = 5\npost_commit_quiet_period = \"5m\"\n"), 0o600))
	repo := newTempRepo(t, "")
	require.NoError(t, SaveRepoConfigTo(filepath.Join(repo, ".roborev.toml"), &RepoConfig{Agent: "test"}))

	size, err := ResolvePostCommitBatchSizeWithError(repo)
	require.NoError(t, err)
	assert.Equal(t, 5, size)
	period, err := ResolvePostCommitQuietPeriod(repo)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, period)
}

func TestLoadGlobalCheckLogDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, tc := range []struct {
		name, dir string
		valid     bool
	}{
		{"unset", "", true},
		{"absolute", filepath.Join(t.TempDir(), "logs"), true},
		{"relative", "logs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte("[ci]\ncheck_log_dir = "+strconv.Quote(tc.dir)+"\n"), 0o600))
			cfg, err := LoadGlobalFrom(path)
			validationConfig := DefaultConfig()
			validationConfig.CI.CheckLogDir = tc.dir
			validationErr := validationConfig.Validate()
			if tc.valid {
				require.NoError(t, err)
				assert.NoError(t, validationErr)
				assert.Equal(t, tc.dir, cfg.CI.CheckLogDir)
			} else {
				require.ErrorContains(t, err, "check_log_dir must be an absolute path")
				assert.ErrorContains(t, validationErr, "check_log_dir must be an absolute path")
			}
		})
	}
}

func TestResolveIsolateReviews(t *testing.T) {
	for _, tc := range []struct {
		name   string
		global *Config
		repo   string
		want   bool
	}{
		{name: "nil defaults"},
		{name: "defaults", global: DefaultConfig()},
		{name: "global true", global: &Config{IsolateReviews: true}, want: true},
		{name: "repo true", repo: "isolate_reviews = true", want: true},
		{name: "repo false wins", global: &Config{IsolateReviews: true}, repo: "isolate_reviews = false"},
		{name: "unrelated config inherits", global: &Config{IsolateReviews: true}, repo: "review_agent = 'test'", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newTempRepo(t, tc.repo)
			assert.Equal(t, tc.want, ResolveIsolateReviews(dir, tc.global))
		})
	}
}

func TestResolveReviewAvoidAuthorAgent(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name   string
		global *Config
		repo   *RepoConfig
		want   bool
	}{
		{name: "nil defaults"},
		{name: "defaults", global: DefaultConfig(), repo: &RepoConfig{}},
		{name: "global true", global: &Config{ReviewAvoidAuthorAgent: true}, repo: &RepoConfig{}, want: true},
		{name: "repo true", global: &Config{}, repo: &RepoConfig{ReviewAvoidAuthorAgent: &on}, want: true},
		{name: "repo false wins", global: &Config{ReviewAvoidAuthorAgent: true}, repo: &RepoConfig{ReviewAvoidAuthorAgent: &off}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResolveReviewAvoidAuthorAgentFromConfig(tc.repo, tc.global))
		})
	}
}

func TestLoadGlobalPreservesClientSettingsWithInvalidDaemonConfig(t *testing.T) {
	for _, tc := range []struct {
		section, contents string
		installations     map[string]int64
	}{
		{"web", "[web]\nauth_token_file = 'missing-token'\n[ci.github_app_installations]\nExample = 1\n", map[string]int64{"example": 1}},
		{"search", "[search.embeddings]\nbase_url = 'https://example.test/v1'\n", nil},
		{"remote", "[remote]\nenabled = true\n", nil},
		{"budget", "[budget]\nenabled = true\n", nil},
		{"ci", "[ci.github_app_installations]\nExample = 1\nexample = 2\n", nil},
	} {
		t.Run(tc.section, func(t *testing.T) {
			assert := assert.New(t)
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)
			path := filepath.Join(dir, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("hook_timeout_seconds = 17\n"+tc.contents), 0o600))
			cfg, err := LoadGlobal()
			require.NoError(t, err)
			assert.Equal(17, cfg.HookTimeoutSeconds)
			_, err = LoadGlobalFrom(path)
			require.ErrorContains(t, err, "["+tc.section+"]")

			warnings := cfg.DaemonConfigWarnings()
			require.Len(t, warnings, 1)
			assert.Contains(warnings[0].Error(), "["+tc.section+"]")
			if tc.installations != nil {
				assert.Equal(tc.installations, cfg.CI.GitHubAppInstallations)
			}
		})
	}
}

func TestLoadRepoConfigAllowsUnknownReviewModeAndHook(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"), []byte(`post_commit_review = "brnach"
[[hooks]]
type = "webhok"`), 0o600))
	cfg, err := LoadRepoConfig(dir)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "brnach", cfg.PostCommitReview)
}

func TestReportsNoChanges(t *testing.T) {
	for _, report := range []string{
		SeverityThresholdMarker, "No edits.\nNO_CHANGES_MADE",
		"[07:53] NO_CHANGES_MADE", "- NO_CHANGES_MADE", "**NO_CHANGES_MADE**", "`NO_CHANGES_MADE`.",
	} {
		assert.True(t, ReportsNoChanges(report), report)
	}
	assert.False(t, ReportsNoChanges("NO_CHANGES_MADE\nActually committed."))
}
