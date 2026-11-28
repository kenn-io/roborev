package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompactCompletionRollsBackAndRecovers(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, "/tmp/compact-completion")
	result := ReviewCompletion{StructuredOutput: jsontext.Value(`{"schema_version":3,"summary":"Compact result","verdict":"pass","findings":[]}`)}
	var sources []CompactSourceIdentity
	for i := range 2 {
		job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: fmt.Sprintf("source-%d", i), Agent: "test"})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		require.NoError(t, db.CompleteJobResult(job.ID, "test", result))
		row, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		require.NotNil(t, row.UUID)
		digest, err := StructuredOutputDigest(row.StructuredOutput)
		require.NoError(t, err)
		sources = append(sources, CompactSourceIdentity{JobID: job.ID, ReviewUUID: *row.UUID, ContentDigest: digest})
	}
	compact, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_second_closure BEFORE UPDATE OF closed ON reviews WHEN OLD.job_id = %d BEGIN SELECT RAISE(ABORT, 'synthetic closure failure'); END`, sources[1].JobID))
	require.NoError(t, err)
	err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", result, sources)
	require.ErrorContains(t, err, "synthetic closure failure")
	for _, source := range sources {
		row, err := db.GetReviewByJobID(source.JobID)
		require.NoError(t, err)
		assert.False(t, row.Closed)
	}
	job, err := db.GetJobByID(compact.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusRunning, job.Status)
	_, err = db.GetReviewByJobID(compact.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_second_closure`)
	require.NoError(t, err)
	err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", result, sources)
	require.NoError(t, err)
	for _, source := range sources {
		row, err := db.GetReviewByJobID(source.JobID)
		require.NoError(t, err)
		assert.True(t, row.Closed)
	}
	job, err = db.GetJobByID(compact.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusDone, job.Status)
	_, err = db.GetReviewByJobID(compact.ID)
	require.NoError(t, err)
}

func TestCompactCompletionRejectsStaleAndClosedSources(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, "/tmp/compact-guards")
	result := ReviewCompletion{StructuredOutput: jsontext.Value(`{"schema_version":3,"summary":"review","verdict":"pass","findings":[]}`)}
	var sources []CompactSourceIdentity
	for i := range 2 {
		j, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: fmt.Sprintf("source-%d", i), Agent: "test"})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		require.NoError(t, db.CompleteJobResult(j.ID, "test", result))
		r, err := db.GetReviewByJobID(j.ID)
		require.NoError(t, err)
		digest, err := StructuredOutputDigest(r.StructuredOutput)
		require.NoError(t, err)
		sources = append(sources, CompactSourceIdentity{JobID: j.ID, ReviewUUID: *r.UUID, ContentDigest: digest})
	}
	j, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	stale := append([]CompactSourceIdentity(nil), sources...)
	stale[1].ReviewUUID = uuid.New()
	err = db.CompleteCompactJobResult(t.Context(), j.ID, "test", result, stale)
	require.ErrorContains(t, err, "rerun roborev compact")
	r, err := db.GetReviewByJobID(sources[0].JobID)
	require.NoError(t, err)
	assert.False(t, r.Closed)
	_, err = db.GetReviewByJobID(j.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, db.MarkReviewClosedByJobID(sources[1].JobID, true))
	err = db.CompleteCompactJobResult(t.Context(), j.ID, "test", result, sources)
	require.ErrorContains(t, err, "rerun roborev compact")
	r, err = db.GetReviewByJobID(sources[0].JobID)
	require.NoError(t, err)
	assert.False(t, r.Closed)
}
