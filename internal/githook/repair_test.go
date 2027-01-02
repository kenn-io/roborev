package githook

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func writeExecutableFile(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	return path
}

func TestRepairTestsLeaveEnclosingHooksUnchanged(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	hooks := map[string]string{
		hookPostCommit:  GeneratePostCommitWithBinary("old-roborev"),
		hookPostRewrite: GeneratePostRewriteWithBinary("old-roborev"),
		hookPrePush:     GeneratePrePushWithBinary("old-roborev"),
	}
	for name, hook := range hooks {
		repo.WriteNamedHook(name, hook)
	}
	tmpDir := filepath.Join(repo.Root, "tmp")
	require.NoError(t, os.Mkdir(tmpDir, 0o755))
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.v", "-test.run=^TestRepairRepoHooks$")
	cmd.Env = append(os.Environ(), "TMPDIR="+tmpDir, "TMP="+tmpDir, "TEMP="+tmpDir)
	output, err := cmd.CombinedOutput()
	assert.Regexp(t, `--- (PASS|FAIL): TestRepairRepoHooks/not_a_git_repo`, string(output))
	for name, hook := range hooks {
		content, err := os.ReadFile(repo.GetHookPath(name))
		require.NoError(t, err)
		assert.Equal(t, hook, string(content), name)
	}
	require.NoError(t, err, "%s", output)
}

func TestRepairRepoHooks(t *testing.T) {
	t.Parallel()

	t.Run("replaces a versioned mise binary", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		dir := filepath.Join(t.TempDir(), "mise", "installs", "tool", "1")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		oldBinary := writeExecutableFile(t, filepath.Join(dir, "roborev"))
		current := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		repo.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		_, err := RepairRepoHooks(t.Context(), repo.Root, current, true)
		require.NoError(t, err)
		assert.Equal(t, current, installedWorkingBinary(t.Context(), repo.HookPath, current))
	})

	t.Run("replaces an older roborev binary while keeping a current shim", func(t *testing.T) {
		t.Parallel()
		oldBinary := writeVersionedBinary(t, "roborev-old", "0.78.0")
		newBinary := writeVersionedBinary(t, "roborev-new", "0.80.1")
		shimBinary := writeVersionedBinary(t, "roborev-shim", "0.80.1")

		repoOld := testutil.NewTestRepo(t)
		repoOld.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		_, err := RepairRepoHooks(t.Context(), repoOld.Root, newBinary, true)
		require.NoError(t, err)
		content, err := os.ReadFile(repoOld.HookPath)
		require.NoError(t, err)
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", newBinary))
		assert.NotContains(t, string(content), fmt.Sprintf("ROBOREV=%q", oldBinary))

		repoShim := testutil.NewTestRepo(t)
		repoShim.WriteHook(GeneratePostCommitWithBinary(shimBinary))
		_, err = RepairRepoHooks(t.Context(), repoShim.Root, newBinary, true)
		require.NoError(t, err)
		content, err = os.ReadFile(repoShim.HookPath)
		require.NoError(t, err)
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", shimBinary))
	})

	t.Run("automatic repair leaves commented-out hook alone while explicit repair restores it", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		binary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		disabled := strings.Replace(GeneratePostCommitWithBinary(binary), `"$ROBOREV" post-commit`, `# "$ROBOREV" post-commit`, 1)
		repo.WriteHook(disabled)

		found, err := RepairRepoHooks(t.Context(), repo.Root, binary, true)
		require.NoError(t, err)
		assert.False(t, found)
		content, err := os.ReadFile(repo.HookPath)
		require.NoError(t, err)
		assert.Equal(t, disabled, string(content))

		found, err = RepairRepoHooks(t.Context(), repo.Root, binary, false)
		require.NoError(t, err)
		assert.True(t, found)
		assert.True(t, HookActive(t.Context(), repo.Root, hookPostCommit))
	})

	t.Run("rewrites managed hooks to new binary", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		newBinary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		repo.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		repo.WriteNamedHook(hookPostRewrite, GeneratePostRewriteWithBinary(oldBinary))

		found, err := RepairRepoHooks(t.Context(), repo.Root, newBinary, false)
		require.NoError(t, err)
		assert.True(t, found)

		for _, name := range []string{hookPostCommit, hookPostRewrite} {
			content, err := os.ReadFile(repo.GetHookPath(name))
			require.NoError(t, err)
			// The hook bakes the path via %q, so compare the quoted form
			// (on Windows the raw path differs by backslash escaping).
			assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", newBinary), "%s should point at new binary", name)
			assert.NotContains(t, string(content), fmt.Sprintf("ROBOREV=%q", oldBinary), "%s should not point at old binary", name)
		}
	})

	t.Run("leaves unmanaged hooks alone", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		custom := "#!/bin/sh\necho custom\n"
		repo.WriteHook(custom)

		found, err := RepairRepoHooks(t.Context(), repo.Root, writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev")), false)
		require.NoError(t, err)
		assert.False(t, found)

		content, err := os.ReadFile(repo.GetHookPath(hookPostCommit))
		require.NoError(t, err)
		assert.Equal(t, custom, string(content))
	})

	t.Run("no hooks installed", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)

		found, err := RepairRepoHooks(t.Context(), repo.Root, writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev")), false)
		require.NoError(t, err)
		assert.False(t, found)
		assert.NoFileExists(t, repo.GetHookPath(hookPostCommit))
	})

	t.Run("not a git repo", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		testutil.NonGitDir(t, dir)
		found, err := RepairRepoHooks(t.Context(), dir, writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev")), false)
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("repairs one hook when the other is unmanaged", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		newBinary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		repo.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		custom := "#!/bin/sh\necho custom rewrite\n"
		repo.WriteNamedHook(hookPostRewrite, custom)

		found, err := RepairRepoHooks(t.Context(), repo.Root, newBinary, false)
		require.NoError(t, err)
		assert.True(t, found)

		postCommit, err := os.ReadFile(repo.GetHookPath(hookPostCommit))
		require.NoError(t, err)
		assert.Contains(t, string(postCommit), fmt.Sprintf("ROBOREV=%q", newBinary))

		postRewrite, err := os.ReadFile(repo.GetHookPath(hookPostRewrite))
		require.NoError(t, err)
		assert.Equal(t, custom, string(postRewrite))
	})
}

func TestHookBinaryStale(t *testing.T) {
	t.Parallel()

	t.Run("managed hook with different binary is stale", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		repo.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		newBinary := filepath.Join(t.TempDir(), "roborev")
		assert.False(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, newBinary))
		require.NoError(t, os.Remove(oldBinary))
		assert.True(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, newBinary))
	})

	t.Run("managed hook with matching binary is current", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		binary := writeExecutableFile(t, filepath.Join(t.TempDir(), "roborev"))
		repo.WriteHook(GeneratePostCommitWithBinary(binary))
		assert.False(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, binary))
	})

	t.Run("unmanaged hook is not stale", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		repo.WriteHook("#!/bin/sh\necho custom\n")
		assert.False(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, "/new/roborev"))
	})

	t.Run("missing hook is not stale", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		assert.False(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, "/new/roborev"))
	})

	t.Run("managed hook pointing at older roborev is stale", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := writeVersionedBinary(t, "roborev-old", "0.78.0")
		newBinary := writeVersionedBinary(t, "roborev-new", "0.80.1")
		shimBinary := writeVersionedBinary(t, "roborev-shim", "0.80.1")
		repo.WriteHook(GeneratePostCommitWithBinary(oldBinary))
		assert.True(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, newBinary))

		repo.WriteHook(GeneratePostCommitWithBinary(shimBinary))
		assert.False(t, HookBinaryStale(t.Context(), repo.Root, hookPostCommit, newBinary))
	})
}

func writeVersionedBinary(t *testing.T, name, ver string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(t.TempDir(), name+".cmd")
		require.NoError(t, os.WriteFile(path, []byte("@echo off\r\necho roborev "+ver+"\r\n"), 0o755))
		return path
	}
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho \"roborev "+ver+"\"\n"), 0o755))
	return path
}

func TestHooksInsideGitDir(t *testing.T) {
	t.Parallel()

	t.Run("default hooks dir is inside git dir", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		inside, err := HooksInsideGitDir(t.Context(), repo.Root)
		require.NoError(t, err)
		assert.True(t, inside)
	})

	t.Run("relative hooksPath in worktree is outside", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(repo.Root, ".githooks"), 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		inside, err := HooksInsideGitDir(t.Context(), repo.Root)
		require.NoError(t, err)
		assert.False(t, inside)
	})

	t.Run("absolute external hooksPath is outside", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		external := t.TempDir()
		repo.Run("config", "core.hooksPath", external)
		inside, err := HooksInsideGitDir(t.Context(), repo.Root)
		require.NoError(t, err)
		assert.False(t, inside)
	})

	t.Run("linked worktree default hooks dir is inside common dir", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		repo.Run("branch", "hooks-wt")
		wtDir := filepath.Join(t.TempDir(), "wt")
		repo.Run("worktree", "add", wtDir, "hooks-wt")

		inside, err := HooksInsideGitDir(t.Context(), wtDir)
		require.NoError(t, err)
		assert.True(t, inside)
	})

	t.Run("linked worktree hooksPath in main worktree is outside", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		require.NoError(t, os.MkdirAll(filepath.Join(repo.Root, ".githooks"), 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		repo.Run("branch", "hooks-wt")
		wtDir := filepath.Join(t.TempDir(), "wt")
		repo.Run("worktree", "add", wtDir, "hooks-wt")

		inside, err := HooksInsideGitDir(t.Context(), wtDir)
		require.NoError(t, err)
		assert.False(t, inside, "hooks dir resolves into the main worktree and must not be daemon-writable")
	})

	t.Run("hooks dir symlinked into worktree is outside", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		repo := testutil.NewTestRepo(t)
		target := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(target, 0o755))
		hooksDir := filepath.Join(repo.Root, ".git", "hooks")
		require.NoError(t, os.RemoveAll(hooksDir))
		require.NoError(t, os.Symlink(target, hooksDir))

		inside, err := HooksInsideGitDir(t.Context(), repo.Root)
		require.NoError(t, err)
		assert.False(t, inside, "symlinked hooks dir escapes the git dir into the worktree")
	})

	t.Run("not a git repo returns error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		testutil.NonGitDir(t, dir)
		_, err := HooksInsideGitDir(t.Context(), dir)
		assert.Error(t, err)
	})
}

func TestIgnoredHooksWarning(t *testing.T) {
	for _, tc := range []struct {
		name, scope, script string
		linked, warn        bool
	}{
		{"local absolute", "local", "", false, false},
		{"tracked relative", "local", "", true, false},
		{"global relative", "global", "", true, true},
		{"global invokes roborev", "global", "roborev post-commit", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
			repo := testutil.NewTestRepoWithCommit(t)
			root := repo.Root
			path := t.TempDir()
			if tc.linked {
				path = ".githooks"
				repo.WriteFile(".githooks/post-commit", "#!/bin/sh\nexit 0\n")
				repo.RunGit("add", ".githooks")
				repo.RunGit("commit", "-m", "Track hook")
				root = filepath.Join(t.TempDir(), "linked")
				repo.RunGit("worktree", "add", "--detach", root)
			}
			installed := repo.HooksDir
			switch tc.scope {
			case "local":
				repo.RunGit("config", "--local", "core.hooksPath", path)
				installed = path
				if tc.linked {
					installed = filepath.Join(root, path)
				}
			case "global":
				repo.RunGit("config", "--file", cfg, "core.hooksPath", path)
				assert.Empty(t, IgnoredHooksWarning(t.Context(), root))
				if tc.script != "" {
					require.NoError(t, os.WriteFile(filepath.Join(path, "post-commit"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755))
				}
			}
			require.NoError(t, os.MkdirAll(installed, 0o755))
			hook := filepath.Join(installed, "post-commit")
			require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nroborev review HEAD\n"), 0o755))
			require.NoError(t, os.Chmod(hook, 0o755))
			warning := IgnoredHooksWarning(t.Context(), root)
			if tc.warn {
				// Git resolves symlinks in the hooks directory, but -C keeps the supplied root.
				installed, err := filepath.EvalSymlinks(installed)
				require.NoError(t, err)
				assert.Contains(t, warning, "Reviews may not run")
				assert.Regexp(t, fmt.Sprintf(`git -C ["']?%s["']? config --local core\.hooksPath ["']?%s["']?`, regexp.QuoteMeta(root), regexp.QuoteMeta(installed)), warning)
			} else {
				assert.Empty(t, warning)
			}
		})
	}
}

func TestHooksPathCommand(t *testing.T) {
	assert.Equal(t, `git -C "C:\my repo" config --local core.hooksPath "C:\my repo\hooks"`,
		hooksPathCommand("windows", `C:\my repo`, `C:\my repo\hooks`))
	assert.Equal(t, `& 'git' '-C' 'C:\$repo' 'config' '--local' 'core.hooksPath' 'C:\hooks'`,
		hooksPathCommand("windows", `C:\$repo`, `C:\hooks`))
	assert.Equal(t, "& 'git' '-C' 'C:\\repo' 'config' '--local' 'core.hooksPath' 'C:\\a`b'",
		hooksPathCommand("windows", `C:\repo`, "C:\\a`b"))
	assert.Equal(t, `git -C '/src/$repo' config --local core.hooksPath '/src/$repo/hooks'`,
		hooksPathCommand("linux", "/src/$repo", "/src/$repo/hooks"))
}
