package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

type commandTestAgent struct {
	name    string
	command string
}

func (a *commandTestAgent) Name() string { return a.name }

func (a *commandTestAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return "No issues found.", nil
}

func (a *commandTestAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return a
}

func (a *commandTestAgent) WithAgentic(agentic bool) agent.Agent { return a }

func (a *commandTestAgent) WithModel(model string) agent.Agent { return a }

func (a *commandTestAgent) CommandLine() string { return a.command }

func (a *commandTestAgent) CommandName() string { return a.command }

func TestHandleStatus(t *testing.T) {
	server, db, _ := newTestServer(t)

	t.Run("returns status with version", func(t *testing.T) {
		w := serveHuma(t, server, http.MethodGet, "/api/status", nil)

		require.Equal(t, http.StatusOK, w.Code, "Expected status 200, got %d: %s", w.Code, w.Body.String())

		var status storage.DaemonStatus
		testutil.DecodeJSON(t, w, &status)

		// Version should be set (non-empty)
		assert.NotEmpty(t, status.Version)
	})

	t.Run("returns max_workers from pool not config", func(t *testing.T) {
		w := serveHuma(t, server, http.MethodGet, "/api/status", nil)

		var status storage.DaemonStatus
		testutil.DecodeJSON(t, w, &status)

		// MaxWorkers should match the pool size (config default), not a potentially reloaded config value
		expectedWorkers := config.DefaultConfig().MaxWorkers
		assert.Equal(t, expectedWorkers, status.MaxWorkers)
	})

	t.Run("includes queue paused state", func(t *testing.T) {
		require.NoError(t, db.SetQueuePaused(true))
		w := serveHuma(t, server, http.MethodGet, "/api/status", nil)

		var status storage.DaemonStatus
		testutil.DecodeJSON(t, w, &status)
		assert.True(t, status.QueuePaused)
		require.NoError(t, db.SetQueuePaused(false))
	})

	t.Run("config_reloaded_at empty initially", func(t *testing.T) {
		w := serveHuma(t, server, http.MethodGet, "/api/status", nil)

		var status storage.DaemonStatus
		testutil.DecodeJSON(t, w, &status)

		// ConfigReloadedAt should be empty when no reload has occurred
		assert.Empty(t, status.ConfigReloadedAt)
	})
}

func TestHandleQueuePause(t *testing.T) {
	server, db, _ := newTestServer(t)

	w := serveHuma(t, server, http.MethodPost, "/api/queue/pause", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	paused, err := db.IsQueuePaused()
	require.NoError(t, err)
	assert.True(t, paused)

	w = serveHuma(t, server, http.MethodPost, "/api/queue/unpause", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	paused, err = db.IsQueuePaused()
	require.NoError(t, err)
	assert.False(t, paused)
}

func TestHandlePing(t *testing.T) {
	server, _, _ := newTestServer(t)

	t.Run("returns daemon identity", func(t *testing.T) {
		w := serveHuma(t, server, http.MethodGet, "/api/ping", nil)

		require.Equal(t, http.StatusOK, w.Code, "Expected status 200, got %d: %s", w.Code, w.Body.String())

		var ping daemonapi.PingInfo
		testutil.DecodeJSON(t, w, &ping)
		require.Equal(t, daemonapi.DaemonServiceName, ping.Service)
		require.NotEmpty(t, ping.Version)
		require.NotEqual(t, 0, ping.PID)
	})
}

func TestHandleCancelJob(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, server *Server, db *storage.DB, tmpDir string) int64 // returns job_id or 0
		request    func(t *testing.T, jobID int64) *http.Request                           // builds the request
		wantStatus int
		verify     func(t *testing.T, db *storage.DB, jobID int64) // optional post-cancel check
	}{
		{
			name: "cancel queued job",
			setup: func(t *testing.T, server *Server, db *storage.DB, tmpDir string) int64 {
				job := createTestJob(t, db, tmpDir, "cancelqueued", "test")
				return job.ID
			},
			request: func(t *testing.T, jobID int64) *http.Request {
				return testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: jobID})
			},
			wantStatus: http.StatusOK,
			verify: func(t *testing.T, db *storage.DB, jobID int64) {
				updated, err := db.GetJobByID(jobID)
				require.NoError(t, err, "GetJobByID failed")
				assert.Equal(t, storage.JobStatusCanceled, updated.Status)
			},
		},
		{
			name: "cancel already canceled job",
			setup: func(t *testing.T, server *Server, db *storage.DB, tmpDir string) int64 {
				job := createTestJob(t, db, tmpDir, "alreadycanceled", "test")
				// Cancel through the same server's handler to exercise
				// the full code path including workerPool side-effects.
				w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: job.ID}))
				require.Equal(t, http.StatusOK, w.Code, "first cancel should succeed")
				return job.ID
			},
			request: func(t *testing.T, jobID int64) *http.Request {
				return testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: jobID})
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "cancel nonexistent job",
			setup: func(t *testing.T, _ *Server, db *storage.DB, tmpDir string) int64 {
				return 99999
			},
			request: func(t *testing.T, jobID int64) *http.Request {
				return testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: jobID})
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "cancel with missing job_id",
			setup: func(t *testing.T, _ *Server, db *storage.DB, tmpDir string) int64 {
				return 0
			},
			request: func(t *testing.T, jobID int64) *http.Request {
				return testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", map[string]any{})
			},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "cancel running job",
			setup: func(t *testing.T, _ *Server, db *storage.DB, tmpDir string) int64 {
				job := createTestJob(t, db, tmpDir, "cancelrunning", "test")
				_, err := db.ClaimJob("worker-1")
				require.NoError(t, err, "ClaimJob failed")
				return job.ID
			},
			request: func(t *testing.T, jobID int64) *http.Request {
				return testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: jobID})
			},
			wantStatus: http.StatusOK,
			verify: func(t *testing.T, db *storage.DB, jobID int64) {
				updated, err := db.GetJobByID(jobID)
				require.NoError(t, err, "GetJobByID failed")
				assert.Equal(t, storage.JobStatusCanceled, updated.Status)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, db, tmpDir := newTestServer(t)
			jobID := tt.setup(t, server, db, tmpDir)

			req := tt.request(t, jobID)
			w := httptest.NewRecorder()

			server.httpServer.Handler.ServeHTTP(w, req)

			assert.Equal(t, tt.wantStatus, w.Code, "response body: %s", w.Body.String())

			if tt.verify != nil {
				tt.verify(t, db, jobID)
			}
		})
	}
}

func TestRunningJobCancellationBroadcastsOnce(t *testing.T) {
	t.Parallel()
	server, db, tempDir := newTestServer(t)
	testutil.InitTestGitRepo(t, tempDir)
	markerFile := filepath.Join(tempDir, "local-running-cancel-hook")
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.canceled", Command: daemontest.TouchCmd(markerFile),
	}}

	started := make(chan struct{})
	finished := make(chan struct{})
	const agentName = "local-cancel-blocking"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	})

	job := createTestJob(
		t, db, tempDir, testutil.GetHeadSHA(t, tempDir), agentName,
	)
	claimed, err := db.ClaimJob("local-cancel-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	go func() {
		defer close(finished)
		server.workerPool.ProcessJob("local-cancel-worker", claimed)
	}()
	t.Cleanup(func() {
		server.workerPool.CancelJob(job.ID)
		<-finished
	})
	// Wall-clock wait: worker-backed job cancellation.
	require.Eventually(t, func() bool {
		select {
		case <-started:
			return true
		default:
			return false
		}
	}, jobtest.WorkerStartTimeout, 10*time.Millisecond)

	_, eventCh := server.broadcaster.Subscribe("")
	recorder := serve(server, testutil.MakeJSONRequest(
		t, http.MethodPost, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: job.ID},
	))

	require.Equal(t, http.StatusOK, recorder.Code)
	// Wall-clock wait: worker-backed job cancellation.
	require.Eventually(t, func() bool {
		select {
		case <-finished:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)
	server.hookRunner.WaitUntilIdle()
	assert.FileExists(t, markerFile)
	require.Len(t, eventCh, 1)
	event := <-eventCh
	assert.Equal(t, "review.canceled", event.Type)
	assert.Equal(t, job.ID, event.JobID)
}

func TestGoalReviewRerunRejectsUnsupportedStructuredAgent(t *testing.T) {
	t.Parallel()
	db, repoPath := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	grokCommand, err := os.Executable()
	require.NoError(t, err)
	cfg.GrokCmd = grokCommand
	server := NewServer(db, cfg, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "goal-review-rerun", Agent: "pi",
		ReviewType: config.ReviewTypeGoal, JobType: storage.JobTypeGoalReview,
	})
	require.NoError(t, err)
	require.NoError(t, db.CancelJob(job.ID))

	response := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{
		JobID: job.ID, Agent: "grok",
	}))

	testutil.AssertStatusCode(t, response, http.StatusBadRequest)
	assert.Contains(t, response.Body.String(), "goal review requires a tool-disabled schema agent")
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusCanceled, updated.Status)
	assert.Equal(t, "pi", updated.Agent)
}

func completedSyncedJob(t *testing.T, db *storage.DB) int64 {
	t.Helper()
	repoID, err := pgsync.GetOrCreateRepoByIdentity(db, "https://example.com/acme/widget.git", "remote")
	require.NoError(t, err)
	return testutil.CreateCompletedReview(t, db, repoID, "abc123", "test", "FAIL: issues found").ID
}

func TestRerunWithoutLocalCheckoutPreservesReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *storage.DB) int64
	}{
		{"synced repository", completedSyncedJob},
		{"deleted directory", func(t *testing.T, db *storage.DB) int64 {
			path := t.TempDir()
			repo, err := db.GetOrCreateRepo(path)
			require.NoError(t, err)
			job := testutil.CreateCompletedReview(t, db, repo.ID, "abc123", "test", "FAIL: issues found")
			require.NoError(t, os.Remove(path))
			return job.ID
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			id := tc.setup(t, db)
			before, err := db.GetReviewByJobID(id)
			require.NoError(t, err)
			w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: id}))
			assertHandlerStatus(t, w, http.StatusBadRequest)
			assert.Contains(t, w.Body.String(), noLocalCheckout)
			job, err := db.GetJobByID(id)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusDone, job.Status)
			review, err := db.GetReviewByJobID(id)
			require.NoError(t, err)
			assert.Equal(t, before.Output, review.Output)
		})
	}
}

func TestHandleRerunJob(t *testing.T) {
	t.Parallel()
	server, db, tmpDir := newTestServer(t)

	// Create a repo
	repo, err := db.GetOrCreateRepo(tmpDir)
	require.NoError(t, err, "GetOrCreateRepo failed")

	t.Run("rerun failed job", func(t *testing.T) {
		commit, _ := db.GetOrCreateCommit(repo.ID, "rerun-failed", "Author", "Subject", time.Now())
		job, _ := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-failed", Agent: "test"})
		db.ClaimJob("worker-1")
		db.FailJob(job.ID, "", "some error")

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))

		assert.Equal(t, http.StatusOK, w.Code, "Expected status 200, got %d: %s", w.Code, w.Body.String())

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed")
		assert.Equal(t, storage.JobStatusQueued, updated.Status)
	})

	t.Run("rerun request is idempotent", func(t *testing.T) {
		commit, err := db.GetOrCreateCommit(repo.ID, "rerun-idempotent", "Author", "Subject", time.Now())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-idempotent", Agent: "test",
		})
		require.NoError(t, err)
		require.NoError(t, db.CancelJob(job.ID))

		body := daemonapi.RerunJobRequest{JobID: job.ID, RequestID: daemontest.UUIDPtr("request-one")}
		var responses []daemonapi.RerunJobOutput
		for range 2 {
			w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", body))
			testutil.AssertStatusCode(t, w, http.StatusOK)
			var response daemonapi.RerunJobOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response.Body))
			responses = append(responses, response)
		}

		assert.Equal(t, responses[0].Body, responses[1].Body)
		assert.Equal(t, job.ID, responses[0].Body.JobID)
		assert.Equal(t, *body.RequestID, responses[0].Body.RequestID)
	})

	t.Run("rerun canceled job", func(t *testing.T) {
		commit, _ := db.GetOrCreateCommit(repo.ID, "rerun-canceled", "Author", "Subject", time.Now())
		job, _ := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-canceled", Agent: "test"})
		db.CancelJob(job.ID)

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))

		assert.Equal(t, http.StatusOK, w.Code, "Expected status 200, got %d: %s", w.Code, w.Body.String())

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed")
		assert.Equal(t, storage.JobStatusQueued, updated.Status)
	})

	t.Run("rerun canceled job waits for worker teardown", func(t *testing.T) {
		isolatedDB, isolatedDir := testutil.OpenTestDBWithDir(t)
		isolatedServer := NewServer(isolatedDB, config.DefaultConfig(), "")
		t.Cleanup(func() { require.NoError(t, isolatedServer.Close()) })
		repo, err := isolatedDB.GetOrCreateRepo(isolatedDir)
		require.NoError(t, err)
		commit, err := isolatedDB.GetOrCreateCommit(
			repo.ID, "rerun-canceled-running", "Author", "Subject", time.Now(),
		)
		require.NoError(t, err)
		job, err := isolatedDB.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-canceled-running", Agent: "test",
		})
		require.NoError(t, err)
		claimed, err := isolatedDB.ClaimJob("worker-canceled-running")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, isolatedDB.CancelJob(job.ID))

		w := serve(isolatedServer, testutil.MakeJSONRequest(
			t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID},
		))

		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), "still stopping")
	})

	t.Run("rerun done job", func(t *testing.T) {
		commit, _ := db.GetOrCreateCommit(repo.ID, "rerun-done", "Author", "Subject", time.Now())
		job, _ := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-done", Agent: "test"})
		// Claim and complete job
		var claimed *storage.ReviewJob
		for {
			claimed, _ = db.ClaimJob("worker-1")
			require.NotNil(t, claimed, "No job to claim")
			if claimed.ID == job.ID {
				break
			}
			testutil.CompleteReviewFixture(db, claimed.ID, "test", "prompt", "output")
		}
		testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output")

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))

		assert.Equal(t, http.StatusOK, w.Code, "Expected status 200, got %d: %s", w.Code, w.Body.String())

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed")
		assert.Equal(t, storage.JobStatusQueued, updated.Status)
	})

	t.Run("rerun reevaluates implicit effective model", func(t *testing.T) {
		isolatedDB, isolatedDir := testutil.OpenTestDBWithDir(t)
		server := NewServer(isolatedDB, config.DefaultConfig(), "")
		agentName := "rerun-implicit-model"
		agent.RegisterForTest(t, &commandTestAgent{name: agentName, command: "go"})

		repo, err := isolatedDB.GetOrCreateRepo(isolatedDir)
		require.NoError(t, err)
		commit, err := isolatedDB.GetOrCreateCommit(repo.ID, "rerun-implicit-model", "Author", "Subject", time.Now())
		require.NoError(t, err)
		job, err := isolatedDB.EnqueueJob(storage.EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "rerun-implicit-model",
			Agent:    agentName,
			Model:    "minimax-m2.5-free",
		})
		require.NoError(t, err)

		claimed, err := isolatedDB.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(isolatedDB, job.ID, agentName, "prompt", "output"))

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
		testutil.AssertStatusCode(t, w, http.StatusOK)

		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, updated.Status)
		assert.Empty(t, updated.Model, "rerun should recompute implicit model instead of preserving stale effective value")
	})

	t.Run("rerun with exact agent replaces only effective execution identity", func(t *testing.T) {
		const selectedAgent = "rerun-selected-agent"
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: selectedAgent})

		commit, err := db.GetOrCreateCommit(
			repo.ID, "rerun-selected-agent", "Author", "Subject", time.Now(),
		)
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID,
			GitRef: "rerun-selected-agent", Agent: "test",
			Model: "old-effective", Provider: "old-provider",
			RequestedModel: "requested-model", RequestedProvider: "requested-provider",
			BackupAgent: "backup-agent", BackupModel: "backup-model",
		})
		require.NoError(t, err)
		require.NoError(t, db.CancelJob(job.ID))
		subscriberID, events := server.broadcaster.Subscribe("")
		defer server.broadcaster.Unsubscribe(subscriberID)

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{
			JobID: job.ID, Agent: selectedAgent,
		}))
		testutil.AssertStatusCode(t, w, http.StatusOK)

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, updated.Status)
		assert.Equal(t, selectedAgent, updated.Agent)
		assert.Empty(t, updated.Model, "the selected agent should use its default model")
		assert.Empty(t, updated.Provider, "the selected agent should use its default provider")
		assert.Equal(t, "requested-model", updated.RequestedModel)
		assert.Equal(t, "requested-provider", updated.RequestedProvider)
		assert.Equal(t, "backup-agent", updated.BackupAgent)
		assert.Equal(t, "backup-model", updated.BackupModel)
		require.Len(t, events, 1)
		assert.Equal(t, selectedAgent, (<-events).Agent)
	})

	t.Run("rerun rejects invalid agent changes without mutating the job", func(t *testing.T) {
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "rerun-unstructured"})
		agent.RegisterForTest(t, &commandTestAgent{name: "rerun-unavailable", command: "roborev-command-that-does-not-exist"})
		for _, tt := range []struct {
			name, selected, reviewType, jobType, wantError string
			experiment                                     *storage.ExperimentAssignmentInput
		}{
			{name: "unknown", selected: "missing-rerun-agent", wantError: "unknown agent"},
			{name: "unavailable", selected: "rerun-unavailable", wantError: "unavailable"},
			{name: "structured", selected: "rerun-unstructured", reviewType: "custom", wantError: "schema-constrained reviews"},
			{name: "classifier", selected: "rerun-unstructured", reviewType: "design", jobType: storage.JobTypeClassify, wantError: "SchemaAgent"},
			{name: "classifier test agent", selected: "test", reviewType: "design", jobType: storage.JobTypeClassify, wantError: "production SchemaAgent"},
			{name: "experiment", selected: "test", wantError: "frozen experiment", experiment: &storage.ExperimentAssignmentInput{
				ExperimentID: "rerun-agent", DefinitionHash: "definition", DefinitionJSON: `{}`,
				Arm: "experiment", SubjectHash: "subject", EffectiveConfigHash: "effective", EffectiveConfigJSON: `{}`,
			}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				job, err := db.EnqueueJob(storage.EnqueueOpts{
					RepoID: repo.ID, GitRef: "rerun-" + tt.name, Agent: "test",
					ReviewType: tt.reviewType, JobType: tt.jobType, Experiment: tt.experiment,
				})
				require.NoError(t, err)
				require.NoError(t, db.CancelJob(job.ID))
				w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{
					JobID: job.ID, Agent: tt.selected,
				}))
				testutil.AssertStatusCode(t, w, http.StatusBadRequest)
				assert.Contains(t, w.Body.String(), tt.wantError)
				updated, err := db.GetJobByID(job.ID)
				require.NoError(t, err)
				assert.Equal(t, storage.JobStatusCanceled, updated.Status)
				assert.Equal(t, "test", updated.Agent)
			})
		}
	})

	t.Run("rerun stores configured ACP identity", func(t *testing.T) {
		isolatedDB, isolatedDir := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.ACP = config.ACPAgentConfigs{
			"rerun-acp": {Command: "go", Model: "acp-model"},
		}
		isolatedServer := NewServer(isolatedDB, cfg, "")
		t.Cleanup(func() { require.NoError(t, isolatedServer.Close()) })
		repo, err := isolatedDB.GetOrCreateRepo(isolatedDir)
		require.NoError(t, err)
		commit, err := isolatedDB.GetOrCreateCommit(
			repo.ID, "rerun-acp-agent", "Author", "Subject", time.Now(),
		)
		require.NoError(t, err)
		job, err := isolatedDB.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID,
			GitRef: "rerun-acp-agent", Agent: "test",
			RequestedModel: "original-model", RequestedProvider: "original-provider",
		})
		require.NoError(t, err)
		require.NoError(t, isolatedDB.CancelJob(job.ID))

		w := serve(isolatedServer, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{
			JobID: job.ID, Agent: "acp.rerun-acp",
		}))
		testutil.AssertStatusCode(t, w, http.StatusOK)

		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, "acp.rerun-acp", updated.Agent)
		assert.Equal(t, "acp-model", updated.Model)
	})

	t.Run("rerun queued job fails", func(t *testing.T) {
		commit, _ := db.GetOrCreateCommit(repo.ID, "rerun-queued", "Author", "Subject", time.Now())
		job, _ := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-queued", Agent: "test"})

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))

		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("rerun with invalid worktree path fails", func(t *testing.T) {
		repoDir := filepath.Join(tmpDir, "rerun-invalid-worktree")
		testutil.InitTestGitRepo(t, repoDir)

		repo, err := db.GetOrCreateRepo(repoDir)
		require.NoError(t, err)
		commit, err := db.GetOrCreateCommit(repo.ID, "rerun-stale-worktree", "Author", "Subject", time.Now())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:       repo.ID,
			CommitID:     commit.ID,
			GitRef:       "rerun-stale-worktree",
			Agent:        "test",
			WorktreePath: filepath.Join(tmpDir, "stale-worktree"),
		})
		require.NoError(t, err)

		for {
			claimed, err := db.ClaimJob("worker-stale-rerun")
			require.NoError(t, err)
			require.NotNil(t, claimed)
			if claimed.ID == job.ID {
				break
			}
			require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "test", "prompt", "output"))
		}
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output"))

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
		testutil.AssertStatusCode(t, w, http.StatusBadRequest)

		assert.Contains(t, w.Body.String(), "rerun job worktree path is stale or invalid")

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusDone, updated.Status)
	})

	t.Run("rerun nonexistent job fails", func(t *testing.T) {
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: 99999}))

		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("rerun with missing job_id fails", func(t *testing.T) {
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", map[string]any{}))

		assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	})
}

func TestRerunJobBroadcastsOnlyAcceptedRequest(t *testing.T) {
	server, db, tempDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(tempDir)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(
		repo.ID, "rerun-broadcast", "Author", "Subject", time.Now(),
	)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID,
		GitRef: "rerun-broadcast", Agent: "test",
	})
	require.NoError(t, err)
	require.NoError(t, db.CancelJob(job.ID))

	subscriberID, events := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subscriberID)
	body := daemonapi.RerunJobRequest{JobID: job.ID, RequestID: daemontest.UUIDPtr("rerun-broadcast-request")}

	first := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", body)
	firstResponse := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(firstResponse, first)
	require.Equal(t, http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	require.Len(t, events, 1)
	event := <-events
	assert.Equal(t, "job.enqueued", event.Type)
	assert.Equal(t, job.ID, event.JobID)
	assert.Equal(t, repo.RootPath, event.Repo)
	assert.Equal(t, repo.Name, event.RepoName)
	assert.Equal(t, job.GitRef, event.SHA)
	assert.Equal(t, job.Agent, event.Agent)

	replay := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", body)
	replayResponse := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(replayResponse, replay)
	require.Equal(t, http.StatusOK, replayResponse.Code, replayResponse.Body.String())
	assert.Empty(t, events, "idempotent replay must not broadcast again")
}

func TestResolveRerunClassifierModelUsesClassifierConfig(t *testing.T) {
	t.Parallel()
	repoPath := t.TempDir()
	testutil.InitTestGitRepo(t, repoPath)
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".roborev.toml"), []byte(
		"classify_model = \"classify-model\"\ndesign_model = \"design-model\"\n",
	), 0o644))

	const selectedAgent = "rerun-classifier-model"
	agent.RegisterForTest(t, &jobtest.FakeSchemaAgent{NameValue: selectedAgent})

	job := &storage.ReviewJob{
		Agent: selectedAgent, JobType: storage.JobTypeClassify,
		ReviewType: "design", Reasoning: "fast", RepoPath: repoPath,
	}
	opts, err := resolveRerunOpts(t.Context(), job, config.DefaultConfig(), nil, selectedAgent)
	require.NoError(t, err)
	assert.Equal(t, "classify-model", opts.Model)

	job.RequestedModel = "requested-model"
	opts, err = resolveRerunOpts(t.Context(), job, config.DefaultConfig(), nil, selectedAgent)
	require.NoError(t, err)
	assert.Equal(t, "classify-model", opts.Model)
}

func TestResolveRerunModelProviderUsesWorktreeConfig(t *testing.T) {
	mainRepo := t.TempDir()
	testutil.InitTestGitRepo(t, mainRepo)
	worktreeRepo := filepath.Join(t.TempDir(), "worktree")
	worktreeAdd := exec.CommandContext(t.Context(),
		"git", "-C", mainRepo, "worktree", "add", "--detach", worktreeRepo, "HEAD",
	)
	out, err := worktreeAdd.CombinedOutput()
	require.NoError(t, err, "git worktree add failed: %s", out)

	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".roborev.toml"), []byte("review_model = \"main-model\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(worktreeRepo, ".roborev.toml"), []byte("review_model = \"worktree-model\"\n"), 0o644))

	job := &storage.ReviewJob{
		Agent:        "test",
		JobType:      storage.JobTypeReview,
		ReviewType:   config.ReviewTypeDefault,
		Reasoning:    "thorough",
		RepoPath:     mainRepo,
		WorktreePath: worktreeRepo,
	}

	// Pair review_model with the job's agent so the configured model applies.
	cfg := config.DefaultConfig()
	cfg.ReviewAgent = "test"
	opts, err := resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, "worktree-model", opts.Model)
	assert.Empty(t, opts.Provider)
}

func TestResolveRerunModelProviderRejectsInvalidSettings(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mainConfig is the repository's .roborev.toml.
		mainConfig string
		// staleWorktree points the job at a directory outside any checkout.
		staleWorktree bool
		agent         string
		requested     bool
		wantErr       string
	}{
		{
			name:          "stale worktree",
			mainConfig:    "review_model = \"main-model\"\n",
			staleWorktree: true,
			wantErr:       "rerun job worktree path is stale or invalid",
		},
		{
			name:          "stale worktree with requested overrides",
			mainConfig:    "review_model = \"main-model\"\n",
			staleWorktree: true,
			requested:     true,
			wantErr:       "rerun job worktree path is stale or invalid",
		},
		{
			name:       "invalid setting with requested overrides",
			mainConfig: "review_reasoning = \"bogus\"\n",
			requested:  true,
			wantErr:    "review_reasoning",
		},
		{
			name:       "malformed config with requested overrides",
			mainConfig: "this is not valid toml [[[",
			requested:  true,
			wantErr:    "resolve workflow config",
		},
		{
			name:      "unknown agent with requested overrides",
			agent:     "missing-agent",
			requested: true,
			wantErr:   `invalid agent: unknown agent "missing-agent"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &storage.ReviewJob{
				Agent:      cmp.Or(tc.agent, "test"),
				JobType:    storage.JobTypeReview,
				ReviewType: config.ReviewTypeDefault,
				Reasoning:  "thorough",
				RepoPath:   t.TempDir(),
			}
			if tc.mainConfig != "" {
				require.NoError(t, os.WriteFile(filepath.Join(job.RepoPath, ".roborev.toml"), []byte(tc.mainConfig), 0o644))
			}
			if tc.staleWorktree {
				job.WorktreePath = t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(job.WorktreePath, ".roborev.toml"), []byte("review_model = \"stale-model\"\n"), 0o644))
			}
			if tc.requested {
				job.RequestedModel, job.RequestedProvider = "requested-model", "anthropic"
			}

			opts, err := resolveRerunOpts(t.Context(), job, config.DefaultConfig(), nil, "")
			require.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, opts.Model)
			assert.Empty(t, opts.Provider)
		})
	}
}

func TestResolveRerunModelProviderAllowsUnavailablePrimaryWithBackup(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		jobBackup, configBackup string
	}{
		{name: "configured backup", configBackup: "test"},
		{name: "stored backup", jobBackup: "test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", "")
			job := &storage.ReviewJob{
				Agent:       "claude-code",
				BackupAgent: tc.jobBackup,
				JobType:     storage.JobTypeReview,
				ReviewType:  config.ReviewTypeDefault,
				Reasoning:   "thorough",
				RepoPath:    t.TempDir(),
			}
			cfg := config.DefaultConfig()
			cfg.ReviewBackupAgent = tc.configBackup

			opts, err := resolveRerunOpts(t.Context(), job, cfg, nil, "")
			require.NoError(t, err)
			assert.Empty(t, opts.Model)
			assert.Empty(t, opts.Provider)
		})
	}
}

func TestGoalReviewRerunFallsBackToMainRepoWhenWorktreeIsMissing(t *testing.T) {
	server, db, tempDir := newTestServer(t)
	mainRepo := filepath.Join(tempDir, "goal-rerun")
	testutil.InitTestGitRepo(t, mainRepo)
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".roborev.toml"), []byte("review_model = \"main-model\"\n"), 0o644))
	repo, err := db.GetOrCreateRepo(mainRepo)
	require.NoError(t, err)
	removedWorktree := filepath.Join(tempDir, "removed-worktree")
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "frozen-goal-review", Agent: "test",
		ReviewType: config.ReviewTypeGoal, JobType: storage.JobTypeGoalReview,
		WorktreePath: removedWorktree,
	})
	require.NoError(t, err)
	require.NoError(t, db.CancelJob(job.ID))

	response := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	testutil.AssertStatusCode(t, response, http.StatusOK)

	rerun, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, rerun.Status)
}

// TestHandleAddCommentToJobStates tests that comments can be added to jobs
// in any state: queued, running, done, failed, and canceled.
func TestHandleAddCommentToJobStates(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	// Create repo and commit
	repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "test-repo"))
	require.NoError(t, err, "GetOrCreateRepo failed")
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123", "Author", "Test commit", time.Now())
	require.NoError(t, err, "GetOrCreateCommit failed")

	testCases := []struct {
		name   string
		status storage.JobStatus // empty string means keep as queued
	}{
		{"queued job", ""},
		{"running job", storage.JobStatusRunning},
		{"completed job", storage.JobStatusDone},
		{"failed job", storage.JobStatusFailed},
		{"canceled job", storage.JobStatusCanceled},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a job
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test-agent"})
			require.NoError(t, err, "EnqueueJob failed")

			// Set job to desired state
			if tc.status != "" {
				jobtest.SetJobStatus(t, db, job.ID, tc.status)
			}

			// Add comment via API
			reqData := daemonapi.AddCommentRequest{
				JobID:     job.ID,
				Commenter: "test-user",
				Comment:   "Test comment for " + tc.name,
			}
			w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", reqData))

			assert.Equal(t, http.StatusCreated, w.Code, "Expected status 201, got %d: %s", w.Code, w.Body.String())

			// Verify response contains the comment
			var resp storage.Response
			testutil.DecodeJSON(t, w, &resp)
			assert.Equal(t, "test-user", resp.Responder)
		})
	}
}

// TestHandleAddCommentToNonExistentJob tests that adding a comment to a
// non-existent job returns 404.
func TestHandleAddCommentToNonExistentJob(t *testing.T) {
	server, _, _ := newTestServer(t)

	reqData := daemonapi.AddCommentRequest{
		JobID:     99999,
		Commenter: "test-user",
		Comment:   "This should fail",
	}
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", reqData))

	assert.Equal(t, http.StatusNotFound, w.Code, "Expected status 404, got %d: %s", w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "job not found")
}

// TestHandleAddCommentWithoutReview tests that comments can be added to jobs
// that don't have a review yet (job exists but hasn't completed).
func TestHandleAddCommentWithoutReview(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	// Create repo, commit, and job (but NO review)
	job := createTestJob(t, db, filepath.Join(tmpDir, "test-repo"), "abc123", "test-agent")

	// Set job to running (no review exists yet)
	jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusRunning)

	// Verify no review exists
	_, err := db.GetReviewByJobID(job.ID)
	require.Error(t, err, "Expected no review to exist for job")

	// Add comment - should succeed even without a review
	reqData := daemonapi.AddCommentRequest{
		JobID:     job.ID,
		Commenter: "test-user",
		Comment:   "Comment on in-progress job without review",
	}
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", reqData))

	assert.Equal(t, http.StatusCreated, w.Code, "Expected status 201, got %d: %s", w.Code, w.Body.String())

	// Verify comment was stored
	comments, err := db.GetCommentsForJob(job.ID)
	require.NoError(t, err, "GetCommentsForJob failed")
	require.Len(t, comments, 1, "Expected 1 comment, got %d", len(comments))
	assert.Equal(t, "Comment on in-progress job without review", comments[0].Response)
}

func TestHandleAddCommentBroadcastsEvent(t *testing.T) {
	t.Run("job comment", func(t *testing.T) {
		server, db, tmpDir := newTestServer(t)
		job := createTestJob(t, db, filepath.Join(tmpDir, "test-repo"), "abc123", "test")
		_, eventCh := server.broadcaster.Subscribe("")

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", daemonapi.AddCommentRequest{
			JobID: job.ID, Commenter: "reviewer", Comment: "Looks good",
		}))
		require.Equal(t, http.StatusCreated, w.Code)

		select {
		case event := <-eventCh:
			assert.Equal(t, "review.commented", event.Type)
			assert.Equal(t, job.ID, event.JobID)
			assert.Equal(t, "abc123", event.SHA)
			assert.NotEmpty(t, event.Repo)
			assert.NotEmpty(t, event.RepoName)
		case <-time.After(time.Second):
			require.FailNow(t, "timed out waiting for review.commented event")
		}
	})

	t.Run("request ends after the comment is saved", func(t *testing.T) {
		server, db, tmpDir := newTestServer(t)
		job := createTestJob(t, db, filepath.Join(tmpDir, "test-repo"), "abc123", "test")
		_, eventCh := server.broadcaster.Subscribe("")

		// The insert takes no context, so a client that disconnects mid-request
		// still saves its comment; the event must still carry the repository.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := server.humaAddComment(ctx, &daemonapi.AddCommentInput{
			Body: daemonapi.AddCommentRequest{JobID: job.ID, Commenter: "reviewer", Comment: "Looks good"},
		})
		require.NoError(t, err)

		var event daemonapi.Event
		select {
		case event = <-eventCh:
		default:
		}
		assert.Equal(t, "review.commented", event.Type)
		assert.NotEmpty(t, event.Repo)
		assert.Equal(t, "abc123", event.SHA)
	})

	t.Run("goal review job comment", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		job := createTestGoalReviewJob(t, db, t.TempDir())
		_, eventCh := server.broadcaster.Subscribe("")

		_, err := server.humaAddComment(t.Context(), &daemonapi.AddCommentInput{
			Body: daemonapi.AddCommentRequest{
				JobID: job.ID, Commenter: "reviewer", Comment: "Review complete",
			},
		})
		require.NoError(t, err)

		var event daemonapi.Event
		select {
		case event = <-eventCh:
		default:
		}
		assert.Equal(t, "goal_review.commented", event.Type)
		assert.Equal(t, job.ID, event.JobID)
	})

	t.Run("commit comment", func(t *testing.T) {
		server, db, tmpDir := newTestServer(t)
		repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "test-repo"))
		require.NoError(t, err)
		_, err = db.GetOrCreateCommit(repo.ID, "def456", "Author", "Subject", time.Now())
		require.NoError(t, err)
		_, eventCh := server.broadcaster.Subscribe("")

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", daemonapi.AddCommentRequest{
			SHA: "def456", Commenter: "reviewer", Comment: "Commit context",
		}))
		require.Equal(t, http.StatusCreated, w.Code)

		select {
		case event := <-eventCh:
			assert.Equal(t, "review.commented", event.Type)
			assert.Zero(t, event.JobID)
			assert.Equal(t, "def456", event.SHA)
			assert.Equal(t, repo.RootPath, event.Repo)
			assert.Equal(t, repo.Name, event.RepoName)
		case <-time.After(time.Second):
			require.FailNow(t, "timed out waiting for review.commented event")
		}
	})
}

func TestHandleCloseReview_ReopenDuringAutoClose(t *testing.T) {
	server, db, dir := newTestServer(t)
	job := createTestJob(t, db, dir, "abc123", "test")
	_, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output"))
	require.NoError(t, db.MarkReviewClosedByJobID(job.ID, true))
	_, events := server.broadcaster.Subscribe("")
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/review/close", daemonapi.CloseReviewRequest{JobID: job.ID})

	// Pause completion between the auto-close write and its broadcasts.
	pool := server.workerPool
	mu := &pool.AttemptTransitionsMu
	mu.RLock()
	done := make(chan int, 1)
	go func() { done <- serve(server, req).Code }()
	// Wait until the handler queues for the write lock or finishes early.
	assert.Eventually(t, func() bool {
		if !mu.TryRLock() {
			return true
		}
		mu.RUnlock()
		return len(done) != 0
	}, time.Second, time.Millisecond)
	pool.BroadcastReviewCompletion(job, daemonapi.Event{Type: "review.completed", JobID: job.ID}, true)
	mu.RUnlock()

	require.Equal(t, http.StatusOK, <-done)
	for _, want := range []string{"review.completed", "review.closed", "review.reopened"} {
		select {
		case event := <-events:
			require.Equal(t, want, event.Type)
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
	}
}

func TestHandleCloseReview_BroadcastsEvent(t *testing.T) {
	reviewJob := func(t *testing.T, db *storage.DB, dir string) *storage.ReviewJob {
		return createTestJob(t, db, dir, "abc123", "test")
	}
	for _, tc := range []struct {
		name              string
		create            func(*testing.T, *storage.DB, string) *storage.ReviewJob
		closed            bool
		wantType, wantSHA string
		wantAgent         string
	}{
		{"close review", reviewJob, true, "review.closed", "abc123", "test"},
		{"reopen review", reviewJob, false, "review.reopened", "abc123", "test"},
		{"close goal review", createTestGoalReviewJob, true, "goal_review.closed", "goal-review-digest", ""},
		{"reopen goal review", createTestGoalReviewJob, false, "goal_review.reopened", "goal-review-digest", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			server, db, tmpDir := newTestServer(t)
			job := tc.create(t, db, tmpDir)
			claimed, err := db.ClaimJob("worker-1")
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)
			require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output"))
			if !tc.closed {
				require.NoError(t, db.MarkReviewClosedByJobID(job.ID, true))
			}

			_, eventCh := server.broadcaster.Subscribe("")
			w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/review/close", daemonapi.CloseReviewRequest{
				JobID: job.ID, Closed: tc.closed,
			}))
			require.Equal(t, http.StatusOK, w.Code)

			select {
			case event := <-eventCh:
				assert.Equal(tc.wantType, event.Type)
				assert.Equal(job.ID, event.JobID)
				assert.NotEmpty(event.Repo)
				assert.NotEmpty(event.RepoName)
				assert.Equal(tc.wantSHA, event.SHA)
				if tc.wantAgent != "" {
					assert.Equal(tc.wantAgent, event.Agent)
				}
			case <-time.After(time.Second):
				require.FailNow(t, "timed out waiting for "+tc.wantType+" event")
			}
		})
	}
}

func TestHandleCloseReview_RepoFilteredSubscriber(t *testing.T) {
	assert := assert.New(t)
	server, db, tmpDir := newTestServer(t)

	job := createTestJob(t, db, tmpDir, "filter123", "test")
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output"))

	// Look up the normalized repo path used in the DB
	loaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)

	// Subscribe with repo filter — should receive the event
	_, filteredCh := server.broadcaster.Subscribe(loaded.RepoPath)
	// Subscribe with wrong repo — should NOT receive the event
	_, wrongCh := server.broadcaster.Subscribe("/nonexistent/repo")

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/review/close", daemonapi.CloseReviewRequest{
		JobID:  job.ID,
		Closed: true,
	}))
	assert.Equal(http.StatusOK, w.Code)

	// Filtered subscriber receives the event
	select {
	case event := <-filteredCh:
		assert.Equal("review.closed", event.Type)
		assert.Equal(job.ID, event.JobID)
	case <-time.After(time.Second):
		require.FailNow(t, "repo-filtered subscriber did not receive review.closed")
	}

	// Wrong-repo subscriber does not receive the event
	require.Empty(t, wrongCh, "wrong-repo subscriber received an event")
}

func TestHandleEnqueue_BroadcastsEvent(t *testing.T) {
	assert := assert.New(t)
	server, _, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "testrepo")
	testutil.InitTestGitRepo(t, repoDir)
	sha := testutil.GetHeadSHA(t, repoDir)

	_, eventCh := server.broadcaster.Subscribe("")

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir,
		GitRef:   sha,
		Agent:    "test",
	}))

	assert.Equal(http.StatusCreated, w.Code)

	select {
	case event := <-eventCh:
		assert.Equal("job.enqueued", event.Type)
		// Repo path is resolved by git (symlinks, short names),
		// so compare non-empty rather than exact match.
		assert.NotEmpty(event.Repo)
		assert.Equal(sha, event.SHA)
		assert.Equal("test", event.Agent)
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for job.enqueued event")
	}
}

func TestResolveAnalysisRerunAgentSettings(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repoPath := repo.Path()
	const original, selected = "analysis-original", "analysis-selected"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: original})
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: selected})
	job := &storage.ReviewJob{Agent: original, Model: "old-model", Provider: "old-provider", RequestedModel: "old-model", AnalysisType: "refactor", RepoPath: repoPath}
	cfg := config.DefaultConfig()
	cfg.AnalyzeAgent, cfg.AnalyzeModel, cfg.AnalyzeReasoning = "no-such-agent", "new-model", "low"
	opts, err := resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, original, opts.Agent)
	assert.Equal(t, "old-model", opts.Model)
	assert.Equal(t, "old-provider", opts.Provider)
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, original)
	require.NoError(t, err)
	assert.Equal(t, "old-model", opts.Model)
	assert.Equal(t, "old-provider", opts.Provider)
	opts, err = resolveRerunOpts(t.Context(), job, config.DefaultConfig(), nil, selected)
	require.NoError(t, err)
	assert.Equal(t, selected, opts.Agent)
	assert.Empty(t, opts.Model)
	assert.Empty(t, opts.Provider)
	job.RequestedModel = ""
	cfg.AnalyzeAgent, cfg.AnalyzeModel = original, "preferred-model"
	cfg.ReviewBackupAgent, cfg.ReviewBackupModel = selected, "backup-model"
	job.Agent, job.Model, job.BudgetOriginalAgent = selected, "backup-model", original
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, original, opts.Agent)
	assert.Equal(t, "preferred-model", opts.Model)
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, original)
	require.NoError(t, err)
	assert.Equal(t, original, opts.Agent)
	assert.Equal(t, "preferred-model", opts.Model)
	cfg.AnalyzeAgent, cfg.AnalyzeModel = selected, "selected-analysis-model"
	job.BudgetOriginalAgent = ""
	job.Agent, job.Model, job.Provider = original, "old-model", "old-provider"
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, selected)
	require.NoError(t, err)
	assert.Equal(t, selected, opts.Agent)
	assert.Equal(t, "selected-analysis-model", opts.Model)
	assert.Empty(t, opts.Provider)

	repo.AddRemote("origin", "https://example.com/team/project.git")
	cfg = config.DefaultConfig()
	cfg.AnalyzeAgent, cfg.ReviewAgent = selected, selected
	cfg.Projects = map[string]config.ProjectConfig{"example.com/team/project": {ReviewModel: "project-model"}}
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, selected)
	require.NoError(t, err)
	assert.Equal(t, "project-model", opts.Model)
}

func TestRerunAfterSignInFailureUsesCurrentAgent(t *testing.T) {
	const signedOut, current = "rerun-signed-out", "rerun-signed-in"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: signedOut})
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: current})
	db, repoPath := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = current
	server := NewServer(db, cfg, "")
	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "rerun-signin", "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "rerun-signin", Agent: signedOut,
		Model: "old-model", RequestedModel: "old-model", RequestedProvider: "old-provider",
	})
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	_, err = db.FailJob(job.ID, "worker-1", agent.SignInErrorText(signedOut, "", "Not logged in"))
	require.NoError(t, err)
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	testutil.AssertStatusCode(t, w, http.StatusOK)
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)

	assert.Equal(t, storage.JobStatusQueued, updated.Status)
	assert.Equal(t, current, updated.Agent)
	assert.Empty(t, updated.Model)
	assert.Empty(t, updated.Provider)
}

func TestResolveRerunAgentAfterFailure(t *testing.T) {
	const stored, current = "rerun-kept", "rerun-current"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: stored})
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: current})
	repoPath := t.TempDir()
	signInError := agent.SignInErrorText(stored, "", "Not logged in")
	requested := storage.ReviewJob{
		JobType: storage.JobTypeReview, Error: signInError,
		Model: "requested-model", RequestedModel: "requested-model",
	}
	moved := requested
	moved.Error = "agent: failed"
	moved.Model, moved.Provider, moved.RequestedProvider = "current-model", "current-provider", "requested-provider"
	prompt := requested
	prompt.Source = storage.JobSourceReviewPrompt
	goal := requested
	goal.JobType = storage.JobTypeGoalReview
	for _, tt := range []struct {
		name, defaultAgent, backup, codexCmd string
		job                                  storage.ReviewJob
		wantAgent, wantModel, wantProvider   string
	}{
		{"other failure", current, "", "codex", moved, "", "current-model", "current-provider"},
		{"review prompt", current, "", "codex", prompt, "", "requested-model", ""},
		{"goal review", current, "", "codex", goal, "", "requested-model", ""},
		{"backup is the stored agent", "codex", stored, "missing-codex-command", requested, "", "requested-model", ""},
		{"backup is another agent", "codex", current, "missing-codex-command", requested, current, "backup-model", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			cfg := config.DefaultConfig()
			cfg.DefaultAgent, cfg.CodexCmd = tt.defaultAgent, tt.codexCmd
			cfg.DefaultBackupAgent, cfg.DefaultBackupModel = tt.backup, "backup-model"
			job := tt.job
			job.Agent, job.RepoPath = stored, repoPath
			opts, err := resolveRerunOpts(t.Context(), &job, cfg, nil, "")
			require.NoError(t, err)
			assert.Equal(tt.wantAgent, opts.Agent)
			assert.Equal(tt.wantModel, opts.Model)
			assert.Equal(tt.wantProvider, opts.Provider)
		})
	}
}

func TestHandleAddCommentSecondCheckout(t *testing.T) {
	server, db, dir := newTestServer(t)
	for _, name := range []string{"original", "twin"} {
		job := createTestJob(t, db, filepath.Join(dir, name), "abc123", "test")
		require.NoError(t, pgsync.SetRepoIdentity(db, job.RepoID, "https://example.invalid/team/repo.git"))
		claimed, err := db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output"))
	}
	_, events := server.broadcaster.Subscribe("")
	post := func(path string) *httptest.ResponseRecorder {
		return serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
			"sha": "abc123", "repo_path": path, "commenter": "reviewer", "comment": "After",
		}))
	}
	path := filepath.Join(dir, "original")
	w := post(path)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Len(t, events, 1)
	assert.Equal(t, filepath.ToSlash(filepath.Join(dir, "twin")), (<-events).Repo)
	shown, err := server.humaGetReview(t.Context(), &daemonapi.GetReviewInput{JobID: -1, SHA: "abc123", Repo: path})
	require.NoError(t, err)
	comments, err := db.GetCommentsForJob(shown.Body.JobID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "After", comments[0].Response)
	w = post("")
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "job comment --job")
	w = post(filepath.Join(dir, "unknown"))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Empty(t, events)
}

func TestHandleAddCommentRefFallback(t *testing.T) {
	for _, state := range []string{"queued", "legacy", "dirty"} {
		t.Run(state, func(t *testing.T) {
			server, db, dir := newTestServer(t)
			path := filepath.Join(dir, "original")
			job := createTestJob(t, db, path, "abc123", "test")
			twin := createTestJob(t, db, filepath.Join(dir, "twin"), "abc123", "test")
			ref := "abc123"
			switch state {
			case "legacy":
				_, err := db.ExecContext(t.Context(), `INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, uuid, migration_error) VALUES (?, 'test', 'old', datetime('now'), 0, '00000000-0000-4000-8000-000000000001', 'AI conversion required')`, job.ID)
				require.NoError(t, err)
			case "dirty":
				ref = "dirty"
				for _, j := range []*storage.ReviewJob{job, twin} {
					require.NoError(t, pgsync.SetRepoIdentity(db, j.RepoID, "https://example.invalid/team/repo.git"))
					_, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET git_ref = 'dirty' WHERE id = ?", j.ID)
					require.NoError(t, err)
					_, err = db.ClaimJob("worker")
					require.NoError(t, err)
					require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "test", "prompt", "output"))
				}
			}
			w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
				"sha": ref, "repo_path": path, "commenter": "reviewer", "comment": "After",
			}))
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			var comment storage.Response
			testutil.DecodeJSON(t, w, &comment)
			if state == "dirty" {
				assert.Equal(t, &job.ID, comment.JobID)
			} else {
				assert.Equal(t, job.CommitID, comment.CommitID)
			}
		})
	}
}

func TestHandleAddCommentRefErrors(t *testing.T) {
	server, db, dir := newTestServer(t)
	path := filepath.Join(dir, "original")
	createTestJob(t, db, path, "abc123", "test")
	createTestJob(t, db, filepath.Join(dir, "fork"), "def456", "test")
	_, events := server.broadcaster.Subscribe("")
	post := func(sha string) *httptest.ResponseRecorder {
		return serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
			"sha": sha, "repo_path": path, "commenter": "reviewer", "comment": "After",
		}))
	}
	w := post("def456")
	assert.Equal(t, http.StatusNotFound, w.Code)

	_, err := db.ExecContext(t.Context(), "ALTER TABLE reviews RENAME TO unavailable_reviews")
	require.NoError(t, err)
	w = post("abc123")
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "look up review")
	assert.Empty(t, events)
}

func TestHandleAddCommentBranchRangeReview(t *testing.T) {
	t.Run("comments on branch range review shown by job show", func(t *testing.T) {
		server, db, dir := newTestServer(t)
		path := filepath.Join(dir, "repo")
		repo, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)

		base := "1111111111111111111111111111111111111111"
		head := "2222222222222222222222222222222222222222"
		rangeJob, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:  repo.ID,
			GitRef:  base + ".." + head,
			Agent:   "test",
			JobType: storage.JobTypeRange,
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, rangeJob.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, rangeJob.ID, "test", "prompt", "FAIL: finding"))

		// Auto-design range review must not hijack the comment lookup.
		autoJob, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:  repo.ID,
			GitRef:  base + ".." + head,
			Agent:   "test",
			JobType: storage.JobTypeRange,
			Source:  storage.JobSourceAutoDesign,
		})
		require.NoError(t, err)
		claimed, err = db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, autoJob.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, autoJob.ID, "test", "prompt", "FAIL: auto"))

		shown, err := server.humaGetReview(t.Context(), &daemonapi.GetReviewInput{
			JobID: -1, SHA: head, Repo: path, RangeFallback: true,
		})
		require.NoError(t, err)
		require.Equal(t, rangeJob.ID, shown.Body.JobID)

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
			"sha": head, "repo_path": path, "commenter": "reviewer", "comment": "false alarm",
		}))
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

		comments, err := db.GetCommentsForJob(rangeJob.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, "false alarm", comments[0].Response)

		autoComments, err := db.GetCommentsForJob(autoJob.ID)
		require.NoError(t, err)
		assert.Empty(t, autoComments)
	})

	t.Run("exact commit review takes precedence over range review", func(t *testing.T) {
		server, db, dir := newTestServer(t)
		path := filepath.Join(dir, "repo")
		repo, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)

		base := "1111111111111111111111111111111111111111"
		head := "2222222222222222222222222222222222222222"
		exactJob := createTestJob(t, db, path, head, "test")
		claimed, err := db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, exactJob.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, exactJob.ID, "test", "prompt", "exact"))

		rangeJob, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:  repo.ID,
			GitRef:  base + ".." + head,
			Agent:   "test",
			JobType: storage.JobTypeRange,
		})
		require.NoError(t, err)
		claimed, err = db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, rangeJob.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, rangeJob.ID, "test", "prompt", "range"))

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
			"sha": head, "repo_path": path, "commenter": "reviewer", "comment": "on exact",
		}))
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

		exactComments, err := db.GetCommentsForJob(exactJob.ID)
		require.NoError(t, err)
		require.Len(t, exactComments, 1)
		assert.Equal(t, "on exact", exactComments[0].Response)

		rangeComments, err := db.GetCommentsForJob(rangeJob.ID)
		require.NoError(t, err)
		assert.Empty(t, rangeComments)
	})

	t.Run("range review in second checkout with shared identity", func(t *testing.T) {
		server, db, dir := newTestServer(t)
		localPath := filepath.Join(dir, "local")
		peerPath := filepath.Join(dir, "peer")
		localRepo, err := db.GetOrCreateRepo(localPath)
		require.NoError(t, err)
		peerRepo, err := db.GetOrCreateRepo(peerPath)
		require.NoError(t, err)
		require.NoError(t, pgsync.SetRepoIdentity(db, localRepo.ID, "https://example.invalid/team/branch-repo.git"))
		require.NoError(t, pgsync.SetRepoIdentity(db, peerRepo.ID, "https://example.invalid/team/branch-repo.git"))

		base := "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"
		head := "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
		rangeJob, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:  peerRepo.ID,
			GitRef:  base + ".." + head,
			Agent:   "test",
			JobType: storage.JobTypeRange,
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.Equal(t, rangeJob.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, rangeJob.ID, "test", "prompt", "peer branch review"))

		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/comment", map[string]string{
			"sha": head, "repo_path": localPath, "commenter": "reviewer", "comment": "cross-checkout note",
		}))
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

		comments, err := db.GetCommentsForJob(rangeJob.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, "cross-checkout note", comments[0].Response)
	})
}
