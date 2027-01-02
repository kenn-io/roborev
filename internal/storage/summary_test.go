package storage

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Older releases stored verdict_bool for free-form jobs even for empty outputs. Listings
// rely on non-NULL verdict_bool implying a non-empty output, so the startup
// backfill pass must clear those legacy rows.
func TestBackfillVerdictBoolSkipsFreeFormJobs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/backfill-freeform-repo")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, GitRef: "prompt", Agent: "test",
		Prompt: "summarize the module", JobType: JobTypeTask,
	})
	require.NoError(t, err)
	claimJob(t, db, "w1")
	require.NoError(t, completeReviewFixture(db, job.ID, "test", "prompt", "The code has issues."))
	// An older release parsed a verdict out of this prose.
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = 0 WHERE job_id = ?`, job.ID)
	require.NoError(t, err)

	count, err := db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 1, count, "the legacy task verdict is cleared")

	var verdict sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID).Scan(&verdict))
	assert.False(t, verdict.Valid, "task output must not be re-parsed into a verdict")

	count, err = db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 0, count, "a second run is a no-op")
}

func TestBackfillVerdictBoolClearsEmptyOutputVerdicts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/backfill-clear-repo")
	commit := createCommit(t, db, repo.ID, "clear123")
	job := enqueueJob(t, db, repo.ID, commit.ID, "clear123")
	claimJob(t, db, "w1")
	require.NoError(t, completeReviewFixture(db, job.ID, "codex", "p", "No issues found."))

	// Simulate a legacy empty-output row that still carries a verdict.
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET output = '', structured_output = NULL, verdict_bool = 0 WHERE job_id = ?`, job.ID)
	require.NoError(t, err)

	count, err := db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	var vb sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID).Scan(&vb))
	assert.False(t, vb.Valid, "empty-output rows must not keep a verdict")

	count, err = db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 0, count, "normalization is idempotent")
}
