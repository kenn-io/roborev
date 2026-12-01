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

func TestUpdateGlobalFieldsRejectsUnsupportedTOMLEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "exclude_patterns = [\n  'old/**', # retain this comment\n]\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	err := UpdateGlobalFields(path, map[string]any{"exclude_patterns": []string{"new/**"}})
	require.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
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
