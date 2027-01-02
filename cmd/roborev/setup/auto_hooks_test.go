package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHookMaintenanceSymlinkTargets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	for _, action := range []string{"auto-install", "automatic-repair", "explicit-repair"} {
		for _, target := range []string{"worktree", "git dir", "dangling"} {
			t.Run(action+"/"+target, func(t *testing.T) {
				assert := assert.New(t)
				repo := testutil.NewTestRepoWithCommit(t)
				stale := "#!/bin/sh\n# roborev pre-push hook v0\n" +
					"ROBOREV=\"/old/roborev\"\n\"$ROBOREV\" post-commit --flush-push\n"
				repo.CommitFile(".githooks/pre-push", stale, "Add tracked hook")
				hookTarget := filepath.Join(repo.Root, ".githooks", "pre-push")
				switch target {
				case "git dir":
					hookTarget = filepath.Join(repo.GitDir, "managed-pre-push")
					require.NoError(t, os.WriteFile(hookTarget, []byte(stale), 0o755))
				case "dangling":
					hookTarget = filepath.Join(repo.Root, ".githooks", "missing")
				}
				root := filepath.Join(t.TempDir(), "wt")
				repo.Run("worktree", "add", "--detach", root)
				require.NoError(t, os.Symlink(hookTarget, repo.GetHookPath("pre-push")))
				// A managed post-commit makes a missing pre-push eligible for install.
				repo.WriteHook(githook.GeneratePostCommit())
				if action == "auto-install" {
					githook.AutoInstall(t.Context(), root)
				} else {
					t.Chdir(root)
					binary, err := os.Executable()
					require.NoError(t, err)
					cmd := InstallHookCmd()
					args := []string{"repair", "--binary", binary}
					if action == "automatic-repair" {
						args = append(args, "--git-dir-only")
					}
					cmd.SetArgs(args)
					require.NoError(t, cmd.Execute())
				}
				linkTarget, err := os.Readlink(repo.GetHookPath("pre-push"))
				require.NoError(t, err, "maintenance must preserve the hook symlink")
				assert.Equal(hookTarget, linkTarget)
				content, err := os.ReadFile(hookTarget)
				if target == "dangling" {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, err)
					if target == "git dir" || action == "explicit-repair" {
						assert.Contains(string(content), githook.PrePushVersionMarker)
					} else {
						assert.Equal(stale, string(content))
					}
				}
				if target != "worktree" || action != "explicit-repair" {
					assert.Empty(repo.Run("status", "--porcelain"))
				}
			})
		}
	}
}

func TestRepairHooksGitDirOnly(t *testing.T) {
	binary, err := os.Executable()
	require.NoError(t, err)
	for _, location := range []string{"default", "relative worktree", "absolute worktree", "external"} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/linked=%t", location, linked), func(t *testing.T) {
				repo := testutil.NewTestRepoWithCommit(t)
				hooksDir := repo.HooksDir
				hooksPath := ""
				switch location {
				case "relative worktree", "absolute worktree":
					hooksDir = filepath.Join(repo.Root, ".githooks")
					hooksPath = ".githooks"
					if location == "absolute worktree" {
						hooksPath = hooksDir
					}
				case "external":
					hooksDir = t.TempDir()
					hooksPath = hooksDir
				}
				require.NoError(t, os.MkdirAll(hooksDir, 0o755))
				stale := githook.GeneratePrePushWithBinary(filepath.Join(t.TempDir(), "old-roborev"))
				hookPath := filepath.Join(hooksDir, "pre-push")
				require.NoError(t, os.WriteFile(hookPath, []byte(stale), 0o755))
				repo.Run("add", ".")
				repo.Run("commit", "--allow-empty", "-m", "Add custom hook")
				root := repo.Root
				if linked {
					root = filepath.Join(t.TempDir(), "wt")
					repo.Run("worktree", "add", "--detach", root)
				}
				if hooksPath != "" {
					repo.Run("config", "core.hooksPath", hooksPath)
				}
				t.Chdir(root)
				cmd := InstallHookCmd()
				cmd.SetArgs([]string{"repair", "--git-dir-only", "--binary", binary})
				require.NoError(t, cmd.Execute())
				content, err := os.ReadFile(hookPath)
				require.NoError(t, err)
				if location == "default" {
					assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", binary))
				} else {
					assert.Equal(t, stale, string(content))
				}
				assert.Empty(t, repo.Run("status", "--porcelain"))
			})
		}
	}
}

func TestExplicitHookMaintenanceInTrackedDirectory(t *testing.T) {
	for _, action := range []string{"init", "install", "repair"} {
		t.Run(action, func(t *testing.T) {
			testenv.SetDataDir(t)
			repo := testutil.NewTestRepoWithCommit(t)
			stale := "#!/bin/sh\n# roborev pre-push hook v0\nprintf '%s\\n' \"custom hook\"\n"
			repo.CommitFile(".githooks/pre-push", stale, "Add custom hook")
			repo.Run("config", "core.hooksPath", ".githooks")
			t.Chdir(repo.Root)
			binary, err := os.Executable()
			require.NoError(t, err)
			cmd := InstallHookCmd()
			args := []string{"--binary", binary}
			switch action {
			case "init":
				cmd = InitCmd()
				args = append(args, "--no-daemon", "--agent", "test")
			case "repair":
				args = append([]string{"repair"}, args...)
			}
			cmd.SetArgs(args)
			require.NoError(t, cmd.Execute())
			content, err := os.ReadFile(filepath.Join(repo.Root, ".githooks", "pre-push"))
			require.NoError(t, err)
			assert.Contains(t, string(content), githook.PrePushVersionMarker)
			assert.Contains(t, string(content), "printf '%s\\n' \"custom hook\"")
		})
	}
}
