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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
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

func TestLostPostCommitWarning(t *testing.T) {
	for _, outside := range []bool{false, true} {
		for _, state := range []string{"post-rewrite", "pre-push", "none", "installed", "unmanaged with companion", "unmanaged"} {
			if outside && state != "unmanaged with companion" {
				continue
			}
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
				if state == "post-rewrite" || state == "unmanaged with companion" {
					write("post-rewrite", githook.GeneratePostRewriteWithBinary("roborev"))
				}
				if state == "pre-push" || state == "installed" {
					write("pre-push", githook.GeneratePrePushWithBinary("roborev"))
				}
				if state == "unmanaged" || state == "unmanaged with companion" {
					write("post-commit", "#!/bin/sh\necho custom\n")
				}
				if state == "installed" {
					write("post-commit", "# roborev\n")
				}
				want := ""
				switch state {
				case "post-rewrite", "pre-push":
					want = fmt.Sprintf("Warning: missing post-commit hook in %s -- commits are not queued for review when made; run 'roborev init' to install", repo.Root)
				case "unmanaged with companion":
					want = fmt.Sprintf("Warning: post-commit hook in %s has no RoboRev text; check hook-manager setup or run 'roborev init' and follow its instructions", repo.Root)
				}
				assert.Equal(t, want, lostPostCommitWarning(t.Context(), repo.Root))
			})
		}
	}
}

func TestLostPostCommitWarningDanglingSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	repo := testutil.NewTestRepo(t)
	require.NoError(t, os.WriteFile(repo.GetHookPath("post-rewrite"), []byte(githook.GeneratePostRewriteWithBinary("roborev")), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone", "post-commit"), repo.GetHookPath("post-commit")))
	warning := lostPostCommitWarning(t.Context(), repo.Root)
	assert.Contains(t, warning, "dangling symlink")
	assert.Contains(t, warning, "not queued for review")
	assert.NotContains(t, warning, "missing post-commit hook")
}

func TestLostPostCommitWarningUnreadableCompanion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file permissions do not restrict reads on Windows")
	}
	repo := testutil.NewTestRepo(t)
	path := repo.GetHookPath("post-rewrite")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho custom\n"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	_, err := os.ReadFile(path)
	if err == nil {
		t.Skip("file permissions do not restrict reads for this user")
	}
	assert.Empty(t, lostPostCommitWarning(t.Context(), repo.Root))
}

func TestLostPostCommitWarningUserHookMentionsRoborev(t *testing.T) {
	for _, uninstall := range []bool{false, true} {
		t.Run(fmt.Sprintf("uninstall=%t", uninstall), func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			path := repo.GetHookPath("post-rewrite")
			custom := "#!/bin/sh\n# roborev is reviewed manually\necho custom\n"
			require.NoError(t, os.WriteFile(path, []byte(custom), 0o755))
			if uninstall {
				require.NoError(t, githook.InstallAllWithOptions(filepath.Dir(path), githook.InstallOptions{BinaryPath: writeFakeBinary(t, "roborev")}))
				for _, name := range []string{"post-commit", "post-rewrite", "pre-push"} {
					require.NoError(t, githook.Uninstall(repo.GetHookPath(name)))
				}
			}
			assert.Empty(t, lostPostCommitWarning(t.Context(), repo.Root))
		})
	}
}

func TestRepairRepoHooksLogsLostPostCommit(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprintf("outside=%t", outside), func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			hooksDir := filepath.Dir(repo.GetHookPath("post-rewrite"))
			if outside {
				hooksDir = t.TempDir()
				repo.Run("config", "core.hooksPath", hooksDir)
			}
			require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-rewrite"), []byte(githook.GeneratePostRewriteWithBinary("roborev")), 0o755))
			want := fmt.Sprintf("Warning: missing post-commit hook in %s -- commits are not queued for review when made; run 'roborev init' to install", repo.Root)
			logs.Reset()
			repairRepoHooksAtStartup(t.Context(), repo.Root, writeFakeBinary(t, "roborev"))
			assert.Contains(t, logs.String(), want)
		})
	}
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
	repo := testutil.NewTestRepo(t)
	hooksDir := filepath.Dir(repo.GetHookPath("post-commit"))
	snapshots := map[string][]byte{}
	hooks := map[string]string{"post-rewrite": githook.GeneratePostRewriteWithBinary(oldBinary), "pre-push": githook.GeneratePrePushWithBinary(oldBinary)}
	for hook, content := range hooks {
		path := filepath.Join(hooksDir, hook)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
		snapshots[path] = []byte(content)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestRepairRegisteredHooksWithoutRepair$")
	cmd.Env = append(os.Environ(), "ROBOREV_TEST_HOOK_SWEEP=1", "ROBOREV_TEST_HOOK_REPOS="+repo.Root)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	warning := lostPostCommitWarning(t.Context(), repo.Root)
	require.NotEmpty(t, warning)
	assert.Contains(t, string(output), warning)
	for path, before := range snapshots {
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
}

func TestServerStartRepairsRegisteredHooks(t *testing.T) {
	if root := os.Getenv("ROBOREV_TEST_START_HOOK_REPO"); root != "" {
		testenv.SetDataDir(t)
		db, _ := testutil.OpenTestDBWithDir(t)
		_, err := db.GetOrCreateRepo(root)
		require.NoError(t, err)
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.Web.Enabled = false
		server := NewServer(db, cfg, "")
		errCh := make(chan error, 1)
		go func() { errCh <- server.Start(t.Context()) }()
		t.Cleanup(func() { stopTestServer(t, server, errCh) })
		select {
		case <-server.readyCh:
		case err := <-errCh:
			t.Fatalf("server exited before startup: %v", err)
		}
		// The startup sweep runs asynchronously and invokes Git to repair hooks.
		require.Eventually(t, func() bool {
			content, err := os.ReadFile(filepath.Join(root, ".git", "hooks", "post-rewrite"))
			return err == nil && !strings.Contains(string(content), "old-binary")
		}, 5*time.Second, 10*time.Millisecond)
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
	repo := testutil.NewTestRepo(t)
	require.NoError(t, os.WriteFile(repo.GetHookPath("post-rewrite"), []byte(githook.GeneratePostRewriteWithBinary("old-binary")), 0o755))
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestServerStartRepairsRegisteredHooks$")
	cmd.Env = append(os.Environ(), "ROBOREV_TEST_START_HOOK_REPO="+repo.Root)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	// Startup registration stores forward-slash paths.
	want := fmt.Sprintf("Warning: missing post-commit hook in %s -- commits are not queued for review when made; run 'roborev init' to install", filepath.ToSlash(repo.Root))
	assert.Contains(t, string(output), want)
}
