package workerpool

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/checkouts"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// claimCIJob marks a panel job as claimed CI work that has used some retries.
func claimCIJob(t *testing.T, tc *workerTestContext, jobID int64, agentName string, retries int) *storage.ReviewJob {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET status = 'running', worker_id = ?, retry_count = ?, agent = ?, source = ? WHERE id = ?`,
		jobtest.TestWorkerID, retries, agentName, storage.JobSourceCI, jobID)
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
				// An unsupported agent is never retried. A broken sandbox is, so use up its retries.
				retries := 0
				if tt.name == "unusable sandbox" {
					retries = MaxRetries
				}
				job := claimCIJob(t, tc, jobID, agentName, retries)
				if tt.name == "unsupported agent with Codex backup" {
					job.BackupAgent = "codex"
					tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
					requeued, err := tc.DB.GetJobByID(jobID)
					require.NoError(t, err)
					require.Equal(t, storage.JobStatusQueued, requeued.Status, requeued.Error)
					require.Equal(t, "codex", requeued.Agent)
					job = claimCIJob(t, tc, jobID, "codex", MaxRetries)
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

// The agent's clone holds the reviewed history and nothing else from the host's
// repository, also when that repository is a partial clone.
func TestCICheckCloneHoldsOnlyReviewedHistory(t *testing.T) {
	source := testutil.NewTestRepoWithCommit(t)
	reviewed := source.CommitFile("fixture.txt", "first\n", "reviewed parent")
	source.CommitFile("fixture.txt", "second\n", "reviewed head")
	source.Run("config", "uploadpack.allowFilter", "true")
	partial := filepath.Join(t.TempDir(), "partial")
	source.Run("clone", "--quiet", "--filter=blob:none", "file://"+filepath.ToSlash(source.Root), partial)
	source.Run("checkout", "-b", "unpublished")
	private := source.CommitFile("private.txt", "private\n", "unpublished work")
	source.Run("checkout", "--detach", "HEAD~1")

	for name, checkout := range map[string]string{"full": source.Root, "partial": partial} {
		t.Run(name, func(t *testing.T) {
			repo, err := cloneCICheckRepo(t.Context(), checkout, t.TempDir())
			require.NoError(t, err)
			git := func(args ...string) (string, error) {
				out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
				return string(out), err
			}
			out, err := git("show", reviewed+":fixture.txt")
			require.NoError(t, err, out)
			assert.Equal(t, "first\n", out)
			out, err = git("cat-file", "-e", private)
			require.Error(t, err, out)
			out, err = git("for-each-ref")
			require.NoError(t, err)
			assert.NotContains(t, out, "unpublished")
			assert.NoFileExists(t, filepath.Join(repo, ".git", "objects", "info", "alternates"))
		})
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
