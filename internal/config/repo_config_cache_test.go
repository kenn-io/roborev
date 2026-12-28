package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoConfigCacheMatchesLoadRepoConfigAcrossEdits(t *testing.T) {
	dir := t.TempDir()
	var cache RepoConfigCache
	load := func() *RepoConfig {
		t.Helper()
		want, wantErr := LoadRepoConfig(dir)
		got, err := cache.Load(t.Context(), dir)
		assert.Equal(t, wantErr, err)
		assert.Equal(t, want, got)
		return got
	}

	assert.Nil(t, load(), "a missing file has no config")

	writeRepoConfigStr(t, dir, `review_guidelines = "aaaa"`)
	first := load()
	require.NotNil(t, first)
	assert.Same(t, first, load(), "unchanged bytes reuse the parsed config")

	// Same size as the previous contents, so only the bytes tell them apart.
	writeRepoConfigStr(t, dir, `review_guidelines = "bbbb"`)
	edited := load()
	require.NotNil(t, edited)
	assert.Equal(t, "bbbb", edited.ReviewGuidelines)

	writeRepoConfigStr(t, dir, `review_guidelines = `)
	_, err := cache.Load(t.Context(), dir)
	require.Error(t, err)
	load()

	require.NoError(t, os.Remove(filepath.Join(dir, ".roborev.toml")))
	assert.Nil(t, load())
}
