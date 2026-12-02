package githook

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func testHookBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
	return binary
}

func TestInstallRepoWithUndoRestoresHooksAndConfig(t *testing.T) {
	t.Run("hooks and config", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires privileges")
		}
		repo := testutil.NewTestRepo(t)
		hooks := filepath.Join(repo.Root, ".hooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		repo.Run("config", "core.hooksPath", ".hooks")
		configPath := filepath.Join(repo.Root, ".git", "config")
		configBefore, err := os.ReadFile(configPath)
		require.NoError(t, err)
		target := filepath.Join(hooks, "existing")
		original := []byte("#!/bin/sh\necho existing\n")
		require.NoError(t, os.WriteFile(target, original, 0o700))
		require.NoError(t, os.Symlink("existing", filepath.Join(hooks, "post-commit")))

		undo, err := InstallRepoWithUndo(t.Context(), repo.Root, InstallOptions{BinaryPath: testHookBinary(t)})
		require.NoError(t, err)
		require.NoError(t, undo())

		configAfter, err := os.ReadFile(configPath)
		require.NoError(t, err)
		assert.Equal(t, configBefore, configAfter)
		content, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, original, content)
		info, err := os.Stat(target)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		link, err := os.Readlink(filepath.Join(hooks, "post-commit"))
		require.NoError(t, err)
		assert.Equal(t, "existing", link)
		assert.NoFileExists(t, filepath.Join(hooks, "pre-push"))
		assert.NoFileExists(t, filepath.Join(hooks, "post-rewrite"))
	})
	t.Run("failed upgrade", func(t *testing.T) {
		repo := testutil.NewTestRepo(t)
		original := "#!/bin/sh\n# roborev post-commit hook v1 - auto-reviews every commit\nroborev enqueue --quiet 2>/dev/null\n"
		repo.WriteNamedHook("post-commit", original)
		require.NoError(t, os.Chmod(repo.HookPath, 0o750))
		ReadFile = func(string) ([]byte, error) { return nil, errors.New("injected read") }
		t.Cleanup(func() { ReadFile = os.ReadFile })
		undo, err := InstallRepoWithUndo(t.Context(), repo.Root, InstallOptions{BinaryPath: testHookBinary(t)})
		require.ErrorContains(t, err, "injected read")
		require.NoError(t, undo())
		content, err := os.ReadFile(repo.HookPath)
		require.NoError(t, err)
		assert.Equal(t, original, string(content))
		info, err := os.Stat(repo.HookPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
	})
}

func TestInstallRepoWithUndoMatchesInstallRepo(t *testing.T) {
	binary := testHookBinary(t)
	direct := testutil.NewTestRepo(t)
	withUndo := testutil.NewTestRepo(t)
	require.NoError(t, InstallRepo(t.Context(), direct.Root, InstallOptions{BinaryPath: binary}))
	_, err := InstallRepoWithUndo(t.Context(), withUndo.Root, InstallOptions{BinaryPath: binary})
	require.NoError(t, err)
	for _, name := range repoHookNames {
		want, err := os.ReadFile(filepath.Join(direct.HooksDir, name))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(withUndo.HooksDir, name))
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), name)
	}
}

func TestInstallRepoWithUndoLeavesLaterEdits(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	undo, err := InstallRepoWithUndo(t.Context(), repo.Root, InstallOptions{BinaryPath: testHookBinary(t)})
	require.NoError(t, err)
	edited := "#!/bin/sh\necho edited during setup\n"
	require.NoError(t, os.WriteFile(repo.HookPath, []byte(edited), 0o755))

	err = undo()
	require.Error(t, err)
	assert.Contains(t, err.Error(), repo.HookPath+" changed during setup")
	content, err := os.ReadFile(repo.HookPath)
	require.NoError(t, err)
	assert.Equal(t, edited, string(content))
	assert.NoFileExists(t, filepath.Join(repo.HooksDir, "pre-push"))
}

func TestInstallRepoWithUndoRefusesDirectoryHook(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repo.HooksDir, "pre-push"), 0o755))
	_, err := InstallRepoWithUndo(t.Context(), repo.Root, InstallOptions{BinaryPath: testHookBinary(t)})
	require.Error(t, err)
	assert.NoFileExists(t, repo.HookPath)
}

func TestPrepareRepoInstall(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, repo *testutil.TestRepo)
		want  error
	}{
		{"default hooks", func(*testing.T, *testutil.TestRepo) {}, nil},
		{"shell hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("pre-push", "#!/bin/sh\necho mine\n")
		}, nil},
		{"non-shell companion hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-rewrite", "#!/usr/bin/env node\n")
		}, ErrNonShellHook},
		{"comment-only hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-commit", "# roborev\n")
		}, ErrNonShellHook},
		{"hooks folder in working tree", func(t *testing.T, repo *testutil.TestRepo) {
			require.NoError(t, os.Mkdir(filepath.Join(repo.Root, ".githooks"), 0o755))
			repo.Run("config", "core.hooksPath", ".githooks")
		}, ErrHooksOutsideGit},
		{"shared hooks folder", func(t *testing.T, repo *testutil.TestRepo) {
			repo.Run("config", "core.hooksPath", t.TempDir())
		}, ErrHooksOutsideGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			tc.setup(t, repo)
			before, err := os.ReadDir(repo.HooksDir)
			require.NoError(t, err)
			err = PrepareRepoInstall(t.Context(), repo.Root)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			after, err := os.ReadDir(repo.HooksDir)
			require.NoError(t, err)
			assert.Len(t, after, len(before))
		})
	}
	t.Run("linked worktree relative path outside git", func(t *testing.T) {
		repo := testutil.NewTestRepo(t)
		repo.Run("-c", "user.name=Demo", "-c", "user.email=demo@example.com", "commit", "--allow-empty", "-m", "initial")
		linked := filepath.Join(t.TempDir(), "linked")
		repo.Run("worktree", "add", "-b", "feature", linked)
		repo.Run("config", "extensions.worktreeConfig", "true")
		cmd := exec.CommandContext(t.Context(), "git", "-C", linked, "config", "--worktree", "core.hooksPath", ".git/hooks")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.ErrorIs(t, PrepareRepoInstall(t.Context(), linked), ErrHooksOutsideGit)
	})

}
