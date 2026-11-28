package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"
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
	t.Parallel()
	t.Run("stale and closed", func(t *testing.T) {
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
	})
	t.Run("migrated", func(t *testing.T) {
		db := openTestDB(t)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		repo := createRepo(t, db, t.TempDir())
		source, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "source", Agent: "test"})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		old := jsontext.Value(`{"schema_version":3,"summary":"old","verdict":"fail","findings":[{"severity":"high","problem":"old issue","fix":"old fix"}]}`)
		require.NoError(t, db.CompleteJobResult(source.ID, "test", ReviewCompletion{StructuredOutput: old}))
		_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, `{"schema_version":0,"legacy":{"markdown":"## Review Findings\n\n- **Severity**: High\n- **Problem**: old issue\n- **Fix**: old fix\n\n## Summary\n\nold","recorded_verdict":false}}`, source.ID)
		require.NoError(t, err)
		snapshot, err := db.GetReviewByJobID(source.ID)
		require.NoError(t, err)
		compact, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		digest, err := StructuredOutputDigest(snapshot.StructuredOutput)
		require.NoError(t, err)
		updated := jsontext.Value(`{"schema_version":3,"summary":"migrated","verdict":"fail","findings":[{"severity":"high","problem":"old issue","fix":"old fix"},{"severity":"high","problem":"new issue","fix":"new fix"}]}`)
		require.NoError(t, db.MigrateReview(snapshot.ID, updated))
		err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", ReviewCompletion{StructuredOutput: old}, []CompactSourceIdentity{{JobID: source.ID, ReviewUUID: *snapshot.UUID, ContentDigest: digest}})
		require.ErrorContains(t, err, "rerun roborev compact")
		current, err := db.GetReviewByJobID(source.ID)
		require.NoError(t, err)
		assert.False(t, current.Closed, "changed source must remain actionable")
		_, err = db.GetReviewByJobID(compact.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
	t.Run("synced", func(t *testing.T) {
		db := openTestDB(t)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		repo := createRepo(t, db, t.TempDir())
		source, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "source", Agent: "test"})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		old := jsontext.Value(`{"schema_version":3,"summary":"old","verdict":"fail","findings":[{"severity":"high","problem":"old","fix":"fix"}]}`)
		require.NoError(t, db.CompleteJobResult(source.ID, "test", ReviewCompletion{StructuredOutput: old}))
		source, err = db.GetJobByID(source.ID)
		require.NoError(t, err)
		row, err := db.GetReviewByJobID(source.ID)
		require.NoError(t, err)
		digest, err := StructuredOutputDigest(row.StructuredOutput)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `UPDATE reviews SET synced_at=updated_at WHERE job_id=?`, source.ID)
		require.NoError(t, err)
		updated := jsontext.Value(`{"schema_version":3,"summary":"changed","verdict":"fail","findings":[{"severity":"high","problem":"changed","fix":"fix"}]}`)
		changed, err := db.upsertPulledReview(PulledReview{UUID: *row.UUID, JobUUID: *source.UUID, Agent: "test", JobEnqueuedAt: source.EnqueuedAt, JobSourceMachineID: *source.SourceMachineID, StructuredOutput: updated, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC().Add(time.Hour), UpdatedByMachineID: uuid.New()})
		require.NoError(t, err)
		require.True(t, changed)
		compact, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
		require.NoError(t, err)
		claimJob(t, db, "worker")
		err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", ReviewCompletion{StructuredOutput: old}, []CompactSourceIdentity{{JobID: source.ID, ReviewUUID: *row.UUID, ContentDigest: digest}})
		require.ErrorContains(t, err, "changed or was closed")
		current, err := db.GetReviewByJobID(source.ID)
		require.NoError(t, err)
		assert.False(t, current.Closed)
		_, err = db.GetReviewByJobID(compact.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}
