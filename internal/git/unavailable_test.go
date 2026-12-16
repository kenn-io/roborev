package git_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGitUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.NoError(t, git.GitUnavailable(ctx, exec.ErrNotFound))
	assert.ErrorContains(t, git.GitUnavailable(t.Context(), fmt.Errorf("lookup: %w", exec.ErrNotFound)), "can't run Git")
	assert.NoError(t, git.GitUnavailable(t.Context(), errors.New("other error")))

	for _, tc := range []struct {
		name, script            string
		missingDir, unavailable bool
	}{
		{"exit 1", "#!/bin/sh\nexit 1\n", false, true},
		{"exit 128", "#!/bin/sh\nexit 128\n", false, false},
		{"missing interpreter", "#!/no/such/interpreter\n", false, true},
		{"missing directory", "#!/bin/sh\nexit 1\n", true, false},
		{"signal", "#!/bin/sh\nkill -KILL $$\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("shell script stub")
			}
			dir := t.TempDir()
			t.Cleanup(testutil.MockBinaryInPath(t, "git", tc.script))
			if tc.missingDir {
				dir = filepath.Join(dir, "missing")
			}
			_, err := gitrepo.Root(t.Context(), dir)
			require.Error(t, err)
			if tc.unavailable {
				assert.ErrorContains(t, git.GitUnavailable(t.Context(), err), "can't run Git")
			} else {
				assert.NoError(t, git.GitUnavailable(t.Context(), err))
			}
		})
	}
}

func TestGitUnavailableMissingDirectoryAndGit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	t.Setenv("PATH", t.TempDir())
	_, err := gitrepo.Root(t.Context(), dir)
	require.Error(t, err)
	assert.NoError(t, git.GitUnavailable(t.Context(), err))
}

func TestGitUnavailableInaccessibleDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions cannot be tested")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	_, err := gitrepo.Root(t.Context(), dir)
	require.Error(t, err)
	assert.NoError(t, git.GitUnavailable(t.Context(), err))
}
