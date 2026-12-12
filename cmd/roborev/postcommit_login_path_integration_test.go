//go:build integration && !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPostCommitLoginPATH(t *testing.T) {
	for _, mode := range []string{"control", "discovery", "slow"} {
		t.Run(mode, func(t *testing.T) {
			home, tools := t.TempDir(), t.TempDir()
			for _, name := range []string{"git", "sh", "sleep"} {
				path, err := exec.LookPath(name)
				require.NoError(t, err)
				require.NoError(t, os.Symlink(path, filepath.Join(tools, name)))
			}
			t.Setenv("HOME", home)
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("PATH", tools)
			db := testutil.OpenTestDB(t)
			cfg := config.DefaultConfig()
			cfg.DefaultAgent = "codex"
			server := daemon.NewServer(db, cfg, "")
			t.Cleanup(func() { _ = server.Close() })
			daemonFromHandler(t, server.Handler())
			repo := newTestGitRepo(t)
			logFile := filepath.Join(t.TempDir(), "hook.log")
			oldLog := hookLogPath
			hookLogPath = logFile
			t.Cleanup(func() { hookLogPath = oldLog })
			if mode != "control" {
				bin := filepath.Join(home, "tools", "bin")
				require.NoError(t, os.MkdirAll(bin, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho 'codex 1.0'\n"), 0o755))
				prefix := ""
				if mode == "slow" {
					prefix = "sleep 2\n"
				}
				require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte(prefix+"export PATH=\"$HOME/tools/bin:$PATH\"\n"), 0o600))
			}
			sha := repo.CommitFile("file", "first", "first")
			_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
			require.NoError(t, err)
			jobs, err := db.ListJobs("", "", 20, 0)
			require.NoError(t, err)
			logBytes, err := os.ReadFile(logFile)
			require.NoError(t, err)
			if mode == "discovery" {
				require.Empty(t, stderr)
				require.NotContains(t, string(logBytes), `"outcome":"fail"`)
				require.Len(t, jobs, 1)
				require.Equal(t, sha, jobs[0].GitRef)
				require.Equal(t, "codex", jobs[0].Agent)
				require.Equal(t, storage.JobSourcePostCommit, jobs[0].Source)
				return
			}
			require.Contains(t, stderr, "not queued")
			require.Contains(t, string(logBytes), `"outcome":"fail"`)
			require.Empty(t, jobs)
			if mode == "slow" {
				// The subprocess continues after the hook's one-second wait.
				require.Eventually(t, func() bool { _, err := exec.LookPath("codex"); return err == nil }, 6*time.Second, 25*time.Millisecond)
				sha = repo.CommitFile("file", "second", "second")
				_, stderr, err = executePostCommitCmd("--repo", repo.Dir)
				require.NoError(t, err)
				require.Empty(t, stderr)
				jobs, err = db.ListJobs("", "", 20, 0)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				require.Equal(t, sha, jobs[0].GitRef)
				require.Equal(t, "codex", jobs[0].Agent)
				require.Equal(t, storage.JobSourcePostCommit, jobs[0].Source)
			}
		})
	}
}
