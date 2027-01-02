package checkouts

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitworktree "go.kenn.io/kit/git/worktree"

	"go.kenn.io/roborev/internal/testutil"
)

func TestTrustedGitRemembersTrustSettingsUntilTheyChange(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	traces := t.TempDir()
	// Only Git processes that read the global config write a trace. The daemon's
	// own commands ignore that config, so each trace is one read of the settings.
	writeConfig := func(path, trusted string) {
		content := fmt.Sprintf("[safe]\n\tdirectory = %s\n[trace2]\n\teventTarget = %s\n", trusted, filepath.ToSlash(traces))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	path := filepath.Join(t.TempDir(), "gitconfig")
	writeConfig(path, "/first")
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	trusted := func() string {
		out, err := TrustedGit().Output(t.Context(), repo.Path(), "config", "--get-all", "safe.directory")
		require.NoError(t, err)
		return string(out)
	}
	reads := func() int {
		entries, err := os.ReadDir(traces)
		require.NoError(t, err)
		return len(entries)
	}

	assert.Contains(t, trusted(), "/first")
	trusted() // The second command finishes filling the cache.
	first := reads()
	require.Positive(t, first)

	trusted()
	wt, err := CreateWorkerWorktree(t.Context(), repo.Path(), "HEAD", gitworktree.Options{})
	require.NoError(t, err)
	require.NoError(t, wt.Close(t.Context()))
	assert.Equal(t, first, reads(), "later commands and worktrees reuse the settings")

	writeConfig(path, "/second")
	changed := trusted()
	assert.Contains(t, changed, "/second", "an edited config takes effect at once")
	assert.NotContains(t, changed, "/first")

	other := filepath.Join(t.TempDir(), "gitconfig")
	writeConfig(other, "/third")
	t.Setenv("GIT_CONFIG_GLOBAL", other)
	assert.Contains(t, trusted(), "/third", "a new environment reads its own settings")
}

func TestWorkerWorktreeCapturePatchHonorsGlobalExcludesFile(t *testing.T) {
	dir := t.TempDir()
	excludes := filepath.Join(dir, "global-ignore")
	require.NoError(t, os.WriteFile(excludes, []byte(".env.local\n"), 0o600))
	globalCfg := filepath.Join(dir, "gitconfig")
	require.NoError(t, os.WriteFile(globalCfg, []byte(fmt.Sprintf("[core]\n\texcludesFile = %s\n", filepath.ToSlash(excludes))), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	repo := testutil.NewTestRepoWithCommit(t)
	wt, err := CreateWorkerWorktree(t.Context(), repo.Path(), "HEAD", gitworktree.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wt.Close(t.Context()) })

	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".env.local"), []byte("API_SECRET=topsecret\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "fix.go"), []byte("package fix\n"), 0o600))

	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)
	assert.Contains(t, patch, "fix.go")
	assert.NotContains(t, patch, ".env.local")
	assert.NotContains(t, patch, "topsecret")
}
