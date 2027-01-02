package pgsync

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

// simulateLegacyInPlaceRerun mirrors an older daemon's in-place rerun so
// mixed-version sync tests can exercise coexistence with daemons that still
// reuse the same job UUID across rerun attempts.
func simulateLegacyInPlaceRerun(t *testing.T, db *storage.DB, jobID int64, agent string) {
	t.Helper()
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	var prevEnqueuedAt string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT enqueued_at FROM review_jobs WHERE id = ?`, jobID).Scan(&prevEnqueuedAt))
	now := time.Now()
	nextAttempt := now.Truncate(time.Microsecond)
	prevAttempt := storage.ParseSQLiteTime(prevEnqueuedAt).Truncate(time.Microsecond)
	if !nextAttempt.After(prevAttempt) {
		nextAttempt = prevAttempt.Add(time.Microsecond)
	}
	enqueuedAt := storage.PreciseTimestampAt(nextAttempt)
	updatedAt := now.Format(time.RFC3339)

	_, err = db.ExecContext(t.Context(), `DELETE FROM reviews WHERE job_id = ?`, jobID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE legacy_reviews SET resolved_at = ? WHERE job_id = ? AND resolved_at IS NULL`, updatedAt, jobID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'queued', enqueued_at = ?, source_machine_id = ?,
		    worker_id = NULL, started_at = NULL, finished_at = NULL, error = NULL,
		    retry_count = 0, session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL,
		    token_usage = NULL, command_line = NULL,
		    attempt_dropped = CASE WHEN agent_invoked = 1 OR (token_usage IS NOT NULL AND token_usage != '') THEN 1 ELSE attempt_dropped END,
		    agent_invoked = 0, rubric_sha256 = NULL, synced_at = NULL,
		    owner_git_ref = NULL, owner_commit_id = NULL,
		    agent = CASE WHEN ? != '' THEN ? ELSE agent END,
		    updated_at = ?
		WHERE id = ?
	`, enqueuedAt, machineID, agent, agent, updatedAt, jobID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE job_content SET prompt = NULL, patch = NULL WHERE job_id = ?`, jobID)
	require.NoError(t, err)
}

func TestMixedDaemonRerunSyncUnit(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	oldDaemon := testutil.OpenTestDB(t)
	newDaemon := testutil.OpenTestDB(t)
	oldMachine, err := oldDaemon.GetMachineID()
	require.NoError(t, err)
	newMachine, err := newDaemon.GetMachineID()
	require.NoError(t, err)

	oldRepo := storagetest.CreateRepo(t, oldDaemon, "/tmp/mixed-old")
	newRepo := storagetest.CreateRepo(t, newDaemon, "/tmp/mixed-new")
	oldCommit := storagetest.CreateCommit(t, oldDaemon, oldRepo.ID, "sha-mixed")
	newCommit := storagetest.CreateCommit(t, newDaemon, newRepo.ID, "sha-mixed")

	// 1. Older daemon creates and completes job 1 (open review).
	job1Old, err := oldDaemon.EnqueueJob(storage.EnqueueOpts{
		RepoID: oldRepo.ID, CommitID: oldCommit.ID, GitRef: "sha-mixed", Agent: "test",
	})
	require.NoError(t, err)
	_, err = oldDaemon.ClaimJob("old-worker")
	require.NoError(t, err)
	require.NoError(t, oldDaemon.CompleteJobResult(job1Old.ID, "test", storage.ReviewCompletion{
		StructuredOutput: jsontext.Value(`{"schema_version":3,"summary":"Old finding","verdict":"fail","findings":[{"severity":"high","problem":"Old bug","fix":"Fix"}]}`),
	}))
	rev1Old, err := oldDaemon.GetReviewByJobID(job1Old.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(oldDaemon, job1Old.ID))
	oldPendingRevs, err := GetReviewsToSync(oldDaemon, oldMachine, 10)
	require.NoError(t, err)
	require.NoError(t, MarkReviewsSynced(oldDaemon, oldPendingRevs))

	// New daemon pulls job 1 and review 1 from PostgreSQL.
	require.NoError(t, UpsertPulledJob(newDaemon, PulledJob{
		UUID: *job1Old.UUID, SourceMachineID: oldMachine,
		GitRef: job1Old.GitRef, Agent: job1Old.Agent, JobType: job1Old.JobType,
		Status: "done", EnqueuedAt: storedJobEnqueuedAt(t, oldDaemon, job1Old.ID), UpdatedAt: time.Now(),
	}, newRepo.ID, &newCommit.ID))
	require.NoError(t, UpsertPulledReview(newDaemon, PulledReview{
		UUID: *rev1Old.UUID, JobUUID: *job1Old.UUID, Agent: rev1Old.Agent,
		StructuredOutput:   testutil.ReviewFixtureJSON("Old finding"),
		JobEnqueuedAt:      storedJobEnqueuedAt(t, oldDaemon, job1Old.ID),
		JobSourceMachineID: oldMachine,
		CreatedAt:          time.Now(), UpdatedAt: time.Now(), UpdatedByMachineID: oldMachine,
	}))
	var job1NewID int64
	require.NoError(t, newDaemon.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, job1Old.UUID).Scan(&job1NewID))

	// 2. New daemon reruns job 1 -> creates job 2 with its own UUID, which fails.
	job2New, _, err := newDaemon.EnqueueRerunJob(t.Context(), job1NewID, storage.EnqueueOpts{
		RepoID: newRepo.ID, CommitID: newCommit.ID, GitRef: "sha-mixed", Agent: "test",
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	require.NotEqual(t, *job1Old.UUID, *job2New.UUID)
	_, err = newDaemon.ClaimJob("new-worker")
	require.NoError(t, err)
	_, err = newDaemon.FailJob(job2New.ID, "new-worker", "transient failure")
	require.NoError(t, err)

	// Review 1 is still open and not queued for re-sync after failed rerun 2.
	rev1AfterFail, err := newDaemon.GetReviewByJobID(job1NewID)
	require.NoError(t, err)
	assert.False(rev1AfterFail.Closed)

	// 3. New daemon reruns failed job 2 -> creates job 3 (new UUID), which succeeds.
	job3New, _, err := newDaemon.EnqueueRerunJob(t.Context(), job2New.ID, storage.EnqueueOpts{
		RepoID: newRepo.ID, CommitID: newCommit.ID, GitRef: "sha-mixed", Agent: "test",
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	_, err = newDaemon.ClaimJob("new-worker")
	require.NoError(t, err)
	closedID, err := newDaemon.CompleteJobResultWithSuperseded(t.Context(), job3New.ID, "test", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("Clean rerun."),
	})
	require.NoError(t, err)
	assert.Equal(job1NewID, closedID)

	// Verify new daemon has pending sync rows for jobs 2 & 3, review 3, review 1's closure, and the rerun note.
	pendingJobs, err := GetJobsToSync(newDaemon, newMachine, 10)
	require.NoError(t, err)
	assert.Len(pendingJobs, 2, "failed rerun 2 and completed rerun 3 both sync as independent jobs")
	require.NoError(t, MarkJobSynced(newDaemon, job2New.ID))
	require.NoError(t, MarkJobSynced(newDaemon, job3New.ID))

	pendingReviews, err := GetReviewsToSync(newDaemon, newMachine, 10)
	require.NoError(t, err)
	var sawClosedRev1, sawRev3 bool
	for _, r := range pendingReviews {
		if r.JobUUID == *job1Old.UUID && r.Closed {
			sawClosedRev1 = true
		}
		if r.JobUUID == *job3New.UUID && !r.Closed {
			sawRev3 = true
		}
	}
	assert.True(sawClosedRev1, "closure of older daemon's review must queue for PostgreSQL sync")
	assert.True(sawRev3, "new rerun's review must queue for PostgreSQL sync")
	require.NoError(t, MarkReviewsSynced(newDaemon, pendingReviews))

	pendingComments, err := GetCommentsToSync(newDaemon, newMachine, 10)
	require.NoError(t, err)
	require.Len(t, pendingComments, 1)
	assert.Equal("roborev-rerun", pendingComments[0].Responder)
	assert.Equal(fmt.Sprintf("Superseded by rerun job %d", job3New.ID), pendingComments[0].Response)

	// 4. Older daemon pulls job 3, review 3, review 1's closure, and the rerun note.
	require.NoError(t, UpsertPulledJob(oldDaemon, PulledJob{
		UUID: *job3New.UUID, SourceMachineID: newMachine,
		GitRef: job3New.GitRef, Agent: job3New.Agent, JobType: job3New.JobType,
		Status: "done", EnqueuedAt: storedJobEnqueuedAt(t, newDaemon, job3New.ID), UpdatedAt: time.Now(),
	}, oldRepo.ID, &oldCommit.ID))
	rev3New, err := newDaemon.GetReviewByJobID(job3New.ID)
	require.NoError(t, err)
	require.NoError(t, UpsertPulledReview(oldDaemon, PulledReview{
		UUID: *rev3New.UUID, JobUUID: *job3New.UUID, Agent: rev3New.Agent,
		StructuredOutput:   testutil.ReviewFixtureJSON("Clean rerun."),
		JobEnqueuedAt:      storedJobEnqueuedAt(t, newDaemon, job3New.ID),
		JobSourceMachineID: newMachine,
		CreatedAt:          time.Now(), UpdatedAt: time.Now(), UpdatedByMachineID: newMachine,
	}))
	require.NoError(t, UpsertPulledReview(oldDaemon, PulledReview{
		UUID: *rev1Old.UUID, JobUUID: *job1Old.UUID, Agent: rev1Old.Agent,
		StructuredOutput:   testutil.ReviewFixtureJSON("Old finding"),
		Closed:             true,
		JobEnqueuedAt:      storedJobEnqueuedAt(t, oldDaemon, job1Old.ID),
		JobSourceMachineID: oldMachine,
		CreatedAt:          time.Now(), UpdatedAt: time.Now().Add(time.Second), UpdatedByMachineID: newMachine,
	}))
	require.NoError(t, UpsertPulledResponse(oldDaemon, PulledResponse{
		UUID: pendingComments[0].UUID, JobUUID: *job1Old.UUID,
		Responder: pendingComments[0].Responder, Response: pendingComments[0].Response,
		Source: pendingComments[0].Source, SourceMachineID: newMachine,
		CreatedAt: time.Now(),
	}))

	rev1OnOld, err := oldDaemon.GetReviewByJobID(job1Old.ID)
	require.NoError(t, err)
	assert.True(rev1OnOld.Closed, "older daemon receives automatic closure of superseded review")
	commentsOnOld, err := oldDaemon.GetCommentsForJob(job1Old.ID)
	require.NoError(t, err)
	require.Len(t, commentsOnOld, 1)
	assert.Equal("roborev-rerun", commentsOnOld[0].Responder)

	// 5. Conversely, older daemon performs a legacy in-place rerun on job 1;
	// new daemon pulls that updated attempt without disturbing job 3.
	simulateLegacyInPlaceRerun(t, oldDaemon, job1Old.ID, "test")
	_, err = oldDaemon.ClaimJob("old-worker-2")
	require.NoError(t, err)
	require.NoError(t, oldDaemon.CompleteJobResult(job1Old.ID, "test", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("Legacy in-place rerun."),
	}))
	rev1Legacy, err := oldDaemon.GetReviewByJobID(job1Old.ID)
	require.NoError(t, err)
	require.NoError(t, UpsertPulledJob(newDaemon, PulledJob{
		UUID: *job1Old.UUID, SourceMachineID: oldMachine,
		GitRef: job1Old.GitRef, Agent: "test", JobType: job1Old.JobType,
		Status: "done", EnqueuedAt: storedJobEnqueuedAt(t, oldDaemon, job1Old.ID), UpdatedAt: time.Now(),
	}, newRepo.ID, &newCommit.ID))
	require.NoError(t, UpsertPulledReview(newDaemon, PulledReview{
		UUID: *rev1Legacy.UUID, JobUUID: *job1Old.UUID, Agent: "test",
		StructuredOutput:   testutil.ReviewFixtureJSON("Legacy in-place rerun."),
		JobEnqueuedAt:      storedJobEnqueuedAt(t, oldDaemon, job1Old.ID),
		JobSourceMachineID: oldMachine,
		CreatedAt:          time.Now(), UpdatedAt: time.Now().Add(2 * time.Second), UpdatedByMachineID: oldMachine,
	}))

	rev3StillThere, err := newDaemon.GetReviewByJobID(job3New.ID)
	require.NoError(t, err)
	assert.Equal("Clean rerun.", rev3StillThere.StructuredOutput["summary"])
}
