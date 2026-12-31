package pgsync

import (
	"encoding/json"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestReviewFileCoveragePartialAndSync(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	_, _, job := storagetest.CreateJobChain(t, db, "/tmp/coverage-sync", "sync-sha")
	storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusRunning)
	reviewed := 4
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("PASS"),
		Output:           "PASS",
		FileCoverage:     &storage.ReviewFileCoverage{Reviewed: &reviewed},
	}))
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Nil(t, review.FileCoverage.Excluded)
	partialJSON, err := json.Marshal(review)
	require.NoError(t, err)
	assert.Contains(t, string(partialJSON), `"reviewed":4`)
	assert.NotContains(t, string(partialJSON), `"excluded"`)

	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	future := time.Now().Add(time.Hour)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = ?, updated_at = ? WHERE id = ?`,
		future.Format(time.RFC3339), future.Format(time.RFC3339), job.ID)
	require.NoError(t, err)
	pushed, err := GetReviewsToSync(db, machineID, 10)
	require.NoError(t, err)
	require.Len(t, pushed, 1)
	assert.NotNil(t, pushed[0].ReviewedFileCount)
	assert.Equal(t, 4, *pushed[0].ReviewedFileCount)
	assert.Nil(t, pushed[0].ExcludedFileCount)
	require.NoError(t, MarkReviewsSynced(db, pushed))

	require.NotNil(t, job.UUID)
	require.NotNil(t, review.UUID)
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, db, job.ID),
		StructuredOutput:   testutil.ReviewFixtureJSON("PASS"),
		UUID:               *review.UUID,
		JobUUID:            *job.UUID,
		Agent:              "remote",
		Output:             "PASS",
		CreatedAt:          future,
		UpdatedAt:          future,
		UpdatedByMachineID: uuid.New(),
	}))
	stored, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.FileCoverage)
	assert.Equal(t, 4, *stored.FileCoverage.Reviewed)
	assert.Nil(t, stored.FileCoverage.Excluded)

	newExcluded := 9
	future = future.Add(time.Hour)
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, db, job.ID),
		StructuredOutput:   testutil.ReviewFixtureJSON("PASS"),
		UUID:               *review.UUID,
		JobUUID:            *job.UUID,
		Agent:              "remote",
		Output:             "PASS",
		CreatedAt:          future,
		UpdatedAt:          future,
		UpdatedByMachineID: uuid.New(),
		ReviewedFileCount:  &reviewed,
		ExcludedFileCount:  &newExcluded,
	}))
	stored, err = db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.FileCoverage)
	assert.Equal(t, 4, *stored.FileCoverage.Reviewed)
	assert.Equal(t, 9, *stored.FileCoverage.Excluded)
}

func TestIntegrationCoveragePostgres(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	pool := openTestPgPool(t)
	jobUUID := uuid.New()
	repoID := createTestRepo(t, pool.Pool(), TestRepoOpts{})
	t.Cleanup(func() {
		ctx := t.Context()
		_, _ = pool.Pool().Exec(ctx, `DELETE FROM reviews WHERE job_uuid = $1`, jobUUID)
		_, _ = pool.Pool().Exec(ctx, `DELETE FROM review_jobs WHERE uuid = $1`, jobUUID)
		_, _ = pool.Pool().Exec(ctx, `DELETE FROM commits WHERE repo_id = $1`, repoID)
		_, _ = pool.Pool().Exec(ctx, `DELETE FROM repos WHERE id = $1`, repoID)
	})
	ctx := t.Context()
	commitID := createTestCommit(t, pool.Pool(), TestCommitOpts{RepoID: repoID})
	createTestJob(t, pool.Pool(), TestJobOpts{UUID: jobUUID, RepoID: repoID, CommitID: commitID})
	reviewUUID := uuid.New()
	zero := 0
	excluded := 3
	updatedBy := uuid.New()
	require.NoError(t, upsertReview(ctx, pool, SyncableReview{
		StructuredOutput: testutil.ReviewFixtureJSON("PASS"),
		UUID:             reviewUUID,
		JobUUID:          jobUUID, JobEnqueuedAt: testJobEnqueuedAt(t, pool.Pool(), jobUUID), JobSourceMachineID: testJobSourceMachineID(t, pool.Pool(), jobUUID),
		Agent:              "test",
		Output:             "PASS",
		ReviewedFileCount:  &zero,
		ExcludedFileCount:  &excluded,
		UpdatedByMachineID: updatedBy,
		CreatedAt:          time.Now(),
	}))
	reviews, _, err := pool.PullReviews(ctx, uuid.New(), map[uuid.UUID]struct{}{jobUUID: {}}, "", 10)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.NotNil(t, reviews[0].ReviewedFileCount)
	assert.Equal(t, 0, *reviews[0].ReviewedFileCount)
	assert.Equal(t, 3, *reviews[0].ExcludedFileCount)

	require.NoError(t, upsertReview(ctx, pool, SyncableReview{
		StructuredOutput: testutil.ReviewFixtureJSON("PASS"),
		UUID:             reviewUUID,
		JobUUID:          jobUUID, JobEnqueuedAt: testJobEnqueuedAt(t, pool.Pool(), jobUUID), JobSourceMachineID: testJobSourceMachineID(t, pool.Pool(), jobUUID),
		Agent:              "test",
		Output:             "PASS",
		UpdatedByMachineID: updatedBy,
		CreatedAt:          time.Now().Add(time.Minute),
	}))
	var gotReviewed, gotExcluded *int
	require.NoError(t, pool.Pool().QueryRow(ctx,
		`SELECT reviewed_file_count, excluded_file_count FROM reviews WHERE uuid = $1`, reviewUUID,
	).Scan(&gotReviewed, &gotExcluded))
	assert.Equal(t, 0, *gotReviewed)
	assert.Equal(t, 3, *gotExcluded)
}
