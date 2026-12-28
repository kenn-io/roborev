package workerpool

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/checkouts"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
)

// claimCIJob marks a panel job as claimed CI work with no retries left, so a
// failure is terminal.
func claimCIJob(t *testing.T, tc *workerTestContext, jobID int64, agentName string) *storage.ReviewJob {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET status = 'running', worker_id = ?, retry_count = ?, agent = ?, source = ? WHERE id = ?`,
		jobtest.TestWorkerID, MaxRetries, agentName, storage.JobSourceCI, jobID)
	require.NoError(t, err)
	job, err := tc.DB.GetJobByID(jobID)
	require.NoError(t, err)
	return job
}

// A CI review that cannot be sandboxed must fail without starting its agent,
// and moving to a backup agent must not take it out of the sandbox.
func TestCIReviewSandboxNeverRunsUnconfined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires shell fixture")
	}
	for _, role := range []string{"reviewer", "synthesis"} {
		for _, tt := range []struct{ name, wantErr string }{
			{"unsupported agent", "ci.sandbox_reviews runs only Codex"},
			{"unusable sandbox", "sandbox nono checksum mismatch"},
			{"unsupported agent with Codex backup", "sandbox nono checksum mismatch"},
		} {
			t.Run(role+"/"+tt.name, func(t *testing.T) {
				tc := newWorkerTestContext(t, 1)
				cfg := tc.Pool.CfgGetter.Config()
				cfg.CI.SandboxReviews = true
				bin := t.TempDir()
				ran := filepath.Join(bin, "codex-ran")
				require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "nono"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				login := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(login, "auth.json"), []byte(`{"tokens":{"access_token":"token"}}`), 0o600))
				t.Setenv("CODEX_HOME", login)
				cfg.CodexCmd = filepath.Join(bin, "codex")

				agentName := "codex"
				called := false
				if tt.name != "unusable sandbox" {
					agentName = strings.ReplaceAll("sandbox "+role+" "+tt.name, " ", "-")
					jobtest.RegisterNeverCalledAgent(t, agentName, &called)
				}
				run, members, synth := enqueuePanelRun(t, tc, "sandbox", []jobtest.MemberSpec{{Name: "a", Agent: "test"}, {Name: "b", Agent: "test"}})
				jobID := members[0].ID
				if role == "synthesis" {
					for _, m := range members {
						completeMember(t, tc, m.ID, "test", "High: a.go:1: finding")
					}
					require.NoError(t, tc.DB.MaybeReleasePanelSynthesis(run))
					jobID = synth.ID
				}
				job := claimCIJob(t, tc, jobID, agentName)
				if tt.name == "unsupported agent with Codex backup" {
					job.BackupAgent = "codex"
					tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
					requeued, err := tc.DB.GetJobByID(jobID)
					require.NoError(t, err)
					require.Equal(t, storage.JobStatusQueued, requeued.Status, requeued.Error)
					require.Equal(t, "codex", requeued.Agent)
					job = claimCIJob(t, tc, jobID, "codex")
				}
				tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

				failed, err := tc.DB.GetJobByID(jobID)
				require.NoError(t, err)
				assert.Equal(t, storage.JobStatusFailed, failed.Status)
				assert.Contains(t, failed.Error, tt.wantErr)
				assert.False(t, called)
				assert.NoFileExists(t, ran)
				left, err := filepath.Glob(filepath.Join(checkouts.CIWorktreeRepoDir(tc.TmpDir), checkouts.CIWorktreePrefix+"*"))
				require.NoError(t, err)
				assert.Empty(t, left, "the checkout and its sandbox are removed")
			})
		}
	}
}

// Local reviews keep running as before, with any agent.
func TestCIReviewSandboxLeavesLocalReviewsAlone(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	tc.Pool.CfgGetter.Config().CI.SandboxReviews = true
	var prompt string
	registerCapturingAgent(t, "local-reviewer", &prompt)
	_, members, _ := enqueuePanelRun(t, tc, "local", []jobtest.MemberSpec{{Name: "a", Agent: "local-reviewer"}})
	markMemberRunning(t, tc, members[0].ID)
	job, err := tc.DB.GetJobByID(members[0].ID)
	require.NoError(t, err)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	done, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, done.Status, done.Error)
	assert.NotEmpty(t, strings.TrimSpace(prompt))
}
