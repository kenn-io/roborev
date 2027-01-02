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
