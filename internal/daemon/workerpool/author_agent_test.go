package workerpool

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/testutil"
)

func enqueueAuthoredJob(t *testing.T, tc *workerTestContext, reviewer, backup string, authors ...string) *storage.ReviewJob {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	_, err = tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: reviewer,
		BackupAgent: backup, BackupModel: "backup-model", AuthorAgents: authors,
	})
	require.NoError(t, err)
	job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

func TestAuthorAgentReviewsAfterQuotaAndJobSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name, wantReason string
		fail             func(*workerTestContext, *storage.ReviewJob)
	}{
		{
			name: "quota error", wantReason: "codex: resource exhausted: reset after 1h",
			fail: func(c *workerTestContext, job *storage.ReviewJob) {
				c.Pool.FailOrRetryAgentContext(t.Context(), jobtest.TestWorkerID, job, "codex", "resource exhausted: reset after 1h")
			},
		},
		{
			name: "active cooldown", wantReason: "codex: agent codex quota cooldown active",
			fail: func(c *workerTestContext, job *storage.ReviewJob) {
				c.Pool.cooldownAgent("codex", time.Now().Add(time.Hour))
				c.Pool.ProcessJob(jobtest.TestWorkerID, job)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
			c := newWorkerTestContext(t, 1)
			job := enqueueAuthoredJob(t, c, "codex", "claude-code", "claude-code")

			tc.fail(c, job)

			queued := c.assertJobStatus(t, job.ID, storage.JobStatusQueued)
			assert := assert.New(t)
			assert.Equal("claude-code", queued.Agent)
			assert.Equal("backup-model", queued.Model)
			assert.True(queued.IsSelfReview())
			assert.Equal(tc.wantReason, queued.SelfReviewReason)

			claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
			done := c.assertJobStatus(t, job.ID, storage.JobStatusDone)
			assert.Equal("claude-code", done.Agent)
			assert.Equal(tc.wantReason, done.SelfReviewReason)
		})
	}
}

func TestFailoverToAnotherAgentIsNotASelfReview(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	job := enqueueAuthoredJob(t, c, "codex", "test", "claude-code")

	require.True(t, c.Pool.TryFailoverLocked(jobtest.TestWorkerID, job, "codex", "quota"))

	queued := c.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", queued.Agent)
	assert.False(t, queued.IsSelfReview())
	assert.Empty(t, queued.SelfReviewReason)
}

func TestBudgetRoutingSkipsAuthorAgent(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		authors    []string
	}{
		{name: "cheapest agent wrote it", authors: []string{"gemini"}, want: "codex"},
		{name: "unknown author", want: "gemini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobtest.ReplaceAgent(t, &jobtest.BudgetRecordingAgent{NameValue: "codex"})
			jobtest.ReplaceAgent(t, &jobtest.BudgetRecordingAgent{NameValue: "gemini"})
			c := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.Budget = config.BudgetConfig{
				Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100,
				AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
			}
			c.reconfigurePool(cfg)
			c.Pool.BudgetRouter = NewBudgetRouter(func(time.Time) (jobcost.CostAggregate, error) {
				return jobcost.CostAggregate{TotalUSD: 5, JobsTotal: 1, JobsWithCost: 1}, nil
			}, c.Pool.isAgentCoolingDown)
			job := enqueueAuthoredJob(t, c, "codex", "", tc.authors...)

			selected, proceed := c.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)

			require.True(t, proceed)
			require.NotNil(t, selected)
			assert.Equal(t, tc.want, selected.Name())
		})
	}
}
