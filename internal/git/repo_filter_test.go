package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepoFilterSymlinkConflict(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(NewTestRepo(t).Dir)
	require.NoError(t, err)
	old := filepath.Join(root, "old")
	require.NoError(t, os.Mkdir(old, 0o755))
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(old, alias); err != nil {
		t.Skip(err)
	}
	_, err = ResolveRepoFilter(t.Context(), alias, alias, func(path string) (string, error) {
		if path == root || path == old {
			return path, nil
		}
		return "", nil
	})
	require.ErrorContains(t, err, old)
	require.ErrorContains(t, err, "inside registered repository")
}
