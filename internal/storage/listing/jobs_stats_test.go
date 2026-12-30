package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestJobStatsQueryReadsMetadataIndexes(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	t.Run("fresh", func(t *testing.T) {
		// Counting the queue must not read past each historical job/review's
		// prompt to reach its panel role, source, or closed state.
		for _, tc := range []struct {
			name   string
			status string
			opts   []storage.ListJobsOption
		}{
			{name: "all", opts: []storage.ListJobsOption{storage.WithExcludePanelRole(storage.PanelRoleMember)}},
			{name: "browser", opts: []storage.ListJobsOption{storage.WithExcludePanelRole(storage.PanelRoleMember), storage.WithHideClassifyJobs()}},
			{name: "open", opts: []storage.ListJobsOption{storage.WithExcludePanelRole(storage.PanelRoleMember), storage.WithHideClassifyJobs(), storage.WithClosed(false)}},
			{name: "status", status: "done", opts: []storage.ListJobsOption{storage.WithExcludePanelRole(storage.PanelRoleMember), storage.WithHideClassifyJobs()}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query, args := jobStatsQuery(tc.status, "", tc.opts...)
				plan := storagetest.QueryPlan(t, db, query, args...)
				assert.Contains(t, plan, "j USING COVERING INDEX idx_review_jobs_queue_stats", "queue counts must skip job payloads")
				assert.NotContains(t, plan, "rv")
				assert.NotContains(t, plan, "r USING")
				if tc.status != "" {
					assert.Contains(t, plan, "SEARCH j USING COVERING INDEX idx_review_jobs_queue_stats (status=?)")
					// Closed counts must also avoid fetching review_closed from job rows.
					query, args = jobStatsQuery(tc.status, "", append(tc.opts, storage.WithClosed(true))...)
					plan = storagetest.QueryPlan(t, db, query, args...)
					assert.Contains(t, plan, "j USING COVERING INDEX idx_review_jobs_queue_stats", "closed counts must skip job payloads")
					assert.NotContains(t, plan, "rv")
					assert.NotContains(t, plan, "r USING")
				}
			})
		}
	})
}

func TestJobStatsTotalAndRepos(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	var firstRepoPath string
	for i, path := range []string{"/repos/a", "/repos/b"} {
		repo, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)
		if i == 0 {
			firstRepoPath = repo.RootPath
		}
		for _, status := range []storage.JobStatus{storage.JobStatusDone, storage.JobStatusApplied, storage.JobStatusRebased} {
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: string(status), Agent: "test", JobType: storage.JobTypeFix})
			require.NoError(t, err)
			_, err = db.ClaimJob("worker")
			require.NoError(t, err)
			require.NoError(t, db.CompleteFixJob(job.ID, "test", "fix output", "patch"))
			switch status {
			case storage.JobStatusApplied:
				require.NoError(t, db.MarkJobApplied(job.ID))
			case storage.JobStatusRebased:
				require.NoError(t, db.MarkJobRebased(job.ID))
			}
			require.NoError(t, db.MarkReviewClosedByJobID(job.ID, path == "/repos/b"))
		}
	}
	for _, tc := range []struct {
		repo, status string
		opts         []storage.ListJobsOption
		total, repos int
	}{
		{total: 6, repos: 2},
		{repo: firstRepoPath, total: 3, repos: 1},
		{status: "applied", total: 2, repos: 2},
		{opts: []storage.ListJobsOption{storage.WithClosed(false)}, total: 3, repos: 1},
	} {
		stats, err := CountJobStats(db, tc.status, tc.repo, append(tc.opts, storage.WithJobTotals())...)
		require.NoError(t, err)
		require.NotNil(t, stats.Total)
		require.NotNil(t, stats.RepoCount)
		assert.Equal(t, tc.total, *stats.Total)
		assert.Equal(t, tc.repos, *stats.RepoCount)
	}
	stats, err := CountJobStats(db, "", "")
	require.NoError(t, err)
	assert.Nil(t, stats.Total)
}
