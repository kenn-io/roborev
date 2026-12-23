package daemon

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

func TestTrustedGitReadsTrustSettingsOncePerEnvironment(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	traces := t.TempDir()
	// Only Git processes that read the global config write a trace. The daemon's
	// own commands ignore that config, so each trace is one read of the settings.
	useGlobalConfig := func(trusted string) {
		path := filepath.Join(t.TempDir(), "gitconfig")
		content := fmt.Sprintf("[safe]\n\tdirectory = %s\n[trace2]\n\teventTarget = %s\n", trusted, filepath.ToSlash(traces))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		t.Setenv("GIT_CONFIG_GLOBAL", path)
	}
	trusted := func() string {
		out, err := trustedGit().Output(t.Context(), repo.Path(), "config", "--get-all", "safe.directory")
		require.NoError(t, err)
		return string(out)
	}
	reads := func() int {
		entries, err := os.ReadDir(traces)
		require.NoError(t, err)
		return len(entries)
	}

	useGlobalConfig("/first")
	assert.Contains(t, trusted(), "/first")
	trusted() // The second command finishes filling the cache.
	first := reads()
	require.Positive(t, first)

	trusted()
	wt, err := createWorkerWorktree(t.Context(), repo.Path(), "HEAD", gitworktree.Options{})
	require.NoError(t, err)
	require.NoError(t, wt.Close(t.Context()))
	assert.Equal(t, first, reads(), "later commands and worktrees reuse the settings")

	useGlobalConfig("/second")
	assert.Contains(t, trusted(), "/second")
	assert.Greater(t, reads(), first, "a new environment reads the settings again")
}
