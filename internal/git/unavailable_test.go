package git_test

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGitUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, git.GitUnavailable(ctx, exec.ErrNotFound))
	err := git.GitUnavailable(t.Context(), fmt.Errorf("lookup: %w", exec.ErrNotFound))
	require.ErrorContains(t, err, "can't run Git")
	require.ErrorContains(t, err, "git-scm.com/downloads")
	require.NoError(t, git.GitUnavailable(t.Context(), errors.New("other error")))
	require.NoError(t, git.GitUnavailable(t.Context(), &gitcmd.GitError{Err: fmt.Errorf("start: %w", syscall.EAGAIN)}))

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
				require.ErrorContains(t, git.GitUnavailable(t.Context(), err), "can't run Git")
			} else {
				require.NoError(t, git.GitUnavailable(t.Context(), err))
			}
		})
	}
}

func TestGitUnavailableMissingDirectoryAndGit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	t.Setenv("PATH", t.TempDir())
	_, err := gitrepo.Root(t.Context(), dir)
	require.Error(t, err)
	require.NoError(t, git.GitUnavailable(t.Context(), err))
}
