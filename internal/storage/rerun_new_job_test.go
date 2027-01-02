package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"strconv"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnqueueRerunJobLifecycleAndAutoClose(t *testing.T) {
	t.Parallel()
	passDoc := jsontext.Value(`{"schema_version":3,"summary":"Clean.","verdict":"pass","findings":[]}`)
	failDoc := jsontext.Value(`{"schema_version":3,"summary":"Issue.","verdict":"fail","findings":[{"severity":"high","problem":"Bug","fix":"Fix it"}]}`)

	t.Run("rerun creates new job with fresh UUID and preserves old review on failure", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		db := openTestDB(t)
		_, _, job1 := createJobChain(t, db, "/tmp/rerun-preserve", "sha-1")
		claimed1, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job1.ID, claimed1.ID)
		require.NoError(t, db.CompleteJobResult(job1.ID, "codex", ReviewCompletion{StructuredOutput: failDoc}))

		job2, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "claude",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		assert.False(replayed)
		assert.NotEqual(job1.ID, job2.ID)
		assert.NotEqual(job1.UUID, job2.UUID)
		assert.Equal(JobStatusQueued, job2.Status)

		claimed2, err := db.ClaimJob("w2")
		require.NoError(t, err)
		require.Equal(t, job2.ID, claimed2.ID)
		failed, err := db.FailJob(job2.ID, "w2", "agent crashed")
		require.NoError(t, err)
		require.True(t, failed)

		// Original job and review stay completely untouched after rerun failure.
		origJob, err := db.GetJobByID(job1.ID)
		require.NoError(t, err)
		assert.Equal(JobStatusDone, origJob.Status)
		assert.Equal("codex", origJob.Agent)
		origReview, err := db.GetReviewByJobID(job1.ID)
		require.NoError(t, err)
		assert.False(origReview.Closed)
		assert.Equal("Issue.", origReview.StructuredOutput["summary"])
		responses, err := db.GetCommentsForJob(job1.ID)
		require.NoError(t, err)
		assert.Empty(responses)
	})

	t.Run("chain closes last finished review across failed intermediate rerun", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		db := openTestDB(t)
		_, _, job1 := createJobChain(t, db, "/tmp/rerun-chain", "sha-chain")
		claimed1, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, job1.ID, claimed1.ID)
		require.NoError(t, db.CompleteJobResult(job1.ID, "codex", ReviewCompletion{StructuredOutput: failDoc}))

		// Rerun 2 fails (no review).
		job2, _, err := db.EnqueueRerunJob(t.Context(), job1.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		claimed2, err := db.ClaimJob("w2")
		require.NoError(t, err)
		require.Equal(t, job2.ID, claimed2.ID)
		_, err = db.FailJob(job2.ID, "w2", "transient error")
		require.NoError(t, err)

		// Rerun 3 (rerun of failed job 2) succeeds -> must close job 1 with note pointing to 3.
		job3, _, err := db.EnqueueRerunJob(t.Context(), job2.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		claimed3, err := db.ClaimJob("w3")
		require.NoError(t, err)
		require.Equal(t, job3.ID, claimed3.ID)
		closedID, err := db.CompleteJobResultWithSuperseded(t.Context(), job3.ID, "codex", ReviewCompletion{StructuredOutput: passDoc})
		require.NoError(t, err)
		assert.Equal(job1.ID, closedID)

		rev1, err := db.GetReviewByJobID(job1.ID)
		require.NoError(t, err)
		assert.True(rev1.Closed)
		comments, err := db.GetCommentsForJob(job1.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal("roborev-rerun", comments[0].Responder)
		assert.Equal(ResponseSourceLocal, comments[0].Source)
		assert.Contains(comments[0].Response, "Superseded by rerun job")
		assert.Contains(comments[0].Response, strconv.FormatInt(job3.ID, 10))
	})

	t.Run("reopening an earlier review in a chain is respected by later reruns", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		db := openTestDB(t)
		_, _, job1 := createJobChain(t, db, "/tmp/rerun-reopen", "sha-reopen")
		_, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.NoError(t, db.CompleteJobResult(job1.ID, "codex", ReviewCompletion{StructuredOutput: failDoc}))

		// Rerun 2 succeeds and closes 1.
		job2, _, err := db.EnqueueRerunJob(t.Context(), job1.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		_, err = db.ClaimJob("w2")
		require.NoError(t, err)
		closedID, err := db.CompleteJobResultWithSuperseded(t.Context(), job2.ID, "codex", ReviewCompletion{StructuredOutput: failDoc})
		require.NoError(t, err)
		assert.Equal(job1.ID, closedID)

		// User deliberately reopens 1.
		require.NoError(t, db.MarkReviewClosedByJobID(job1.ID, false))

		// Rerun 3 of 2 succeeds -> closes 2 ONLY, never re-closes 1.
		job3, _, err := db.EnqueueRerunJob(t.Context(), job2.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		_, err = db.ClaimJob("w3")
		require.NoError(t, err)
		closedID, err = db.CompleteJobResultWithSuperseded(t.Context(), job3.ID, "codex", ReviewCompletion{StructuredOutput: passDoc})
		require.NoError(t, err)
		assert.Equal(job2.ID, closedID)

		rev1, err := db.GetReviewByJobID(job1.ID)
		require.NoError(t, err)
		assert.False(rev1.Closed, "manually reopened ancestor review must stay open")
		rev2, err := db.GetReviewByJobID(job2.ID)
		require.NoError(t, err)
		assert.True(rev2.Closed)
	})

	t.Run("already closed review keeps manual close and comments and only adds note", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		db := openTestDB(t)
		_, _, job1 := createJobChain(t, db, "/tmp/rerun-closed", "sha-closed")
		_, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.NoError(t, db.CompleteJobResult(job1.ID, "codex", ReviewCompletion{StructuredOutput: failDoc}))
		_, err = db.AddCommentToJob(job1.ID, "alice", "fixed in follow-up")
		require.NoError(t, err)
		require.NoError(t, db.MarkReviewClosedByJobID(job1.ID, true))
		var beforeUpdatedAt string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT updated_at FROM reviews WHERE job_id = ?`, job1.ID).Scan(&beforeUpdatedAt))

		job2, _, err := db.EnqueueRerunJob(t.Context(), job1.ID, EnqueueOpts{
			RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex",
		}, uuid.Nil(), nil)
		require.NoError(t, err)
		_, err = db.ClaimJob("w2")
		require.NoError(t, err)
		closedID, err := db.CompleteJobResultWithSuperseded(t.Context(), job2.ID, "codex", ReviewCompletion{StructuredOutput: passDoc})
		require.NoError(t, err)
		assert.Zero(closedID, "already-closed review should not emit a new close transition")

		var afterUpdatedAt string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT updated_at FROM reviews WHERE job_id = ?`, job1.ID).Scan(&afterUpdatedAt))
		assert.Equal(beforeUpdatedAt, afterUpdatedAt, "manual close timestamp must stay untouched")

		comments, err := db.GetCommentsForJob(job1.ID)
		require.NoError(t, err)
		require.Len(t, comments, 2)
		assert.Equal("alice", comments[0].Responder)
		assert.Equal("fixed in follow-up", comments[0].Response)
		assert.Equal("roborev-rerun", comments[1].Responder)
		assert.Contains(comments[1].Response, "Superseded by rerun job")
	})

	t.Run("double-click coalesces while active rerun is queued or running", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		db := openTestDB(t)
		_, _, job1 := createJobChain(t, db, "/tmp/rerun-coalesce", "sha-coalesce")
		require.NoError(t, db.CancelJob(job1.ID))

		opts := EnqueueOpts{RepoID: job1.RepoID, CommitID: job1.CommitIDValue(), GitRef: job1.GitRef, Agent: "codex"}
		first, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, opts, uuid.New(), nil)
		require.NoError(t, err)
		assert.False(replayed)

		// Second click while queued returns the first rerun.
		req2 := uuid.New()
		second, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, opts, req2, nil)
		require.NoError(t, err)
		assert.True(replayed)
		assert.Equal(first.ID, second.ID)

		// Third click while running also returns the first rerun.
		claimed, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.Equal(t, first.ID, claimed.ID)
		third, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, opts, uuid.New(), nil)
		require.NoError(t, err)
		assert.True(replayed)
		assert.Equal(first.ID, third.ID)

		// Once failed, a new rerun creates a fresh job.
		_, err = db.FailJob(first.ID, "w1", "failed")
		require.NoError(t, err)
		fourth, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, opts, uuid.New(), nil)
		require.NoError(t, err)
		assert.False(replayed)
		assert.NotEqual(first.ID, fourth.ID)

		// Replaying coalesced req2 still returns its original stable result.
		replayedReq2, replayed, err := db.EnqueueRerunJob(t.Context(), job1.ID, opts, req2, nil)
		require.NoError(t, err)
		assert.True(replayed)
		assert.Equal(first.ID, replayedReq2.ID)
	})

	t.Run("non-terminal and stopping canceled jobs are rejected", func(t *testing.T) {
		t.Parallel()
		db := openTestDB(t)
		_, _, job := createJobChain(t, db, "/tmp/rerun-reject", "sha-reject")
		opts := EnqueueOpts{RepoID: job.RepoID, CommitID: job.CommitIDValue(), GitRef: job.GitRef, Agent: "codex"}

		_, _, err := db.EnqueueRerunJob(t.Context(), job.ID, opts, uuid.Nil(), nil)
		require.ErrorIs(t, err, sql.ErrNoRows)

		_, err = db.ClaimJob("w1")
		require.NoError(t, err)
		_, _, err = db.EnqueueRerunJob(t.Context(), job.ID, opts, uuid.Nil(), nil)
		require.ErrorIs(t, err, sql.ErrNoRows)

		require.NoError(t, db.CancelJob(job.ID))
		_, _, err = db.EnqueueRerunJob(t.Context(), job.ID, opts, uuid.Nil(), nil)
		require.ErrorIs(t, err, sql.ErrNoRows)

		released, err := db.ReleaseCanceledJob(job.ID, "w1")
		require.NoError(t, err)
		require.True(t, released)
		rerun, replayed, err := db.EnqueueRerunJob(t.Context(), job.ID, opts, uuid.Nil(), nil)
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.NotEqual(t, job.ID, rerun.ID)
	})
}
