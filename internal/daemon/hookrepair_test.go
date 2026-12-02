package daemon

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func writeFakeBinary(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	return path
}

func TestRepairRepoHooksAtStartup(t *testing.T) {
	t.Parallel()

	t.Run("never writes individual hooks symlinked into worktree", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		repo := testutil.NewTestRepoWithCommit(t)
		for _, name := range []string{"post-commit", "post-rewrite", "pre-push"} {
			stale := "#!/bin/sh\n# roborev " + name + " hook v0\necho custom\n"
			repo.CommitFile(".githooks/"+name, stale, "Add tracked hook")
		}
		for _, name := range []string{"post-commit", "post-rewrite", "pre-push"} {
			require.NoError(t, os.Symlink(filepath.Join(repo.Root, ".githooks", name), repo.GetHookPath(name)))
		}

		repairRepoHooksAtStartup(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))

		assert.Empty(t, repo.Run("status", "--porcelain"))
	})

	t.Run("rewrites stale managed hook to current binary", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		oldBinary := writeFakeBinary(t, "roborev")
		newBinary := writeFakeBinary(t, "roborev")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(oldBinary))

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
		oldBinary := writeFakeBinary(t, "roborev")
		hooksDir := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		stale := githook.GeneratePostCommitWithBinary(oldBinary)
		hookPath := filepath.Join(hooksDir, "post-commit")
		require.NoError(t, os.WriteFile(hookPath, []byte(stale), 0o755))

		repairRepoHooksAtStartup(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))

		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assert.Equal(t, stale, string(content), "daemon must not modify hooks inside the working tree")
	})

	t.Run("leaves unmanaged hooks alone", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		custom := "#!/bin/sh\necho custom\n"
		repo.WriteHook(custom)

		repairRepoHooksAtStartup(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))

		content, err := os.ReadFile(repo.GetHookPath("post-commit"))
		require.NoError(t, err)
		assert.Equal(t, custom, string(content))
	})

	t.Run("never writes main-worktree hooks dir via linked worktree", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		oldBinary := writeFakeBinary(t, "roborev")
		hooksDir := filepath.Join(repo.Root, ".githooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		repo.Run("config", "core.hooksPath", ".githooks")
		stale := githook.GeneratePostCommitWithBinary(oldBinary)
		hookPath := filepath.Join(hooksDir, "post-commit")
		require.NoError(t, os.WriteFile(hookPath, []byte(stale), 0o755))
		repo.Run("branch", "hooks-wt")
		wtDir := filepath.Join(t.TempDir(), "wt")
		repo.Run("worktree", "add", wtDir, "hooks-wt")

		repairRepoHooksAtStartup(t.Context(), wtDir, writeFakeBinary(t, "roborev"))

		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assert.Equal(t, stale, string(content),
			"daemon must not modify hooks that resolve into the main worktree")
	})

	t.Run("repairs common-dir hooks via linked worktree", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepoWithCommit(t)
		oldBinary := writeFakeBinary(t, "roborev")
		newBinary := writeFakeBinary(t, "roborev")
		repo.WriteHook(githook.GeneratePostCommitWithBinary(oldBinary))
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
		repairRepoHooksAtStartup(t.Context(), gone, writeFakeBinary(t, "roborev"))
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
		oldBinary := writeFakeBinary(t, "roborev")
		for _, name := range []string{"post-commit", "post-rewrite", "pre-push"} {
			content := githook.GeneratePostCommitWithBinary(oldBinary)
			switch name {
			case "post-rewrite":
				content = githook.GeneratePostRewriteWithBinary(oldBinary)
			case "pre-push":
				content = githook.GeneratePrePushWithBinary(oldBinary)
			}
			require.NoError(t, os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0o755))
		}

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))
		require.Len(t, warnings, 3)
		assert.Contains(t, warnings[0], "post-commit")
		assert.Contains(t, warnings[0], "stale")
		assert.Contains(t, warnings[1], "post-rewrite")
		assert.Contains(t, warnings[1], "stale")
		assert.Contains(t, warnings[2], "pre-push")
		assert.Contains(t, warnings[2], "stale")
	})

	t.Run("current hooks produce no warnings", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		binary := writeFakeBinary(t, "roborev")
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "post-commit"),
			[]byte(githook.GeneratePostCommitWithBinary(binary)), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "post-rewrite"),
			[]byte(githook.GeneratePostRewriteWithBinary(binary)), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "pre-push"),
			[]byte(githook.GeneratePrePushWithBinary(binary)), 0o755))

		assert.Empty(t, ReadOnlyHookWarnings(t.Context(), repo.Root, binary))
	})

	t.Run("outdated marker warns without duplicate stale warning", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		legacy := "#!/bin/sh\n# roborev post-commit hook v1\nroborev enqueue\n"
		require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-commit"), []byte(legacy), 0o755))

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))
		var postCommitWarnings []string
		for _, w := range warnings {
			if strings.Contains(w, "post-commit") {
				postCommitWarnings = append(postCommitWarnings, w)
			}
		}
		require.Len(t, postCommitWarnings, 1)
		assert.Contains(t, postCommitWarnings[0], "outdated")
	})

	t.Run("missing post-rewrite warns", func(t *testing.T) {
		t.Parallel()
		repo, hooksDir := setupWorktreeHooks(t)
		binary := writeFakeBinary(t, "roborev")
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "post-commit"),
			[]byte(githook.GeneratePostCommitWithBinary(binary)), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(hooksDir, "pre-push"),
			[]byte(githook.GeneratePrePushWithBinary(binary)), 0o755))

		warnings := ReadOnlyHookWarnings(t.Context(), repo.Root, binary)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "post-rewrite")
	})
}

func captureHookRepairLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logs
}

func TestLostPostCommitWarning(t *testing.T) {
	for _, outside := range []bool{false, true} {
		for _, state := range []string{"post-rewrite", "pre-push", "none", "installed", "unmanaged with companion", "unmanaged", "wrapper"} {
			t.Run(fmt.Sprintf("outside=%t/%s", outside, state), func(t *testing.T) {
				repo := testutil.NewTestRepo(t)
				hooksDir := filepath.Dir(repo.GetHookPath("post-commit"))
				if outside {
					hooksDir = t.TempDir()
					repo.Run("config", "core.hooksPath", hooksDir)
				}
				write := func(name, content string) {
					t.Helper()
					require.NoError(t, os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0o755))
				}
				if state == "post-rewrite" || state == "unmanaged with companion" || state == "wrapper" {
					write("post-rewrite", "# roborev\n")
				}
				if state == "pre-push" || state == "installed" {
					write("pre-push", "# RoboRev\n")
				}
				if state == "unmanaged" || state == "unmanaged with companion" {
					write("post-commit", "#!/bin/sh\necho custom\n")
				}
				if state == "installed" {
					write("post-commit", "# roborev\n")
				}
				if state == "wrapper" {
					if runtime.GOOS == "windows" {
						t.Skip("shell hook")
					}
					marker := filepath.Join(t.TempDir(), "enqueued")
					stub := filepath.Join(t.TempDir(), "enqueue")
					require.NoError(t, os.WriteFile(stub, []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\n", marker)), 0o755))
					write("post-commit", fmt.Sprintf("#!/bin/sh\n%q\n", stub))
					require.NoError(t, exec.CommandContext(t.Context(), filepath.Join(hooksDir, "post-commit")).Run())
					assert.FileExists(t, marker)
				}
				want := ""
				if state == "post-rewrite" || state == "pre-push" {
					want = fmt.Sprintf("Warning: post-commit hook in %s is missing; commits won't trigger automatic reviews through this hook; run 'roborev init' and follow its instructions", repo.Root)
				} else if state == "unmanaged with companion" || state == "wrapper" {
					want = fmt.Sprintf("Warning: post-commit hook in %s has no RoboRev text; check hook-manager setup or run 'roborev init' and follow its instructions", repo.Root)
				}
				assert.Equal(t, want, lostPostCommitWarning(t.Context(), repo.Root))
			})
		}
	}
	assert.Empty(t, lostPostCommitWarning(t.Context(), filepath.Join(t.TempDir(), "gone")))
}

func TestRepairRepoHooksLogsLostPostCommit(t *testing.T) {
	logs := captureHookRepairLog(t)
	repo := testutil.NewTestRepo(t)
	require.NoError(t, os.WriteFile(repo.GetHookPath("post-rewrite"), []byte("# roborev\n"), 0o755))
	repairRepoHooksAtStartup(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))
	assert.Contains(t, logs.String(), fmt.Sprintf("Warning: post-commit hook in %s is missing; commits won't trigger automatic reviews through this hook; run 'roborev init' and follow its instructions", repo.Root))
}

func TestRepairRegisteredHooksWithoutRepair(t *testing.T) {
	if os.Getenv("ROBOREV_TEST_HOOK_SWEEP") == "1" {
		var repos []storage.Repo
		for _, root := range filepath.SplitList(os.Getenv("ROBOREV_TEST_HOOK_REPOS")) {
			repos = append(repos, storage.Repo{RootPath: root})
		}
		repairRegisteredHooks(t.Context(), repos, false)
		return
	}
	self, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(self)
	require.NoError(t, err)
	name := "roborev"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(binary, data, 0o755))
	oldBinary := writeFakeBinary(t, "roborev")
	var roots []string
	snapshots := map[string][]byte{}
	for i := 0; i < 3; i++ {
		repo := testutil.NewTestRepo(t)
		roots = append(roots, repo.Root)
		hooksDir := filepath.Dir(repo.GetHookPath("post-commit"))
		if i == 2 {
			hooksDir = t.TempDir()
			repo.Run("config", "core.hooksPath", hooksDir)
		}
		hooks := map[string]string{"post-rewrite": githook.GeneratePostRewriteWithBinary(oldBinary), "pre-push": githook.GeneratePrePushWithBinary(oldBinary)}
		if i == 1 {
			hooks["post-commit"] = githook.GeneratePostCommitWithBinary(oldBinary)
		}
		for hook, content := range hooks {
			path := filepath.Join(hooksDir, hook)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
			snapshots[path] = []byte(content)
		}
		if i != 1 {
			snapshots[filepath.Join(hooksDir, "post-commit")] = nil
		}
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestRepairRegisteredHooksWithoutRepair$")
	cmd.Env = append(os.Environ(), "ROBOREV_TEST_HOOK_SWEEP=1", "ROBOREV_TEST_HOOK_REPOS="+strings.Join(roots, string(os.PathListSeparator)))
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	for i, root := range roots {
		warning := lostPostCommitWarning(t.Context(), root)
		if i == 1 {
			assert.NotContains(t, string(output), root)
		} else {
			require.NotEmpty(t, warning)
			assert.Contains(t, string(output), warning)
		}
	}
	for path, before := range snapshots {
		if before == nil {
			assert.NoFileExists(t, path)
			continue
		}
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
}
