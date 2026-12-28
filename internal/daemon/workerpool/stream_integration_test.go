//go:build integration

package workerpool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func setupBroadcaster(t *testing.T) (events.Broadcaster, <-chan daemonapi.Event) {
	t.Helper()
	broadcaster := events.NewBroadcaster()
	_, eventCh := broadcaster.Subscribe("")
	return broadcaster, eventCh
}

func setupRepoAndJob(t *testing.T, db *storage.DB, tmpDir string) *storage.ReviewJob {
	t.Helper()
	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)
	sha := testutil.GetHeadSHA(t, repoDir)

	repo, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err, "GetOrCreateRepo failed")
	commit, err := db.GetOrCreateCommit(repo.ID, sha, testutil.GitUserName, "test commit", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:         repo.ID,
		CommitID:       commit.ID,
		GitRef:         sha,
		Agent:          "test",
		Prompt:         "prebuilt review prompt",
		PromptPrebuilt: true,
		JobType:        storage.JobTypeReview,
	})
	require.NoError(t, err)
	return job
}

func TestBroadcasterIntegrationWithWorker(t *testing.T) {
	db, tmpDir := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()

	broadcaster, eventCh := setupBroadcaster(t)
	job := setupRepoAndJob(t, db, tmpDir)

	pool := NewWorkerPool(db, daemontest.NewStaticConfig(cfg), 1, broadcaster, nil, nil)
	claimed, err := db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	pool.ProcessJob(jobtest.TestWorkerID, claimed)

	finalJob, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, storage.JobStatusDone, finalJob.Status)

	// ProcessJob has returned, so all completion events have been published.
	var completed daemonapi.Event
	for len(eventCh) > 0 {
		event := <-eventCh
		if event.Type == "review.completed" {
			completed = event
		}
	}
	require.Equal(t, "review.completed", completed.Type)
	assert.Equal(t, job.ID, completed.JobID)
	assert.Equal(t, "test", completed.Agent)
	assert.NotEmpty(t, completed.Verdict)
}
