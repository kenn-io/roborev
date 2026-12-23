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
