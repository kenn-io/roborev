package config_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRepoConfigPathStartsGitOnlyForAConfigToInherit(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	repo.Run("worktree", "add", "--detach", worktree)

	started := filepath.Join(t.TempDir(), "started")
	script := "#!/bin/sh\necho git >> '" + started + "'\nexit 1\n"
	if runtime.GOOS == "windows" {
		script = "@echo off\r\necho git >> \"" + started + "\"\r\nexit /b 1\r\n"
	}
	t.Cleanup(testutil.MockBinaryInPath(t, "git", script))

	local := filepath.Join(worktree, ".roborev.toml")
	assert.Equal(t, local, config.RepoConfigPath(worktree))
	assert.NoFileExists(t, started, "the main checkout has no config, so there is nothing to ask Git")

	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"), nil, 0o600))
	config.RepoConfigPath(worktree)
	assert.FileExists(t, started, "Git decides whether a config in the main checkout is inherited")
}

func TestRepoConfigPathFollowsSymlinkedWorktreeWithRelativeGitPaths(t *testing.T) {
	// The link's neighbor looks like the worktree's main checkout but has no config.
	actual, decoy := t.TempDir(), t.TempDir()
	for _, dir := range []string{actual, decoy} {
		repo := testutil.InitTestGitRepo(t, filepath.Join(dir, "main"))
		repo.Run("worktree", "add", "--detach", filepath.Join(dir, "wt"))
	}
	worktree := filepath.Join(actual, "wt")
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: ../main/.git/worktrees/wt\n"), 0o600))
	inherited := filepath.Join(actual, "main", ".roborev.toml")
	require.NoError(t, os.WriteFile(inherited, nil, 0o600))
	link := filepath.Join(decoy, "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	want, err := os.Stat(inherited)
	require.NoError(t, err)
	got, err := os.Stat(config.RepoConfigPath(link))
	require.NoError(t, err)
	assert.True(t, os.SameFile(want, got), "the real main checkout's config is inherited")
}
