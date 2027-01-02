package hookrun

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRepairRepoHooksAtStartup(t *testing.T) {
	t.Parallel()

	t.Run("never writes individual hooks symlinked into worktree", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		repo := testutil.NewTestRepoWithCommit(t)
		for _, name := range githook.HookNames {
			stale := "#!/bin/sh\n# roborev " + name + " hook v0\necho custom\n"
			repo.CommitFile(".githooks/"+name, stale, "Add tracked hook")
		}
		for _, name := range githook.HookNames {
			require.NoError(t, os.Symlink(filepath.Join(repo.Root, ".githooks", name), repo.GetHookPath(name)))
		}

		repairRepoHooksAtStartup(t.Context(), repo.Root, daemontest.WriteFakeBinary(t, "roborev"))

		assert.Empty(t, repo.Run("status", "--porcelain"))
	})

	t.Run("keeps a working shim", func(t *testing.T) {
		repo := testutil.NewTestRepo(t)
		shim := daemontest.WriteFakeBinary(t, "my shim")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(shim))
		repairRepoHooksAtStartup(t.Context(), repo.Root, daemontest.WriteFakeBinary(t, "roborev"))
		body, err := os.ReadFile(repo.HookPath)
		require.NoError(t, err)
		assert.Equal(t, githook.GeneratePostCommitWithBinary(shim), string(body))
	})

	t.Run("replaces older roborev binary at startup", func(t *testing.T) {
		t.Parallel()
		writeVer := func(name, ver string) string {
			if runtime.GOOS == "windows" {
				p := filepath.Join(t.TempDir(), name+".cmd")
				require.NoError(t, os.WriteFile(p, []byte("@echo off\r\necho roborev "+ver+"\r\n"), 0o755))
				return p
			}
			p := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\necho \"roborev "+ver+"\"\n"), 0o755))
			return p
		}
		repo := testutil.NewTestRepo(t)
		oldBinary := writeVer("roborev-old", "0.78.0")
		newBinary := writeVer("roborev-new", "0.80.1")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(oldBinary))

		repairRepoHooksAtStartup(t.Context(), repo.Root, newBinary)

		content, err := os.ReadFile(repo.GetHookPath("post-commit"))
		require.NoError(t, err)
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", newBinary))
		assert.NotContains(t, string(content), fmt.Sprintf("ROBOREV=%q", oldBinary))
	})

	t.Run("rewrites stale managed hook to current binary", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := daemontest.WriteFakeBinary(t, "roborev")
		newBinary := daemontest.WriteFakeBinary(t, "roborev")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(oldBinary))
		require.NoError(t, os.Remove(oldBinary))

		repairRepoHooksAtStartup(t.Context(), repo.Root, newBinary)

		content, err := os.ReadFile(repo.GetHookPath("post-commit"))
		require.NoError(t, err)
		// The hook bakes the path via %q, so compare the quoted form
		// (on Windows the raw path differs by backslash escaping).
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", newBinary))
		assert.NotContains(t, string(content), fmt.Sprintf("ROBOREV=%q", oldBinary))
	})

	t.Run("never writes hooks dir inside worktree", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := daemontest.WriteFakeBinary(t, "roborev")
		hooksDir := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		stale := githook.GeneratePostCommitWithBinary(oldBinary)
		require.NoError(t, os.Remove(oldBinary))
		hookPath := filepath.Join(hooksDir, "post-commit")
		require.NoError(t, os.WriteFile(hookPath, []byte(stale), 0o755))

		repairRepoHooksAtStartup(t.Context(), repo.Root, daemontest.WriteFakeBinary(t, "roborev"))

		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assert.Equal(t, stale, string(content), "daemon must not modify hooks inside the working tree")
	})

	t.Run("leaves unmanaged hooks alone", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		custom := "#!/bin/sh\necho custom\n"
		repo.WriteHook(custom)

		repairRepoHooksAtStartup(t.Context(), repo.Root, daemontest.WriteFakeBinary(t, "roborev"))

		content, err := os.ReadFile(repo.GetHookPath("post-commit"))
		require.NoError(t, err)
		assert.Equal(t, custom, string(content))
	})

	t.Run("never writes main-worktree hooks dir via linked worktree", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		oldBinary := daemontest.WriteFakeBinary(t, "roborev")
		hooksDir := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		stale := githook.GeneratePostCommitWithBinary(oldBinary)
		require.NoError(t, os.Remove(oldBinary))
		hookPath := filepath.Join(hooksDir, "post-commit")
		require.NoError(t, os.WriteFile(hookPath, []byte(stale), 0o755))
		repo.Run("branch", "hooks-wt")
		wtDir := filepath.Join(t.TempDir(), "wt")
		repo.Run("worktree", "add", wtDir, "hooks-wt")

		repairRepoHooksAtStartup(t.Context(), wtDir, daemontest.WriteFakeBinary(t, "roborev"))

		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assert.Equal(t, stale, string(content),
			"daemon must not modify hooks that resolve into the main worktree")
	})

	t.Run("repairs common-dir hooks via linked worktree", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		oldBinary := daemontest.WriteFakeBinary(t, "roborev")
		newBinary := daemontest.WriteFakeBinary(t, "roborev")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(oldBinary))
		require.NoError(t, os.Remove(oldBinary))
		repo.Run("branch", "hooks-wt")
		wtDir := filepath.Join(t.TempDir(), "wt")
		repo.Run("worktree", "add", wtDir, "hooks-wt")

		repairRepoHooksAtStartup(t.Context(), wtDir, newBinary)

		content, err := os.ReadFile(repo.GetHookPath("post-commit"))
		require.NoError(t, err)
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", newBinary))
		assert.NotContains(t, string(content), fmt.Sprintf("ROBOREV=%q", oldBinary))
	})

	t.Run("deleted repo is a no-op", func(t *testing.T) {
		t.Parallel()
		gone := filepath.Join(t.TempDir(), "gone")
		repairRepoHooksAtStartup(t.Context(), gone, daemontest.WriteFakeBinary(t, "roborev"))
		assert.NoDirExists(t, gone)
	})
}

func TestReadOnlyHookWarnings(t *testing.T) {
	t.Parallel()

	setupWorktreeHooks := func(t *testing.T) (*testutil.TestRepo, string) {
		t.Helper()
		repo := testutil.NewTestRepo(t)
		hooksDir := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		return repo, hooksDir
	}

	t.Run("stale baked binary with current marker warns", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		oldBinary := daemontest.WriteFakeBinary(t, "roborev")
		require.NoError(t, githook.InstallAllWithOptions(hooksDir, githook.InstallOptions{BinaryPath: oldBinary}))

		current := daemontest.WriteFakeBinary(t, "roborev")
		require.NoError(t, os.Remove(oldBinary))
		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, current)
		require.Len(t, warnings, len(githook.HookNames))
		for i, name := range githook.HookNames {
			assert.Contains(t, warnings[i], name)
			assert.Contains(t, warnings[i], "stale")
		}
	})

	t.Run("current hooks produce no warnings", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		binary := daemontest.WriteFakeBinary(t, "roborev")
		require.NoError(t, githook.InstallAllWithOptions(hooksDir, githook.InstallOptions{BinaryPath: binary}))
		assert.Empty(t, ReadOnlyHookWarnings(t.Context(), repo.Root, binary))
	})

	t.Run("outdated marker warns without duplicate stale warning", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		legacy := "#!/bin/sh\n# roborev post-commit hook v1\nroborev enqueue\n"
		require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-commit"), []byte(legacy), 0o755))

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, daemontest.WriteFakeBinary(t, "roborev"))
		var postCommitWarnings []string
		for _, w := range warnings {
			if strings.Contains(w, "post-commit hook") {
				postCommitWarnings = append(postCommitWarnings, w)
			}
		}
		require.Len(t, postCommitWarnings, 1)
		assert.Contains(t, postCommitWarnings[0], "outdated")
	})

	t.Run("non-executable post-applypatch warns", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("requires executable bits")
		}
		repo, hooksDir := setupWorktreeHooks(t)
		binary := daemontest.WriteFakeBinary(t, "roborev")
		require.NoError(t, githook.InstallAllWithOptions(hooksDir, githook.InstallOptions{BinaryPath: binary}))
		require.NoError(t, os.Chmod(filepath.Join(hooksDir, "post-applypatch"), 0o644))

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, binary)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "post-applypatch")
	})

	t.Run("missing post-rewrite warns", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		binary := daemontest.WriteFakeBinary(t, "roborev")
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "post-commit"),
			[]byte(githook.GeneratePostCommitWithBinary(binary)), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "pre-push"),
			[]byte(githook.GeneratePrePushWithBinary(binary)), 0o755))

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, binary)
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[1], "post-applypatch")
		assert.Contains(t, warnings[0], "post-rewrite")
	})
}
