package clitest

import (
	"path/filepath"
	"runtime"
	"testing"

	"go.kenn.io/roborev/internal/testutil"
)

// InitNoDaemonSetup prepares the environment for init --no-daemon tests:
// isolated HOME, fake roborev binary, and chdir to a test repo.
func InitNoDaemonSetup(t *testing.T) *testutil.TestRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the roborev stub is a shell script, and some cases create symlinks")
	}

	tmpHome := t.TempDir()
	tmpXDGConfig := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", tmpXDGConfig)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join(tmpHome, ".roborev"))

	repo := testutil.NewTestRepo(t)
	t.Cleanup(testutil.MockBinaryInPath(t, "roborev", "#!/bin/sh\nexit 0\n"))
	t.Cleanup(repo.Chdir())

	return repo
}

func SetupIgnoredHooks(t *testing.T) (*testutil.TestRepo, string) {
	t.Helper()
	repo := InitNoDaemonSetup(t)
	cfg := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	global := t.TempDir()
	repo.RunGit("config", "--file", cfg, "core.hooksPath", global)
	return repo, global
}
