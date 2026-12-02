//go:build integration

package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// TestWebRepositoryAddCommitQueuesReview adds a checkout from Settings,
// commits in it through the installed hook, and sees the review done.
func TestWebRepositoryAddCommitQueuesReview(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "1")
	binary := filepath.Join(t.TempDir(), "roborev")
	if os.PathSeparator == '\\' {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/roborev")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	server, ctx := repositoriesTestServer(t)
	server.configWatcher.Config().ReviewAgent = "test"
	server.hookBinary = func() (string, error) { return binary, nil }
	httpServer := httptest.NewServer(server.httpServer.Handler)
	defer httpServer.Close()
	require.NoError(t, WriteRuntime(authEndpoint(t, httpServer.URL), nil, "test", nil))
	defer RemoveRuntime()

	repo := testutil.NewGitRepo(t)
	out, err := addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	row, ok := listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(t, row.Paused)
	ignore, err := os.ReadFile(filepath.Join(repo.Path(), ".gitignore"))
	require.NoError(t, err)
	assert.Contains(t, string(ignore), ".roborev")

	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), "file.txt"), []byte("example\n"), 0o644))
	repo.Run("add", "file.txt")
	repo.Run("commit", "-m", "example commit")

	// The hook runs the built roborev binary as a subprocess, which synctest
	// can't observe.
	var job storage.ReviewJob
	require.Eventually(t, func() bool {
		jobs, err := server.db.ListJobs("", "", 0, 0)
		if err != nil || len(jobs) != 1 {
			return false
		}
		job = jobs[0]
		return true
	}, 30*time.Second, 50*time.Millisecond)
	assert.Equal(t, storage.JobSourcePostCommit, job.Source)

	claimed, err := server.db.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	server.workerPool.processJob(testWorkerID, claimed)
	stored, err := server.db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, storage.JobStatusDone, stored.Status, stored.Error)

	response := serveHuma(t, server, http.MethodGet, "/api/review?job_id="+strconv.FormatInt(job.ID, 10), nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var review storage.Review
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &review))
	assert.Equal(t, job.ID, review.JobID)
	assert.NotEmpty(t, review.Output)
	out, err = server.humaGetWebRepositories(ctx, nil)
	require.NoError(t, err)
	row, _ = listedWebRepository(out, repo.Path())
	assert.Equal(t, 1, row.Reviews)
}
