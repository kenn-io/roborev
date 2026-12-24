package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// workerTestContext encapsulates the common setup for worker pool tests.
type workerTestContext struct {
	DB          *storage.DB
	TmpDir      string
	GitRepo     *testutil.TestRepo
	Repo        *storage.Repo
	Pool        *workerpool.WorkerPool
	Broadcaster events.Broadcaster
}

func newWorkerTestContext(t *testing.T, workers int) *workerTestContext {
	t.Helper()
	db, tmpDir := testutil.OpenTestDBWithDir(t)
	gitRepo := testutil.InitTestGitRepo(t, tmpDir)

	cfg := config.DefaultConfig()
	if workers > 0 {
		cfg.MaxWorkers = workers
	}

	repo, err := db.GetOrCreateRepo(tmpDir)
	require.NoError(t, err, "GetOrCreateRepo failed")

	b := events.NewBroadcaster()
	pool := workerpool.NewWorkerPool(db, daemontest.NewStaticConfig(cfg), cfg.MaxWorkers, b, nil, nil)
	pool.RetryBackoff = 0 // keep retry-driven tests fast
	pool.TokenUsageIndexRetryWindow = 20 * time.Millisecond
	pool.TokenUsageIndexRetryInterval = time.Millisecond

	return &workerTestContext{
		DB:          db,
		TmpDir:      tmpDir,
		GitRepo:     gitRepo,
		Repo:        repo,
		Pool:        pool,
		Broadcaster: b,
	}
}

// createJobWithAgent enqueues a job for the given SHA and agent and returns it.
func (c *workerTestContext) createJobWithAgent(t *testing.T, sha, agent string) *storage.ReviewJob {
	t.Helper()
	commit, err := c.DB.GetOrCreateCommit(c.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err, "GetOrCreateCommit failed")
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: agent})
	require.NoError(t, err, "EnqueueJob failed")
	return job
}

// createAndClaimJobWithAgent enqueues and claims a job with a specific agent.
func (c *workerTestContext) createAndClaimJobWithAgent(t *testing.T, sha, workerID, agent string) *storage.ReviewJob {
	t.Helper()
	job := c.createJobWithAgent(t, sha, agent)
	claimed, err := c.DB.ClaimJob(workerID)
	require.NoError(t, err, "ClaimJob failed")
	require.Equal(t, job.ID, claimed.ID)
	return claimed
}

// createJob enqueues a job for the given SHA and returns it.
func (c *workerTestContext) createJob(t *testing.T, sha string) *storage.ReviewJob {
	t.Helper()
	return c.createJobWithAgent(t, sha, "test")
}

// assertJobStatus fetches the job by ID and asserts its status matches want.
// Returns the fetched job for further assertions on other fields.
func (c *workerTestContext) assertJobStatus(t *testing.T, jobID int64, want storage.JobStatus) *storage.ReviewJob {
	t.Helper()
	job, err := c.DB.GetJobByID(jobID)
	require.NoError(t, err, "GetJobByID(%d)", jobID)
	require.Equal(t, want, job.Status, "job %d status", jobID)
	return job
}

// reconfigurePool replaces the pool with a new one using the given config
// and 1 worker, preserving the existing DB and broadcaster.
func (c *workerTestContext) reconfigurePool(cfg *config.Config) {
	c.Pool = workerpool.NewWorkerPool(c.DB, daemontest.NewStaticConfig(cfg), 1, c.Broadcaster, nil, nil)
	c.Pool.RetryBackoff = 0
}
