package listing

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListJobsFindingCounts(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/finding-counts")
	commit := storagetest.CreateCommit(t, db, repo.ID, "finding-counts-sha")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	require.NotNil(t, storagetest.ClaimJob(t, db, "finding-counts-worker"))
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))
	structured := `{"schema_version":2,"summary":"review","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":"f","location":null},{"severity":"medium","problem":"p","fix":"f","location":null}]}`
	_, err := db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ? WHERE job_id = ?", structured, job.ID)
	require.NoError(t, err)
	require.NoError(t, storage.SetJobContent(t.Context(), db, job.ID, storage.JobContentDiff, "large legacy diff payload"))

	defaultJobs, err := ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, defaultJobs, 1)
	assert.Nil(t, defaultJobs[0].FindingCounts)
	assert.Nil(t, defaultJobs[0].DiffContent)

	jobs, err := ListJobs(db, "", "", 0, 0, storage.WithFindingCounts())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, &storage.FindingCounts{High: 1, Medium: 1}, jobs[0].FindingCounts)
	assert.Nil(t, jobs[0].DiffContent)

	defaultReview, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Nil(t, defaultReview.Job.DiffContent)
	countedReview, err := db.GetReviewByJobIDWithFindingCounts(job.ID)
	require.NoError(t, err)
	assert.Nil(t, countedReview.Job.DiffContent)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = NULL, output = ? WHERE job_id = ?", "- High — old finding", job.ID)
	require.NoError(t, err)
	jobs, err = ListJobs(db, "", "", 0, 0, storage.WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ?, output = ? WHERE job_id = ?", "", "- High — empty structured output", job.ID)
	require.NoError(t, err)
	jobs, err = ListJobs(db, "", "", 0, 0, storage.WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ? WHERE job_id = ?", "{", job.ID)
	require.NoError(t, err)
	jobs, err = ListJobs(db, "", "", 0, 0, storage.WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	var structuredOutput sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT structured_output FROM reviews WHERE job_id = ?", job.ID).Scan(&structuredOutput))
	assert.True(t, structuredOutput.Valid)

	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET job_type = '', commit_id = NULL, git_ref = '' WHERE id = ?", job.ID)
	require.NoError(t, err)
	require.NoError(t, storage.SetJobContent(t.Context(), db, job.ID, storage.JobContentDiff, "diff --git a/file.go b/file.go"))
	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = NULL, output = ?, verdict_bool = NULL WHERE job_id = ?", "- Medium — legacy diff-only finding", job.ID)
	require.NoError(t, err)
	jobs, err = ListJobs(db, "", "", 0, 0, storage.WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)
	require.NotNil(t, jobs[0].DiffContent)
	assert.Equal(t, "diff --git a/file.go b/file.go", *jobs[0].DiffContent)
	_, err = db.GetReviewByJobIDWithFindingCounts(job.ID)
	require.ErrorContains(t, err, "requires JSON migration")
}

func TestListJobsFindingCountsOmitsTypedDiffContent(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/finding-counts-typed-diff")
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:      repo.ID,
		GitRef:      "dirty",
		Agent:       "codex",
		DiffContent: "large typed diff payload",
		JobType:     storage.JobTypeDirty,
	})
	require.NoError(t, err)

	jobs, err := ListJobs(db, "", "", 0, 0, storage.WithoutPrompt(), storage.WithFindingCounts())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, job.ID, jobs[0].ID)
	assert.Nil(t, jobs[0].DiffContent)
}
