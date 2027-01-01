package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobLogRetentionDaysDefaultAndZeroOverride(t *testing.T) {
	assert.Equal(t, DefaultJobLogRetentionDays, DefaultConfig().JobLogRetentionDays)
	assert.Equal(t, 30, DefaultJobLogRetentionDays)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("max_workers = 2\n"), 0o600))
	loaded, err := LoadGlobalFrom(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, 30, loaded.JobLogRetentionDays, "omitted setting should use finite default")

	require.NoError(t, os.WriteFile(cfgPath, []byte("job_log_retention_days = 0\n"), 0o600))
	keepForever, err := LoadGlobalFrom(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, 0, keepForever.JobLogRetentionDays, "explicit 0 should disable retention")
}

func TestAgentEnvAllowlistValidationAndScope(t *testing.T) {
	valid := DefaultConfig()
	valid.AgentEnvAllowlist = []string{"PATH", "HOME", "OPENAI_API_KEY"}
	require.NoError(t, valid.Validate())

	for _, bad := range [][]string{{""}, {"   "}, {"FOO=bar"}, {"FOO\nBAR"}} {
		cfg := DefaultConfig()
		cfg.AgentEnvAllowlist = bad
		require.Error(t, cfg.Validate(), "expected error for %q", bad)
	}

	// Both LoadGlobalClientFrom (local/CI) and LoadGlobalFrom (daemon/hot reload)
	// reject invalid or blank allowlist entries.
	for _, content := range []string{
		"agent_env_allowlist = [\"FOO=bar\"]\n",
		"agent_env_allowlist = [\"   \"]\n",
	} {
		badCfgPath := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(badCfgPath, []byte(content), 0o600))
		_, err := LoadGlobalClientFrom(badCfgPath)
		require.ErrorContains(t, err, "agent_env_allowlist")
		_, err = LoadGlobalFrom(badCfgPath)
		require.ErrorContains(t, err, "agent_env_allowlist")
	}

	// Repository configs must not be allowed to set agent_env_allowlist.
	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, ".roborev.toml"),
		[]byte("agent_env_allowlist = [\"PATH\"]\n"),
		0o600,
	))
	_, err := LoadRepoConfig(repoDir)
	require.ErrorContains(t, err, "global-only")
}
