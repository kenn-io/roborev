package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListJobsOpenFailedReviews(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	var openFailedID int64
	for _, tc := range []struct {
		name    string
		closed  int
		verdict any
		summary string
	}{
		{"open failed", 0, 0, "[P2] Fix the unsafe query."},
		{"open passing", 0, 1, "No issues found."},
		{"closed failed", 1, 0, "[P2] Fix the unsafe query."},
		{"unknown verdict", 0, nil, ""},
	} {
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: tc.name, Branch: "main", Agent: "test"})
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO reviews (job_id, agent, output, closed, verdict_bool, structured_output)
			VALUES (?, 'test', '', ?, ?, ?)`, job.ID, tc.closed, tc.verdict, string(testutil.ReviewFixtureJSON(tc.summary)))
		require.NoError(t, err)
		if tc.name == "open failed" {
			openFailedID = job.ID
		}
	}
	jobs, err := ListJobs(db, "done", repo.RootPath, 0, 0, storage.WithOpenFailedReviews())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, openFailedID, jobs[0].ID)
	assert.Equal(t, new("F"), jobs[0].Verdict)
}

func TestListJobsOpenFailedReviewsQueryPlan(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	query, args, _, err := listJobsQuery("done", t.TempDir(), 0, 0, storage.CollectListJobsOptions(
		storage.WithoutPrompt(), storage.WithOpenFailedReviews(),
		storage.WithBranchOrEmpty("main"), storage.WithExcludePanelRole(storage.PanelRoleMember),
	))
	require.NoError(t, err)
	plan := storagetest.QueryPlan(t, db, query, args...)
	assert.Contains(t, plan, "j USING INTEGER PRIMARY KEY")
}
