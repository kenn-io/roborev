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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleBatchJobs(t *testing.T) {
	server, db, _ := newTestServer(t)

	repo, err := db.GetOrCreateRepo("/tmp/repo", "")
	require.NoError(t, err, "GetOrCreateRepo failed")

	// Job 1: with review
	job1, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "abc123", Agent: "test"})
	require.NoError(t, err)
	jobtest.SetJobStatus(t, db, job1.ID, storage.JobStatusRunning)
	require.NoError(t, testutil.CompleteReviewFixture(db, job1.ID, "test", "p1", "o1"))

	// Job 2: no review
	job2, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "def456", Agent: "test"})
	require.NoError(t, err)

	nonExistentJobID := int64(9999)

	t.Run("fetches jobs with and without reviews", func(t *testing.T) {
		reqBody := map[string][]int64{"job_ids": {job1.ID, job2.ID, nonExistentJobID}}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/jobs/batch", reqBody))

		testutil.AssertStatusCode(t, w, http.StatusOK)

		var resp struct {
			Results map[int64]storage.JobWithReview `json:"results"`
		}
		testutil.DecodeJSON(t, w, &resp)

		require.Len(t, resp.Results, 2, "Expected 2 results, got %d", len(resp.Results))

		// Check job 1 (with review)
		res1, ok := resp.Results[job1.ID]
		assert.True(t, ok, "Result for job %d not found", job1.ID)
		require.NotNil(t, res1.Review)
		assert.Equal(t, "o1", res1.Review.StructuredOutput["summary"])

		// Check job 2 (no review)
		res2, ok := resp.Results[job2.ID]
		assert.True(t, ok, "Result for job %d not found", job2.ID)
		assert.Nil(t, res2.Review)
	})

	t.Run("digest survives batch serialization", func(t *testing.T) {
		row, err := db.GetReviewByJobID(job1.ID)
		require.NoError(t, err)
		want, err := storage.StructuredOutputDigest(row.StructuredOutput)
		require.NoError(t, err)
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/jobs/batch", map[string][]int64{"job_ids": {job1.ID}}))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Results map[int64]storage.JobWithReview `json:"results"`
		}
		testutil.DecodeJSON(t, w, &resp)
		require.NotNil(t, resp.Results[job1.ID].Review)
		got, err := storage.StructuredOutputDigest(resp.Results[job1.ID].Review.StructuredOutput)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("empty job_ids fails", func(t *testing.T) {
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/jobs/batch", map[string][]int64{"job_ids": {}}))
		testutil.AssertStatusCode(t, w, http.StatusBadRequest)
	})

	t.Run("missing job_ids fails", func(t *testing.T) {
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/jobs/batch", map[string]string{}))
		testutil.AssertStatusCode(t, w, http.StatusBadRequest)
	})

	t.Run("batch size limit enforced", func(t *testing.T) {
		ids := make([]int64, 101)
		for i := range ids {
			ids[i] = int64(i)
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/jobs/batch", map[string][]int64{"job_ids": ids}))
		testutil.AssertStatusCode(t, w, http.StatusBadRequest)
		assert.Contains(t, w.Body.String(), "too many job IDs")
	})
}

func TestHandleRemap(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	// Set up a git repo so the remap route can resolve paths.
	repoDir := filepath.Join(tmpDir, "remap-repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}

	// Resolve symlinks to get the canonical path
	// (macOS /var -> /private/var symlink)
	resolvedDir, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		resolvedDir = repoDir
	}

	repo, err := db.GetOrCreateRepo(resolvedDir)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "oldsha111", "Test", "old commit", time.Now())
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "oldsha111",
		Agent:    "test",
		PatchID:  "patchXYZ",
	})
	require.NoError(t, err)

	t.Run("remap updates job", func(t *testing.T) {
		reqData := daemonapi.RemapRequest{
			RepoPath: repoDir,
			Mappings: []daemonapi.RemapMapping{
				{
					OldSHA:    "oldsha111",
					NewSHA:    "newsha222",
					PatchID:   "patchXYZ",
					Author:    "Test",
					Subject:   "new commit",
					Timestamp: time.Now().Format(time.RFC3339),
				},
			},
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusOK, w.Code, "expected 200, got %d: %s", w.Code, w.Body.String())

		var result struct {
			Remapped int `json:"remapped"`
		}
		testutil.DecodeJSON(t, w, &result)
		assert.Equal(t, 1, result.Remapped)
	})

	t.Run("remap with non-git path returns 400", func(t *testing.T) {
		reqData := daemonapi.RemapRequest{
			RepoPath: "/nonexistent/repo",
			Mappings: []daemonapi.RemapMapping{
				{OldSHA: "a", NewSHA: "b", PatchID: "c", Author: "x", Subject: "y", Timestamp: time.Now().Format(time.RFC3339)},
			},
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusBadRequest, w.Code, "expected 400, got %d: %s", w.Code, w.Body.String())
	})

	t.Run("remap with unregistered repo returns 404", func(t *testing.T) {
		// Create a valid git repo that is NOT registered in the DB
		unregistered := filepath.Join(tmpDir, "unregistered-repo")
		require.NoError(t, os.MkdirAll(unregistered, 0o755))
		cmd := exec.CommandContext(t.Context(), "git", "init")
		cmd.Dir = unregistered
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)

		reqData := daemonapi.RemapRequest{
			RepoPath: unregistered,
			Mappings: []daemonapi.RemapMapping{
				{OldSHA: "a", NewSHA: "b", PatchID: "c", Author: "x", Subject: "y", Timestamp: time.Now().Format(time.RFC3339)},
			},
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusNotFound, w.Code, "expected 404, got %d: %s", w.Code, w.Body.String())
	})

	t.Run("remap with invalid timestamp returns 400", func(t *testing.T) {
		reqData := daemonapi.RemapRequest{
			RepoPath: repoDir,
			Mappings: []daemonapi.RemapMapping{
				{
					OldSHA:    "oldsha111",
					NewSHA:    "newsha333",
					PatchID:   "patchXYZ",
					Author:    "Test",
					Subject:   "bad ts",
					Timestamp: "not-a-timestamp",
				},
			},
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusBadRequest, w.Code, "expected 400, got %d: %s", w.Code, w.Body.String())
	})

	t.Run("remap with empty repo_path returns 400", func(t *testing.T) {
		reqData := daemonapi.RemapRequest{
			RepoPath: "",
			Mappings: []daemonapi.RemapMapping{
				{
					OldSHA:    "a",
					NewSHA:    "b",
					PatchID:   "c",
					Author:    "x",
					Subject:   "y",
					Timestamp: time.Now().Format(time.RFC3339),
				},
			},
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusBadRequest, w.Code, "expected 400, got %d: %s", w.Code, w.Body.String())
	})

	t.Run("remap rejects too many mappings", func(t *testing.T) {
		mappings := make([]daemonapi.RemapMapping, 1001)
		for i := range mappings {
			mappings[i] = daemonapi.RemapMapping{
				OldSHA: "a", NewSHA: "b", PatchID: "c",
				Author: "x", Subject: "y",
				Timestamp: time.Now().Format(time.RFC3339),
			}
		}
		reqData := daemonapi.RemapRequest{
			RepoPath: repoDir,
			Mappings: mappings,
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", reqData))

		require.Equal(t, http.StatusBadRequest, w.Code, "expected 400, got %d: %s", w.Code, w.Body.String())
	})

	t.Run("remap rejects oversized body", func(t *testing.T) {
		// Build a payload larger than 1MB.
		// JSON-encode repoDir so Windows backslashes are escaped.
		escapedDir, _ := json.Marshal(repoDir)
		body := []byte(`{"repo_path":` + string(escapedDir) + `,"mappings":[`)
		entry := []byte(`{"old_sha":"a","new_sha":"b","patch_id":"c","author":"x","subject":"y","timestamp":"2026-01-01T00:00:00Z"},`)
		for len(body) < 1<<20+1 {
			body = append(body, entry...)
		}
		body = append(body[:len(body)-1], []byte(`]}`)...)

		req := httptest.NewRequestWithContext(t.Context(),
			http.MethodPost, "/api/remap",
			bytes.NewReader(body),
		)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, req)

		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "expected 413, got %d: %s", w.Code, w.Body.String())
	})
}

func TestHandleGetReviewJobIDParsing(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	repoPath := filepath.Join(tmpDir, "repo-review-parse")
	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err, "GetOrCreateRepo")
	commit, err := db.GetOrCreateCommit(
		repo.ID, "abc123", "msg", "Author", time.Now(),
	)
	require.NoError(t, err, "GetOrCreateCommit")
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "abc123",
		Branch:   "main",
		Agent:    "test",
	})
	require.NoError(t, err, "EnqueueJob")
	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err, "ClaimJob")
	require.False(t, claimed == nil || claimed.ID != job.ID, "ClaimJob: expected job %d", job.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "review output"))

	tests := []struct {
		name       string
		query      string
		wantStatus int
	}{
		{
			"valid job_id",
			fmt.Sprintf("job_id=%d", job.ID),
			http.StatusOK,
		},
		{
			"missing params",
			"",
			http.StatusBadRequest,
		},
		{
			"non-numeric job_id",
			"job_id=abc",
			http.StatusUnprocessableEntity,
		},
		{
			"partial numeric job_id",
			"job_id=10abc",
			http.StatusUnprocessableEntity,
		},
		{
			"not found job_id",
			"job_id=999999",
			http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := "/api/review"
			if tt.query != "" {
				url += "?" + tt.query
			}
			w := serveHuma(t, server, http.MethodGet, url, nil)

			assert.Equal(t, tt.wantStatus, w.Code, "expected status %d, got %d: %s", tt.wantStatus, w.Code, w.Body.String())
		})
	}
}

func assertHandlerStatus(
	t *testing.T, w *httptest.ResponseRecorder, want int,
) {
	t.Helper()
	require.Equalf(t, want, w.Code,
		"unexpected handler status, body: %s", w.Body.String(),
	)
}
