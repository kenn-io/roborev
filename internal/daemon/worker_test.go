package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestWriteDiffSnapshot_WritesExternalReadableTempFile(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	worktreeDir := filepath.Join(t.TempDir(), "feature-worktree")

	cmd := exec.CommandContext(t.Context(), "git", "-C", repo.Root, "worktree", "add", "-b", "feature/worktree", worktreeDir, "HEAD")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git worktree add failed: %s", out)
	t.Cleanup(func() {
		// t.Context is already canceled when cleanups run.
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "git", "-C", repo.Root, "worktree", "remove", "--force", worktreeDir).Run()
	})

	require.NoError(t, os.WriteFile(filepath.Join(worktreeDir, "feature.txt"), []byte("feature change\n"), 0o644))
	cmd = exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "add", "feature.txt")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git add failed: %s", out)
	cmd = exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "commit", "-m", "worktree change")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git commit failed: %s", out)

	shaBytes, err := exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	sha := strings.TrimSpace(string(shaBytes))

	diffFile, cleanup, err := prompt.NewBuilder(nil).ForRepo(worktreeDir, 0).WriteDiffSnapshot(sha, nil)
	require.NoError(t, err)
	require.NotEmpty(t, diffFile, "expected diff file for worktree-backed review")
	require.NotNil(t, cleanup)

	gitDirBytes, err := exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "rev-parse", "--git-dir").Output()
	require.NoError(t, err)
	gitDir := strings.TrimSpace(string(gitDirBytes))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}

	assert.False(t,
		strings.HasPrefix(filepath.Clean(diffFile), filepath.Clean(gitDir)),
		"snapshot should not live in git dir: got %s, git dir %s", diffFile, gitDir)
	assert.True(t,
		strings.HasPrefix(filepath.Base(filepath.Dir(diffFile)), "roborev-snapshot-"),
		"snapshot should live in a private roborev temp dir, got %s", diffFile)
	data, err := os.ReadFile(diffFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), "diff --git")
	assert.Contains(t, string(data), "feature.txt")

	cleanup()
	_, err = os.Stat(diffFile)
	require.Error(t, err)
	assert.True(t, os.IsNotExist(err), "expected cleanup to remove diff file, got %v", err)
}

func TestCIMemberFailoverUsesSnapshottedACPBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	binDir := t.TempDir()
	frozenCommand := filepath.Join(binDir, "frozen-backup-goose")
	liveCommand := filepath.Join(binDir, "live-backup-goose")
	if runtime.GOOS == "windows" {
		frozenCommand += ".cmd"
		liveCommand += ".cmd"
	}
	script := []byte("#!/bin/sh\nexit 0\n")
	require.NoError(t, os.WriteFile(frozenCommand, script, 0o755))
	require.NoError(t, os.WriteFile(liveCommand, script, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"),
		fmt.Appendf(nil, "[acp.goose]\ncommand = %q\n", liveCommand), 0o644))
	snapshot, err := json.Marshal(cipoll.CiPanelMemberConfig{
		Agent: "test", BackupAgent: "acp.goose", BackupModel: "backup-model",
		ACP: config.ACPAgentConfigs{"goose": {Command: frozenCommand}},
	})
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir),
		Agent: "test", Model: "primary-model", Source: storage.JobSourceCI,
		BackupAgent: "acp.goose", BackupModel: "backup-model",
		PanelMemberConfigJSON: string(snapshot),
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	failedOver, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, jobtest.TestWorkerID, "acp.goose", "backup-model", "", "", "")
	require.NoError(t, err)
	require.True(t, failedOver)
	failedOverJob, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "acp.goose", failedOverJob.Agent)
	assert.Equal(t, "backup-model", failedOverJob.Model)

	configured, err := workerpool.ResolveReviewJobAgent(failedOverJob, config.DefaultConfig())
	require.NoError(t, err)
	configuredACP, ok := configured.(*agent.ACPAgent)
	require.True(t, ok)
	assert.Equal(t, frozenCommand, configuredACP.CommandName())
}

func TestProcessJobExperimentPlanKeepsClearedExecutionSettings(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var capturedPrompt string
	agentName := "experiment-clear-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, reviewPrompt string, _ io.Writer) (string, error) {
			capturedPrompt = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	cfg := config.DefaultConfig()
	cfg.ReviewMinSeverity = "medium"
	cfg.ReviewBackupAgent = "test"
	cfg.ReviewBackupModel = "runtime-backup-model"
	tc.Pool = workerpool.NewWorkerPool(tc.DB, daemontest.NewStaticConfig(cfg), 1, tc.Broadcaster, nil, nil)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	plan := reviewplan.ExperimentJobPlan{
		Agent: agentName, JobType: storage.JobTypeReview,
		MinSeverity: "", BackupAgent: "", BackupModel: "",
	}
	assignment, err := cipoll.StorageAssignmentForExperiment(&config.ExperimentAssignment{
		ID: "clear-settings-v1", DefinitionHash: "definition-hash",
		DefinitionJSON: `{"ratio":1}`, Arm: config.ExperimentArmExperimental,
		SubjectHash: "subject-hash",
	}, plan)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha,
		Agent: agentName, Experiment: assignment,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.NotNil(t, claimed.FrozenExperimentPlan)
	assert.NotContains(t, capturedPrompt, "Severity threshold:")
	assert.Empty(t, tc.Pool.ResolveBackupAgent(claimed))
	assert.Empty(t, tc.Pool.ResolveBackupModel(claimed))
}

func TestWorkerPoolWakesIdleWorkersOnNewJob(t *testing.T) {
	const agentName = "idle-worker-wake"
	for _, test := range []struct {
		name    string
		viaHTTP bool
	}{
		{"enqueue", true},
		{"poll fallback without a wake", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := testutil.OpenTestDB(t)
				// Serialize SQLite operations through database/sql. On macOS, a
				// busy-handler sleep cannot advance while another goroutine
				// waits on the machine-ID mutex inside this synctest bubble.
				db.SetMaxOpenConns(1)
				cfg := config.DefaultConfig()
				cfg.MaxWorkers = 1
				server := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
				t.Cleanup(func() { _ = server.Close() })
				repo := testutil.NewTestRepoWithCommit(t)
				storedRepo, err := db.GetOrCreateRepo(repo.Path())
				require.NoError(t, err)
				release := make(chan struct{})
				agent.RegisterForTest(t, &agent.FakeAgent{NameStr: agentName, ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
					select {
					case <-release:
						return "No issues found.", nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}})
				subscriber, events := server.broadcaster.Subscribe("")
				defer server.broadcaster.Unsubscribe(subscriber)
				server.workerPool.Start()
				defer server.workerPool.Stop()
				defer close(release)
				synctest.Wait()
				queuedAt := time.Now()
				var job storage.ReviewJob
				if test.viaHTTP {
					job = enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: "prompt", Agent: agentName, CustomPrompt: "Review this codebase"})
				} else {
					queued, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: "prompt", Agent: agentName, Prompt: "Review this codebase", JobType: storage.JobTypeTask})
					require.NoError(t, err)
					job = *queued
				}
				deadline := time.After(3 * time.Second)
				var event daemonapi.Event
			waitStarted:
				for {
					select {
					case event = <-events:
						if event.Type == "review.started" && event.JobID == job.ID {
							break waitStarted
						}
					case <-deadline:
						break waitStarted
					}
				}
				require.Equal(t, "review.started", event.Type, "idle worker must start the job")
				require.Equal(t, job.ID, event.JobID)
				if test.viaHTTP {
					assert.Less(t, time.Since(queuedAt), 2*time.Second, "enqueue wakes the idle worker before the fallback poll")
				} else {
					assert.Equal(t, 2*time.Second, time.Since(queuedAt), "the fallback poll starts a job inserted without a wake")
				}
			})
		})
	}
}

func TestServerWakesWorkerPoolWhenWorkBecomesClaimable(t *testing.T) {
	const agentName = "test"
	type fixture struct {
		*workerTestContext
		server      *Server
		postTrigger func(string, any, int)
		enqueue     func(string, string) *storage.ReviewJob
		panel       func() (*storage.ReviewJob, *storage.ReviewJob)
		trigger     func()
	}
	makeParent := func(t *testing.T, f *fixture, parentAgent string) *storage.ReviewJob {
		return testutil.CreateCompletedReview(t, f.DB, f.Repo.ID, testutil.GetHeadSHA(t, f.TmpDir), parentAgent, "The guard is missing.")
	}
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *fixture)
	}{
		{"rerun", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, agentName)
			f.postTrigger("/api/job/rerun", daemonapi.RerunJobRequest{JobID: parent.ID}, http.StatusOK)
		}},
		{"fix", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, agentName)
			f.postTrigger("/api/job/fix", fixJobRequest{ParentJobID: parent.ID}, http.StatusCreated)
		}},
		{"goal review", func(t *testing.T, f *fixture) {
			jobtest.RegisterGoalReviewPi(t, f.server.configWatcher.Config())
			jobtest.GoalArtifacts(t, f.TmpDir)
			f.postTrigger("/api/enqueue", daemonapi.EnqueueRequest{RepoPath: f.TmpDir, Agent: "pi", JobType: storage.JobTypeGoalReview, ReviewType: "goal"}, http.StatusCreated)
		}},
		{"rebuttal", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, "test")
			_, err := f.DB.ExecContext(t.Context(), "UPDATE review_jobs SET session_id = 'original-session' WHERE id = ?", parent.ID)
			require.NoError(t, err)
			f.postTrigger("/api/rebuttal", daemonapi.RebuttalRequest{JobID: parent.ID, Finding: "The guard is missing.", Comment: "Check the caller.", Commenter: "operator"}, http.StatusCreated)
		}},
		{"panel sweep release", func(t *testing.T, f *fixture) {
			member, claimed := f.panel()
			// Fail the member first so the sweep only releases synthesis.
			updated, err := f.DB.FailJob(member.ID, claimed.WorkerID, "synthetic member failure")
			require.NoError(t, err)
			require.True(t, updated)
			f.trigger = func() { f.server.sweepStuckPanels(t.Context()) }
		}},
		{"unpause", func(t *testing.T, f *fixture) {
			require.NoError(t, f.DB.SetQueuePaused(true))
			f.enqueue("", "")
			f.postTrigger("/api/queue/unpause", struct{}{}, http.StatusOK)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewTestRepoWithCommit(t)
			storedRepo, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			server.configWatcher.Config().FixAgent = agentName
			f := &fixture{workerTestContext: &workerTestContext{DB: db, TmpDir: repo.Path(), Repo: storedRepo}, server: server}
			f.postTrigger = func(path string, body any, status int) {
				f.trigger = func() {
					response := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(response, testutil.MakeJSONRequest(t, http.MethodPost, path, body))
					require.Equal(t, status, response.Code, response.Body.String())
				}
			}
			f.enqueue = func(session, source string) *storage.ReviewJob {
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: "prompt", Agent: agentName, Prompt: "Review this codebase", JobType: storage.JobTypeTask, SessionID: session, Source: source})
				require.NoError(t, err)
				return job
			}
			f.panel = func() (*storage.ReviewJob, *storage.ReviewJob) {
				_, members, _ := enqueuePanelRun(t, f.workerTestContext, "wake-panel", []jobtest.MemberSpec{{Name: "member", Agent: "test"}})
				claimed, err := db.ClaimJob("orphan-worker")
				require.NoError(t, err)
				require.NotNil(t, claimed)
				require.Equal(t, members[0].ID, claimed.ID)
				return members[0], claimed
			}
			test.setup(t, f)
			wakeCh := server.workerPool.WakeSignal()
			f.trigger()
			assert.True(t, jobtest.IsClosed(wakeCh), "claimable work must wake the worker pool")
		})
	}
}
