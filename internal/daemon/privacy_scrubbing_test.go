package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func TestDeleteRepoCascadeRemovesJobLogsOnDisk(t *testing.T) {
	server, db, dir := newTestServer(t)
	targetJob := createTestJob(t, db, dir, "cascade-delete-target", "test")
	otherDir := t.TempDir()
	otherJob := createTestJob(t, db, otherDir, "cascade-delete-keep", "test")

	require.NoError(t, os.MkdirAll(joblog.JobLogDir(), 0o700))
	targetLog := joblog.JobLogPath(targetJob.ID)
	targetAgent := filepath.Join(joblog.JobLogDir(), filepath.Base(targetLog[:len(targetLog)-4]+".agent"))
	otherLog := joblog.JobLogPath(otherJob.ID)
	require.NoError(t, os.WriteFile(targetLog, []byte("sensitive finding output\n"), 0o600))
	require.NoError(t, os.WriteFile(targetAgent, []byte("test\n"), 0o600))
	require.NoError(t, os.WriteFile(otherLog, []byte("other repo output\n"), 0o600))

	rec := postRepoManagement(t, server, "delete", map[string]any{
		"repo_id": targetJob.RepoID,
		"cascade": true,
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	assert.NoFileExists(t, targetLog, "deleted repo job log must be removed")
	assert.NoFileExists(t, targetAgent, "deleted repo job agent metadata must be removed")
	assert.FileExists(t, otherLog, "unrelated repo job log must remain untouched")
}

func TestEnqueueRejectsProxyURLCredentialsBeforeStoringJob(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("main.go", "package main\n", "init")

	payload, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
		Model:    "sonnet@http://user:supersecret@127.0.0.1:1",
	})
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "must not embed credentials")
	assert.NotContains(t, rec.Body.String(), "supersecret")

	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs, "job with credentialed proxy URL must never be stored")
}

func TestRemoveJobLogsDefersActiveWriterUntilClose(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const jobID int64 = 777

	w := joblog.NewJobLogWriter(jobID)
	_, err := w.Write([]byte("live review output\n"))
	require.NoError(t, err)
	require.NoError(t, joblog.RecordJobLogAgent(jobID, "test"))
	require.NoError(t, joblog.MarkJobLogForAppend(jobID))

	require.NoError(t, joblog.RemoveJobLogs([]int64{jobID}))
	require.NoError(t, w.Close())

	assert.NoFileExists(t, joblog.JobLogPath(jobID), "active job log must be deleted when its writer closes")
	assert.NoFileExists(t, filepath.Join(joblog.JobLogDir(), "777.agent"))
	assert.NoFileExists(t, filepath.Join(joblog.JobLogDir(), "777.append"))
}

func TestRemoveJobLogsBlocksLateWriterAfterDelete(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const jobID int64 = 778

	require.NoError(t, joblog.RemoveJobLogs([]int64{jobID}))

	// A running worker that opens its log writer after cascade deletion must not
	// recreate log or metadata files on disk.
	require.NoError(t, joblog.TruncateJobLog(jobID))
	require.NoError(t, joblog.RecordJobLogAgent(jobID, "test"))
	require.NoError(t, joblog.MarkJobLogForAppend(jobID))
	w := joblog.NewAgentJobLogWriter(jobID, "test")
	_, err := w.Write([]byte("late worker output\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	assert.NoFileExists(t, joblog.JobLogPath(jobID))
	assert.NoFileExists(t, filepath.Join(joblog.JobLogDir(), "778.agent"))
	assert.NoFileExists(t, filepath.Join(joblog.JobLogDir(), "778.append"))
}

func TestRerunRejectsInvalidResolvedModelWithoutDiscardingReview(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("main.go", "package main\n", "init")
	dbRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(dbRepo.ID, sha, "Test", "init", time.Now())
	require.NoError(t, err)

	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   dbRepo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "claude-code",
	})
	require.NoError(t, err)
	// Simulate a pre-existing legacy DB row stored before model validation.
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET model = 'sonnet@', requested_model = 'sonnet@' WHERE id = ?`, job.ID)
	require.NoError(t, err)
	claimed, err := db.ClaimJob("w1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"existing review output","verdict":"pass","findings":[]}`))

	payload, err := json.Marshal(map[string]any{"job_id": job.ID})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Output, "existing review output", "existing review must not be discarded when rerun fails validation")

	// Obsolete implicit model (RequestedModel == "") that has since been cleared
	// in config must be allowed to rerun cleanly.
	clearedJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   dbRepo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "test",
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET model = 'sonnet@' WHERE id = ?`, clearedJob.ID)
	require.NoError(t, err)
	claimed2, err := db.ClaimJob("w1")
	require.NoError(t, err)
	require.Equal(t, clearedJob.ID, claimed2.ID)
	require.NoError(t, db.CompleteJob(clearedJob.ID, "prompt", `{"schema_version":4,"summary":"old review","verdict":"pass","findings":[]}`))

	payload2, err := json.Marshal(map[string]any{"job_id": clearedJob.ID})
	require.NoError(t, err)
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(payload2))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
}

func writeFakeExecutable(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(t.TempDir(), name+".cmd")
		require.NoError(t, os.WriteFile(path, []byte("@echo off\r\nexit /b 0\r\n"), 0o755))
		return path
	}
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	return path
}

func TestRerunRejectsInvalidDynamicBackupWithoutDiscardingReview(t *testing.T) {
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	t.Cleanup(testutil.MockExecutable(t, "fake-claude", 0))
	fakeClaude, err := exec.LookPath("fake-claude")
	require.NoError(t, err)
	cfg.ClaudeCodeCmd = fakeClaude
	server := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { _ = server.Close() })

	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "configure invalid backup model")
	sha := repo.CommitFile("main.go", "package main\n", "init")
	dbRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(dbRepo.ID, sha, "Test", "init", time.Now())
	require.NoError(t, err)

	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   dbRepo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "test",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("w1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"keep this review","verdict":"pass","findings":[]}`))

	payload, err := json.Marshal(map[string]any{"job_id": job.ID})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Output, "keep this review")
}

func TestRerunIgnoresUnusedInvalidBackupConfig(t *testing.T) {
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = filepath.Join(t.TempDir(), "missing-claude")
	server := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { _ = server.Close() })

	runRerun := func(t *testing.T, toml string, optsFn func(*storage.EnqueueOpts)) {
		t.Helper()
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", toml, "repo config")
		sha := repo.CommitFile("main.go", "package main\n", "init")
		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		commit, err := db.GetOrCreateCommit(dbRepo.ID, sha, "Test", "init", time.Now())
		require.NoError(t, err)

		opts := storage.EnqueueOpts{
			RepoID:   dbRepo.ID,
			CommitID: commit.ID,
			GitRef:   sha,
			Agent:    "test",
		}
		if optsFn != nil {
			optsFn(&opts)
		}
		job, err := db.EnqueueJob(opts)
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"done","verdict":"pass","findings":[]}`))

		payload, err := json.Marshal(map[string]any{"job_id": job.ID})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, db.CancelJob(job.ID))
	}

	t.Run("unavailable backup agent", func(t *testing.T) {
		runRerun(t, `
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, nil)
	})

	t.Run("no backup agent with invalid backup model", func(t *testing.T) {
		runRerun(t, `
review_backup_model = "sonnet@"
`, nil)
	})

	t.Run("backup matches primary agent", func(t *testing.T) {
		runRerun(t, `
review_backup_agent = "test"
review_backup_model = "sonnet@"
`, nil)
	})

	t.Run("supplied review settings without backup ignores dynamic backup", func(t *testing.T) {
		t.Cleanup(testutil.MockExecutable(t, "fake-claude", 0))
		fakeClaude, err := exec.LookPath("fake-claude")
		require.NoError(t, err)
		cfg.ClaudeCodeCmd = fakeClaude
		t.Cleanup(func() { cfg.ClaudeCodeCmd = filepath.Join(t.TempDir(), "missing-claude") })

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "repo config")
		sha := repo.CommitFile("main.go", "package main\n", "init")
		enqPayload, err := json.Marshal(daemonapi.EnqueueRequest{
			RepoPath:       repo.Path(),
			GitRef:         sha,
			Agent:          "test",
			ReviewPrompt:   "prebuilt prompt",
			ReviewSettings: &daemonapi.SuppliedReviewSettings{},
		})
		require.NoError(t, err)
		enqReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(enqPayload))
		enqReq.Header.Set("Content-Type", "application/json")
		enqRec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(enqRec, enqReq)
		require.Equal(t, http.StatusCreated, enqRec.Code, enqRec.Body.String())

		var enqueued storage.ReviewJob
		require.NoError(t, json.Unmarshal(enqRec.Body.Bytes(), &enqueued))
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, enqueued.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(enqueued.ID, "prompt", `{"schema_version":4,"summary":"done","verdict":"pass","findings":[]}`))

		rerunPayload, err := json.Marshal(map[string]any{"job_id": enqueued.ID})
		require.NoError(t, err)
		rerunReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(rerunPayload))
		rerunReq.Header.Set("Content-Type", "application/json")
		rerunRec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rerunRec, rerunReq)
		require.Equal(t, http.StatusOK, rerunRec.Code, rerunRec.Body.String())
		require.NoError(t, db.CancelJob(enqueued.ID))
	})

	t.Run("acp backup discards unrelated global default_backup_model", func(t *testing.T) {
		fakeACP := writeFakeExecutable(t, "fake-acp")
		prevACP := cfg.ACP
		prevDefaultBackupModel := cfg.DefaultBackupModel
		cfg.ACP = config.ACPAgentConfigs{"custom": {Command: fakeACP}}
		cfg.DefaultBackupModel = "sonnet@http://user:pw@127.0.0.1:1"
		t.Cleanup(func() {
			cfg.ACP = prevACP
			cfg.DefaultBackupModel = prevDefaultBackupModel
		})

		runRerun(t, `
review_backup_agent = "acp.custom"
`, nil)
	})
}

func TestRebuttalRejectsInvalidParentModelBeforeSavingComment(t *testing.T) {
	server, db, _ := newTestServer(t)
	dbRepo := testutil.CreateTestRepo(t, db)
	job := testutil.CreateCompletedReview(t, db, dbRepo.ID, "abc123", "test", "Bad check: nil deref.")

	// Simulate a legacy stored review row with an invalid proxy model spec.
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET model = 'sonnet@' WHERE id = ?`, job.ID)
	require.NoError(t, err)

	payload, err := json.Marshal(map[string]any{
		"job_id":    job.ID,
		"finding":   "Bad check",
		"comment":   "false positive because guard runs earlier",
		"commenter": "tester",
	})
	require.NoError(t, err)

	_, evCh := server.broadcaster.Subscribe("")
	// Repeat the request twice to verify neither attempt saves a comment or broadcasts.
	for range 2 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/rebuttal", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}

	assert.Empty(t, evCh, "rejected rebuttal must not broadcast review.commented")
	comments, err := db.GetCommentsForJob(job.ID)
	require.NoError(t, err)
	assert.Empty(t, comments, "rejected rebuttal must not save or duplicate comments")
}

func TestEnqueueRejectsInvalidSuppliedBackupAndPanelFallbackModels(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", `
[review.subagents.general]
agent = "test"
fallbacks = [{ agent = "claude-code", model = "sonnet@" }]

[review.panels.bad_fallback]
members = ["general"]
`, "panel with invalid fallback model")
	sha := repo.CommitFile("main.go", "package main\n", "init")

	// Supplied single review with invalid backup_model must be rejected before persistence.
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "supplied-backup-check"})
	suppliedPayload, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath:     repo.Path(),
		GitRef:       sha,
		Agent:        "test",
		ReviewPrompt: "review this",
		ReviewSettings: &daemonapi.SuppliedReviewSettings{
			BackupAgent: "supplied-backup-check",
			BackupModel: "sonnet@http://user:pw@127.0.0.1:1",
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(suppliedPayload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Named panel with an invalid fallback model must be rejected before persistence.
	panelPayload, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Panel:    "bad_fallback",
	})
	require.NoError(t, err)
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(panelPayload))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusBadRequest, rec2.Code, rec2.Body.String())

	// Supplied backup matching primary agent must still reject credentialed backup_model.
	sameAgentPayload, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath:     repo.Path(),
		GitRef:       sha,
		Agent:        "test",
		ReviewPrompt: "review this",
		ReviewSettings: &daemonapi.SuppliedReviewSettings{
			BackupAgent: "test",
			BackupModel: "sonnet@http://user:leakedpass@127.0.0.1:1",
		},
	})
	require.NoError(t, err)
	req3 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(sameAgentPayload))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec3, req3)
	require.Equal(t, http.StatusBadRequest, rec3.Code, rec3.Body.String())
	assert.NotContains(t, rec3.Body.String(), "leakedpass")

	// Panel member whose unavailable primary has a credential-bearing model must
	// not persist that model into PanelMemberConfigJSON even when top-level
	// review_backup_agent falls back to an available agent.
	unavailDB, _ := testutil.OpenTestDBWithDir(t)
	unavailCfg := config.DefaultConfig()
	unavailCfg.ClaudeCodeCmd = filepath.Join(t.TempDir(), "missing-claude-binary")
	unavailServer := newServerWithLogs(unavailDB, unavailCfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { _ = unavailServer.Close() })

	// Leading @http:// proxy URL with credentials must reject with HTTP 400 and
	// redact credentials even when the requested agent binary is not installed.
	missingModelPayload, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "claude-code",
		Model:    "@http://user:leakedpass2@127.0.0.1:1",
	})
	require.NoError(t, err)
	req4 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(missingModelPayload))
	req4.Header.Set("Content-Type", "application/json")
	rec4 := httptest.NewRecorder()
	unavailServer.httpServer.Handler.ServeHTTP(rec4, req4)
	require.Equal(t, http.StatusBadRequest, rec4.Code, rec4.Body.String())
	assert.NotContains(t, rec4.Body.String(), "leakedpass2")

	repo.CommitFile(".roborev.toml", `
review_backup_agent = "test"

[review.subagents.unavail]
agent = "claude-code"
model = "sonnet@http://user:leakedpass3@127.0.0.1:1"

[review.panels.unavail_panel]
members = ["unavail"]
`, "panel with unavailable credentialed primary")
	panelPayload2, err := json.Marshal(daemonapi.EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Panel:    "unavail_panel",
	})
	require.NoError(t, err)
	req5 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(panelPayload2))
	req5.Header.Set("Content-Type", "application/json")
	rec5 := httptest.NewRecorder()
	unavailServer.httpServer.Handler.ServeHTTP(rec5, req5)
	require.Equal(t, http.StatusBadRequest, rec5.Code, rec5.Body.String())
	assert.NotContains(t, rec5.Body.String(), "leakedpass3")

	unavailJobs, err := listing.ListJobs(unavailDB, "", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, unavailJobs, "unavailable panel member with credentialed model must not be stored")

	// Supplied synthesis checker/label models in PanelMemberConfigJSON must be rejected before write.
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID:                1,
		GitRef:                sha,
		Agent:                 "test",
		JobType:               storage.JobTypeSynthesis,
		PanelMemberConfigJSON: `{"check":{"model":"sonnet@http://user:pw@127.0.0.1:1"}}`,
	})
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)

	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs, "invalid supplied backup and panel fallback jobs must not be stored")
}

func TestFailoverJobToTargetRejectsInvalidBackupModelAndSnapshot(t *testing.T) {
	_, db, dir := newTestServer(t)
	job := createTestJob(t, db, dir, "failover-model-check", "test")
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	// Invalid backup model (including uppercase URL scheme) must be rejected before updating review_jobs.
	ok, err := db.FailoverJobToTarget(
		t.Context(), job.ID, "worker-1", "claude-code",
		"sonnet@HTTP://user:failoversecret@127.0.0.1:1", "", "",
	)
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.False(t, ok)
	assert.NotContains(t, err.Error(), "failoversecret")

	// Invalid snapshot fallback model must also be rejected before updating review_jobs.
	ok, err = db.FailoverJobToTarget(
		t.Context(), job.ID, "worker-1", "test", "", "",
		`{"fallbacks":[{"agent":"claude-code","model":"sonnet@HTTP://proxy.example:8080"}]}`,
	)
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.False(t, ok)

	// The running job must remain untouched.
	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusRunning, stored.Status)
	assert.Equal(t, "test", stored.Agent)
	assert.Empty(t, stored.Model)
}

func TestAutoDesignAndClassifyStorageRejectsInvalidModels(t *testing.T) {
	_, db, dir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(dir)
	require.NoError(t, err)

	// Rule-selected auto-design job must reject credential-bearing models before insert.
	id, err := db.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:     repo.ID,
		GitRef:     "deadbeef",
		Agent:      "claude-code",
		Model:      "sonnet@https://user:autodesignsecret@proxy.example",
		ReviewType: "design",
	})
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.Zero(t, id)
	assert.NotContains(t, err.Error(), "autodesignsecret")

	// Valid classify job transitions must reject credential-bearing models on both
	// invocation recording and design promotion without mutating the row.
	classifyID, err := db.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:     repo.ID,
		GitRef:     "deadbeef",
		JobType:    storage.JobTypeClassify,
		ReviewType: "design",
	})
	require.NoError(t, err)
	require.NotZero(t, classifyID)
	claimed, err := db.ClaimJob("worker-classify")
	require.NoError(t, err)
	require.Equal(t, classifyID, claimed.ID)

	err = db.MarkClassifyAgentInvoked(classifyID, "worker-classify", "claude-code", "sonnet@https://user:classifysecret@proxy.example", "claude")
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "classifysecret")

	err = db.PromoteClassifyToDesignReview(classifyID, "worker-classify", "claude-code", "sonnet@https://user:promotesecret@proxy.example")
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "promotesecret")

	stored, err := db.GetJobByID(classifyID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobTypeClassify, stored.JobType)
	assert.Equal(t, storage.JobStatusRunning, stored.Status)
	assert.Empty(t, stored.Model)
}

func TestStorageAndEnqueueRejectACPDefaultModelAndUnusedExperimentCredentials(t *testing.T) {
	t.Run("enqueue rejects ACP default model credentials", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		sha := repo.CommitFile("main.go", "package main\n", "init")
		fakeACP := writeFakeExecutable(t, "fake-acp")
		server.configWatcher.Config().ACP = config.ACPAgentConfigs{
			"custom": {
				Command: fakeACP,
				Model:   "sonnet@https://user:acpdefaultpw@proxy.example",
			},
		}

		payload, err := json.Marshal(daemonapi.EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   sha,
			Agent:    "acp.custom",
		})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(rec.Body.String(), "must not embed credentials")
		assert.NotContains(rec.Body.String(), "acpdefaultpw")

		jobs, err := listing.ListJobs(db, "", "", 0, 0)
		require.NoError(t, err)
		assert.Empty(jobs)
	})

	t.Run("storage rejects ACP default model inside PanelMemberConfigJSON", func(t *testing.T) {
		assert := assert.New(t)
		_, db, dir := newTestServer(t)
		repo, err := db.GetOrCreateRepo(dir)
		require.NoError(t, err)

		for _, snapshot := range []string{
			`{"acp":{"custom":{"Command":"acp-agent","Model":"sonnet@https://user:acpsnappw1@proxy.example"}}}`,
			`{"acp":{"custom":{"command":"acp-agent","model":"https://user:acpsnappw2@proxy.example"}}}`,
		} {
			_, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID:                repo.ID,
				GitRef:                "deadbeef",
				Agent:                 "acp.custom",
				Model:                 "safe-override",
				JobType:               storage.JobTypeSynthesis,
				PanelMemberConfigJSON: snapshot,
			})
			require.ErrorIs(t, err, config.ErrInvalidModelSpec)
			assert.NotContains(err.Error(), "acpsnappw")
		}

		jobs, err := listing.ListJobs(db, "", "", 0, 0)
		require.NoError(t, err)
		assert.Empty(jobs)
	})

	t.Run("enqueue and storage reject unused experiment option credentials before saving", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		sha := repo.CommitFile("main.go", "package main\n", "init")
		enabled := true
		zeroRatio := 0.0
		server.configWatcher.Config().Experiments = map[string]config.ExperimentDefinition{
			"unused-opt-v1": {
				Enabled:   &enabled,
				Ratio:     &zeroRatio,
				Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
				Config: map[string]any{
					"security_model": "sonnet@https://user:unusedexppw@proxy.example",
				},
			},
		}

		payload, err := json.Marshal(daemonapi.EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   sha,
			Branch:   "feature",
			Agent:    "test",
		})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/enqueue", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(rec.Body.String(), "must not embed credentials")
		assert.NotContains(rec.Body.String(), "unusedexppw")

		// Direct storage call must also reject and roll back before saving job or experiment rows.
		storedRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		_, err = db.EnqueueJob(storage.EnqueueOpts{
			RepoID: storedRepo.ID,
			GitRef: sha,
			Agent:  "test",
			Experiment: &storage.ExperimentAssignmentInput{
				ExperimentID:        "direct-unused-v1",
				DefinitionHash:      "def-hash",
				DefinitionJSON:      `{"ratio":0,"workflows":["review"],"config":{"design_model":"sonnet@https://user:directexppw@proxy.example"}}`,
				Arm:                 "default",
				SubjectHash:         "subj-hash",
				EffectiveConfigHash: "eff-hash",
				EffectiveConfigJSON: `{"Agent":"test"}`,
			},
		})
		require.ErrorIs(t, err, config.ErrInvalidModelSpec)
		assert.NotContains(err.Error(), "directexppw")

		_, err = db.EnqueueJob(storage.EnqueueOpts{
			RepoID: storedRepo.ID,
			GitRef: sha,
			Agent:  "test",
			Experiment: &storage.ExperimentAssignmentInput{
				ExperimentID:        "direct-eff-acp-v1",
				DefinitionHash:      "def-hash",
				DefinitionJSON:      `{"ratio":1,"workflows":["review"],"config":{}}`,
				Arm:                 "experiment",
				SubjectHash:         "subj-hash",
				EffectiveConfigHash: "eff-hash",
				EffectiveConfigJSON: `{"Agent":"acp.custom","Model":"safe","PanelMemberConfigJSON":"{\"acp\":{\"custom\":{\"Model\":\"sonnet@https://user:effacppw@proxy.example\"}}}"}`,
			},
		})
		require.ErrorIs(t, err, config.ErrInvalidModelSpec)
		assert.NotContains(err.Error(), "effacppw")

		jobs, err := listing.ListJobs(db, "", "", 0, 0)
		require.NoError(t, err)
		assert.Empty(jobs)
		var defCount, assignCount int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM experiment_definitions`).Scan(&defCount))
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM experiment_assignments`).Scan(&assignCount))
		assert.Zero(defCount)
		assert.Zero(assignCount)
	})
}

func TestRerunRejectsInvalidBackupBeforeDiscardingReview(t *testing.T) {
	server, db, _ := newTestServer(t)
	server.configWatcher.Config().ClaudeCodeCmd = writeFakeExecutable(t, "fake-claude")

	postRerun := func(t *testing.T, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/job/rerun", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("explicit agent rerun keeps existing review when backup model is invalid", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "invalid claude backup")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: dbRepo.ID, GitRef: sha, Agent: "test"})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"existing review","verdict":"pass","findings":[]}`))

		rec := postRerun(t, map[string]any{"job_id": job.ID, "agent": "test"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Existing review and completed job state must remain untouched.
		afterJob, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusDone, afterJob.Status)
		afterReview, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.Contains(t, afterReview.Output, "existing review")

		// Fixing the backup model lets the rerun proceed.
		repo.WriteFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet"
`)
		okRec := postRerun(t, map[string]any{"job_id": job.ID, "agent": "test"})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		require.NoError(t, db.CancelJob(job.ID))
	})

	t.Run("automatic sign-in recovery rerun rejects invalid backup before mutating job", func(t *testing.T) {
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "signin-old-agent"})
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_agent = "test"
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "preferred test with invalid claude backup")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: dbRepo.ID, GitRef: sha, Agent: "signin-old-agent"})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		signInErr := agent.SignInErrorText("signin-old-agent", "codex", "not logged in")
		require.True(t, agent.IsSignInFailure(signInErr))
		_, err = db.FailJob(job.ID, "", signInErr)
		require.NoError(t, err)

		// Rerun without explicit agent triggers automatic sign-in recovery
		// onto "test", which must validate the claude-code backup before
		// requeuing.
		rec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		afterJob, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusFailed, afterJob.Status)
		assert.Equal(t, "signin-old-agent", afterJob.Agent)

		// Fixing the backup model lets automatic sign-in recovery succeed.
		repo.WriteFile(".roborev.toml", `
review_agent = "test"
review_backup_agent = "claude-code"
review_backup_model = "sonnet"
`)
		okRec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		requeued, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, requeued.Status)
		assert.Equal(t, "test", requeued.Agent)
		require.NoError(t, db.CancelJob(job.ID))
	})

	t.Run("rerun backup check matches worker when job reasoning has a tier agent override", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		// With review_agent_high = "claude-code", resolving workflow config
		// at reasoning="high" makes claude-code the preferred agent and picks
		// review_model_high ("sonnet"), while the worker ignores job.Reasoning
		// and resolves backup model from review_backup_model ("sonnet@").
		repo.CommitFile(".roborev.toml", `
review_agent = "test"
review_agent_high = "claude-code"
review_model_high = "sonnet"
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "tier agent hides invalid backup if reasoning is passed")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:    dbRepo.ID,
			GitRef:    sha,
			Agent:     "test",
			Reasoning: "high",
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"keep me","verdict":"pass","findings":[]}`))

		rec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		afterJob, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusDone, afterJob.Status)
		afterReview, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.Contains(t, afterReview.Output, "keep me")

		// Opposite direction: invalid review_model_high with a valid worker
		// backup model must allow the rerun instead of refusing it.
		repo.WriteFile(".roborev.toml", `
review_agent = "test"
review_agent_high = "claude-code"
review_model_high = "sonnet@"
review_backup_agent = "claude-code"
review_backup_model = "sonnet"
`)
		okRec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		require.NoError(t, db.CancelJob(job.ID))
	})

	t.Run("analysis rerun validates configured backup before discarding completed review", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet@"
`, "invalid configured backup")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:       dbRepo.ID,
			GitRef:       sha,
			Agent:        "test",
			JobType:      storage.JobTypeTask,
			Prompt:       "analyze code",
			AnalysisType: "complexity",
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"keep analysis","verdict":"pass","findings":[]}`))

		rec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		afterJob, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusDone, afterJob.Status)
		afterReview, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.Contains(t, afterReview.Output, "keep analysis")

		// Fixing the configured backup allows the analysis rerun to succeed.
		repo.WriteFile(".roborev.toml", `
review_backup_agent = "claude-code"
review_backup_model = "sonnet"
`)
		okRec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		require.NoError(t, db.CancelJob(job.ID))
	})

	t.Run("ACP backup without model override rejects credentialed default model on rerun", func(t *testing.T) {
		fakeACP := writeFakeExecutable(t, "fake-acp-rerun")

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", fmt.Sprintf(`
review_backup_agent = "acp.custom"

[acp.custom]
command = %q
model = "sonnet@https://user:acprerunpw@proxy.example"
`, fakeACP), "credentialed ACP backup default")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: dbRepo.ID, GitRef: sha, Agent: "test"})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(job.ID, "prompt", `{"schema_version":4,"summary":"keep acp review","verdict":"pass","findings":[]}`))

		rec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "acprerunpw")

		afterReview, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.Contains(t, afterReview.Output, "keep acp review")

		// An explicit safe backup model override allows the rerun to proceed.
		repo.WriteFile(".roborev.toml", fmt.Sprintf(`
review_backup_agent = "acp.custom"
review_backup_model = "safe-model"

[acp.custom]
command = %q
model = "sonnet@https://user:acprerunpw@proxy.example"
`, fakeACP))
		okRec := postRerun(t, map[string]any{"job_id": job.ID})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		require.NoError(t, db.CancelJob(job.ID))
	})

	t.Run("classifier rerun validates classify backup rather than design backup", func(t *testing.T) {
		const schemaAgent = "rerun-classify-schema"
		agent.RegisterForTest(t, &jobtest.FakeSchemaAgent{NameValue: schemaAgent})

		repo := testutil.NewGitRepo(t)
		// Unrelated invalid design_backup_model must not block classifier rerun,
		// while an invalid classify_backup_model must be rejected.
		repo.CommitFile(".roborev.toml", `
design_backup_agent = "claude-code"
design_backup_model = "sonnet@"
classify_backup_agent = "claude-code"
classify_backup_model = "sonnet@"
`, "invalid classify and design backups")
		sha := repo.CommitFile("main.go", "package main\n", "init")

		dbRepo, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		classifyID, err := db.EnqueueAutoDesignJob(storage.EnqueueOpts{
			RepoID:     dbRepo.ID,
			GitRef:     sha,
			Agent:      schemaAgent,
			JobType:    storage.JobTypeClassify,
			ReviewType: "design",
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, classifyID, claimed.ID)
		_, err = db.FailJob(classifyID, "", "failed")
		require.NoError(t, err)

		// Default rerun (no explicit agent) and explicit-agent rerun must both
		// reject an invalid classify_backup_model.
		badDefault := postRerun(t, map[string]any{"job_id": classifyID})
		require.Equal(t, http.StatusBadRequest, badDefault.Code, badDefault.Body.String())
		badExplicit := postRerun(t, map[string]any{"job_id": classifyID, "agent": schemaAgent})
		require.Equal(t, http.StatusBadRequest, badExplicit.Code, badExplicit.Body.String())

		// Fixing classify_backup_model while leaving design_backup_model invalid
		// must allow the classifier rerun.
		repo.WriteFile(".roborev.toml", `
design_backup_agent = "claude-code"
design_backup_model = "sonnet@"
classify_backup_agent = "claude-code"
classify_backup_model = "sonnet"
`)
		okRec := postRerun(t, map[string]any{"job_id": classifyID})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		require.NoError(t, db.CancelJob(classifyID))
	})
}
