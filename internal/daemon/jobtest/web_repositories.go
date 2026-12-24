package jobtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// PathWithOnlyGit leaves only git on PATH, so no installed agent is found.
// It needs symlinks, so callers skip Windows.
func PathWithOnlyGit(t *testing.T) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Symlink(gitPath, filepath.Join(dir, "git")))
	t.Setenv("PATH", dir)
}
