//go:build integration

package daemon

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// TestWebRepositoryAddCommitQueuesReview adds a checkout from Settings,
// commits in it through the installed hook, and sees a review queued.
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
	_, err = addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), "file.txt"), []byte("example\n"), 0o644))
	repo.Run("add", "file.txt")
	repo.Run("commit", "-m", "example commit")

	// The hook runs the built roborev binary as a subprocess, which synctest
	// can't observe.
	var job storage.ReviewJob
	if !assert.Eventually(t, func() bool {
		jobs, err := server.db.ListJobs("", "", 0, 0)
		if err != nil || len(jobs) != 1 {
			return false
		}
		job = jobs[0]
		return true
	}, 30*time.Second, 50*time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(dataDir, "post-commit.log"))
		t.Fatalf("hook log: %s (read error: %v)", data, err)
	}
	assert.Equal(t, storage.JobSourcePostCommit, job.Source)

}
