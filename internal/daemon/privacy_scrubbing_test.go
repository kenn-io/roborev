package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/joblog"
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

func TestRerunRejectsInvalidResolvedModelWithoutDiscardingReview(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("main.go", "package main\n", "init")
	dbRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(dbRepo.ID, sha, "Test", "init", time.Now())
	require.NoError(t, err)

	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:         dbRepo.ID,
		CommitID:       commit.ID,
		GitRef:         sha,
		Agent:          "claude-code",
		RequestedModel: "sonnet@",
	})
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
}
