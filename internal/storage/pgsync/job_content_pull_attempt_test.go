package pgsync

import (
	"database/sql"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPulledContentKeepsNewerLocalAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status storage.JobStatus
		offset time.Duration
	}{
		{"done", storage.JobStatusDone, 0},
		{"canceled", storage.JobStatusCanceled, 0},
		{"clock behind imported attempt", storage.JobStatusDone, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				status := tc.status
				assert := assert.New(t)
				db := testutil.OpenTestDB(t)
				repo := storagetest.CreateRepo(t, db, t.TempDir())
				machineID, err := db.GetMachineID()
				require.NoError(t, err)
				remote := PulledJob{
					UUID: storagetest.TestUUID("imported-rerun"), SourceMachineID: storagetest.TestUUID("remote-machine"),
					GitRef: "a..b", Agent: "test", JobType: storage.JobTypeRange, Status: "done",
					Prompt: "remote attempt prompt", EnqueuedAt: time.Now().Add(tc.offset), UpdatedAt: time.Now(),
				}
				require.NoError(t, UpsertPulledJob(db, remote, repo.ID, nil))
				var id int64
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, remote.UUID).Scan(&id))
				// Reruns must advance at PostgreSQL's microsecond precision,
				// even in the same clock tick or behind the imported clock.
				require.NoError(t, db.ReenqueueJob(id, storage.ReenqueueOpts{}))
				job, err := db.ClaimJob("local-worker")
				require.NoError(t, err)
				require.NotNil(t, job)
				require.Equal(t, id, job.ID)
				require.Greater(t, job.EnqueuedAt.Truncate(time.Microsecond).UnixMicro(), remote.EnqueuedAt.UnixMicro())
				require.NoError(t, db.SaveJobPrompt(id, "local rerun prompt"))
				if status == storage.JobStatusDone {
					require.NoError(t, db.CompleteJobResult(id, "test", storage.ReviewCompletion{
						StructuredOutput: testutil.ReviewFixtureJSON("Local rerun result."),
					}))
				} else {
					require.NoError(t, db.CancelJob(id))
					released, err := db.ReleaseCanceledJob(id, "local-worker")
					require.NoError(t, err)
					require.True(t, released)
				}
				// Startup clears completed worker IDs too, so worker ownership
				// cannot identify the attempt whose prompt must survive.
				require.NoError(t, db.ResetStaleJobs())
				before, err := db.GetJobByID(id)
				require.NoError(t, err)
				assert.Empty(before.WorkerID)

				changed, err := upsertPulledJob(db, remote, repo.ID, nil)
				require.NoError(t, err)
				assert.False(changed, "an old attempt replay must not replace a local rerun")
				after, err := db.GetJobByID(id)
				require.NoError(t, err)
				assert.Equal(status, after.Status)
				assert.Equal("local rerun prompt", after.Prompt)
				assert.Equal(before.EnqueuedAt, after.EnqueuedAt)

				// The local rerun must upload its current prompt before its
				// review and comments can follow the parent's sync marker.
				comment, err := db.AddCommentToJob(id, "reviewer", "Local follow-up.")
				require.NoError(t, err)
				jobs, err := GetJobsToSync(db, machineID, 10)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				assert.Equal("local rerun prompt", jobs[0].Prompt)
				require.NoError(t, MarkJobsSynced(db, []JobSyncMark{NewJobSyncMark(jobs[0])}))
				comments, err := GetCommentsToSync(db, machineID, 10)
				require.NoError(t, err)
				require.Len(t, comments, 1)
				assert.Equal(comment.ID, comments[0].ID)
				pendingReviews, err := GetReviewsToSync(db, machineID, 10)
				require.NoError(t, err)
				if status == storage.JobStatusDone {
					require.Len(t, pendingReviews, 1)
					assert.Equal(id, pendingReviews[0].JobID)
				} else {
					assert.Empty(pendingReviews)
				}

				// Even a later edit to the remote review still belongs to the
				// older job attempt. It must not replace or resurrect a review.
				oldReview := PulledReview{
					UUID: storagetest.TestUUID("old-remote-review"), JobUUID: remote.UUID, Agent: "test",
					JobPrompt: remote.Prompt, JobEnqueuedAt: remote.EnqueuedAt, JobSourceMachineID: remote.SourceMachineID,
					StructuredOutput: testutil.ReviewFixtureJSON("Remote result."),
					CreatedAt:        remote.EnqueuedAt, UpdatedAt: time.Now().Add(time.Hour),
					UpdatedByMachineID: remote.SourceMachineID,
				}
				changed, err = upsertPulledReview(db, oldReview)
				require.NoError(t, err)
				assert.False(changed)
				// Even if an old review claims the current attempt's identity,
				// it cannot replace or resurrect this executor's result.
				oldReview.JobEnqueuedAt = before.EnqueuedAt
				oldReview.JobSourceMachineID = *before.SourceMachineID
				changed, err = upsertPulledReview(db, oldReview)
				require.NoError(t, err)
				assert.False(changed)
				after, err = db.GetJobByID(id)
				require.NoError(t, err)
				assert.Equal("local rerun prompt", after.Prompt)
				var reviews int
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reviews WHERE job_id = ?`, id).Scan(&reviews))
				if status == storage.JobStatusDone {
					assert.Equal(1, reviews)
					review, err := db.GetReviewByJobID(id)
					require.NoError(t, err)
					assert.Equal("Local rerun result.", review.StructuredOutput["summary"])
					// A peer can still close the review of this same attempt.
					// PostgreSQL drops its sub-microsecond timestamp digits.
					require.NoError(t, MarkReviewsSynced(db, pendingReviews))
					changed, err = upsertPulledReview(db, PulledReview{
						UUID: *review.UUID, JobUUID: remote.UUID, Agent: "test", Closed: true,
						JobPrompt: "local rerun prompt", JobEnqueuedAt: before.EnqueuedAt.Truncate(time.Microsecond), JobSourceMachineID: *before.SourceMachineID,
						StructuredOutput: testutil.ReviewFixtureJSON("Local rerun result."),
						CreatedAt:        review.CreatedAt, UpdatedAt: time.Now().Add(time.Hour),
						UpdatedByMachineID: remote.SourceMachineID,
					})
					require.NoError(t, err)
					assert.True(changed)
					review, err = db.GetReviewByJobID(id)
					require.NoError(t, err)
					assert.True(review.Closed)
				} else {
					assert.Zero(reviews)
				}
			})
		})
	}
}

func TestPulledContentAcceptsNewerRemoteAttempt(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	_, err := db.GetMachineID()
	require.NoError(t, err)
	first := time.Date(2026, 9, 1, 12, 0, 0, 1000, time.UTC)
	remote := PulledJob{
		UUID: storagetest.TestUUID("remote-rerun"), SourceMachineID: storagetest.TestUUID("remote-machine"),
		GitRef: "a..b", Agent: "test", JobType: storage.JobTypeRange, Status: "failed",
		Prompt: "first prompt", EnqueuedAt: first, UpdatedAt: first,
	}
	require.NoError(t, UpsertPulledJob(db, remote, repo.ID, nil))
	remote.EnqueuedAt, remote.UpdatedAt = first.Add(time.Microsecond), first.Add(time.Second)
	remote.Status, remote.Prompt = "done", "second prompt"
	require.NoError(t, UpsertPulledJob(db, remote, repo.ID, nil))
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, remote.UUID).Scan(&id))
	job, err := db.GetJobByID(id)
	require.NoError(t, err)
	assert.Equal("second prompt", job.Prompt)
	assert.Equal(remote.EnqueuedAt, job.EnqueuedAt)

	review := PulledReview{
		UUID: storagetest.TestUUID("remote-rerun-review"), JobUUID: remote.UUID, Agent: "test",
		JobPrompt: "complete second prompt", JobEnqueuedAt: remote.EnqueuedAt, JobSourceMachineID: remote.SourceMachineID,
		StructuredOutput: testutil.ReviewFixtureJSON("No issues found."),
		CreatedAt:        remote.EnqueuedAt, UpdatedAt: remote.UpdatedAt.Add(time.Second),
		UpdatedByMachineID: remote.SourceMachineID,
	}
	require.NoError(t, UpsertPulledReview(db, review))
	job, err = db.GetJobByID(id)
	require.NoError(t, err)
	assert.Equal("complete second prompt", job.Prompt)

	review.JobEnqueuedAt, review.JobPrompt = first, "stale prompt"
	review.UpdatedAt = review.UpdatedAt.Add(time.Hour)
	changed, err := upsertPulledReview(db, review)
	require.NoError(t, err)
	assert.False(changed, "a later review edit cannot bring back an older attempt's prompt")
	job, err = db.GetJobByID(id)
	require.NoError(t, err)
	assert.Equal("complete second prompt", job.Prompt)
}

func TestReviewAttemptRepairWithinSameSecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		env := setupJobEnv(t, t.TempDir(), "same-second-upgrade")
		storagetest.ClaimJob(t, env.db, "worker")
		require.NoError(t, testutil.CompleteReviewFixture(env.db, env.job.ID, "test", "prompt", "Current review."))
		machine, err := env.db.GetMachineID()
		require.NoError(t, err)
		// Old releases acknowledged reviews at whole-second precision. The
		// migration's parent upload can finish in that very same second.
		legacyMark := time.Now().UTC().Format(time.RFC3339)
		_, err = env.db.ExecContext(t.Context(), `UPDATE reviews SET updated_at = ?, synced_at = ? WHERE job_id = ?`, legacyMark, legacyMark, env.job.ID)
		require.NoError(t, err)
		require.NoError(t, MarkJobSynced(env.db, env.job.ID))
		reviews, err := GetReviewsToSync(env.db, machine, 10)
		require.NoError(t, err)
		require.Len(t, reviews, 1)
		assert.True(t, reviews[0].MetadataOnly)
		require.NoError(t, MarkReviewsSynced(env.db, reviews[:1]))
		reviews, err = GetReviewsToSync(env.db, machine, 10)
		require.NoError(t, err)
		assert.Empty(t, reviews)
	})
}

func TestNewerAttemptReplacesLaterAppliedState(t *testing.T) {
	t.Parallel()
	for _, status := range []storage.JobStatus{storage.JobStatusApplied, storage.JobStatusRebased} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			env := setupJobEnv(t, t.TempDir(), "applied-before-pull")
			oldTime := env.job.EnqueuedAt
			_, err := env.db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = 'fix', status = ?, updated_at = ? WHERE id = ?`, status, storage.PreciseTimestampAt(oldTime.Add(2*time.Hour)), env.job.ID)
			require.NoError(t, err)
			incoming := PulledJob{
				UUID: *env.job.UUID, SourceMachineID: storagetest.TestUUID("new-executor"), GitRef: env.job.GitRef,
				Agent: "test", JobType: storage.JobTypeFix, Status: "done", Prompt: "new fix prompt",
				EnqueuedAt: oldTime.Add(time.Hour), UpdatedAt: oldTime.Add(time.Hour),
			}
			require.NoError(t, UpsertPulledJob(env.db, incoming, env.repo.ID, nil))
			require.NoError(t, UpsertPulledReview(env.db, PulledReview{
				UUID: storagetest.TestUUID("new-fix-review"), JobUUID: incoming.UUID, Agent: "test", Output: "New fix result.",
				JobEnqueuedAt: incoming.EnqueuedAt, JobSourceMachineID: incoming.SourceMachineID,
				CreatedAt: incoming.UpdatedAt, UpdatedAt: incoming.UpdatedAt, UpdatedByMachineID: incoming.SourceMachineID,
			}))
			current, err := env.db.GetJobByID(env.job.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusDone, current.Status)
			assert.Equal(t, "new fix prompt", current.Prompt)
			review, err := env.db.GetReviewByJobID(env.job.ID)
			require.NoError(t, err)
			assert.Equal(t, "New fix result.", review.Output)
		})
	}
}

func TestReviewAcknowledgmentKeepsReplacementAndEditsPending(t *testing.T) {
	t.Parallel()
	for _, rerun := range []bool{true, false} {
		t.Run(map[bool]string{true: "rerun reuses numeric ID", false: "closure in same clock tick"}[rerun], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newSyncTestHelper(t)
				job := h.createCompletedJob("review-acknowledgment")
				require.NoError(t, MarkJobSynced(h.db, job.ID))
				pushed, err := GetReviewsToSync(h.db, h.machineID, 10)
				require.NoError(t, err)
				require.Len(t, pushed, 1)
				if rerun {
					require.NoError(t, h.db.ReenqueueJob(job.ID, storage.ReenqueueOpts{}))
					storagetest.ClaimJob(t, h.db, "rerun-worker")
					require.NoError(t, testutil.CompleteReviewFixture(h.db, job.ID, "test", "rerun prompt", "New result."))
					require.NoError(t, MarkJobSynced(h.db, job.ID))
					current, err := h.db.GetReviewByJobID(job.ID)
					require.NoError(t, err)
					require.Equal(t, pushed[0].ID, current.ID)
					require.NotEqual(t, pushed[0].UUID, *current.UUID)
				} else {
					require.NoError(t, h.db.MarkReviewClosed(pushed[0].ID, true))
				}
				require.NoError(t, MarkReviewsSynced(h.db, pushed))
				var mark sql.NullString
				require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM reviews WHERE job_id = ?`, job.ID).Scan(&mark))
				assert.False(t, mark.Valid, "the old upload must not acknowledge the new state")
				pending, err := GetReviewsToSync(h.db, h.machineID, 10)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				require.NoError(t, MarkReviewsSynced(h.db, pending))
				pending, err = GetReviewsToSync(h.db, h.machineID, 10)
				require.NoError(t, err)
				assert.Empty(t, pending)
			})
		})
	}
}

func TestReviewClosureAfterAcknowledgmentIsPending(t *testing.T) {
	t.Parallel()
	for _, byJob := range []bool{false, true} {
		t.Run(map[bool]string{false: "review ID", true: "job ID"}[byJob], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newSyncTestHelper(t)
				job := h.createCompletedJob("close-after-upload")
				require.NoError(t, MarkJobSynced(h.db, job.ID))
				pushed, err := GetReviewsToSync(h.db, h.machineID, 10)
				require.NoError(t, err)
				require.Len(t, pushed, 1)
				require.NoError(t, MarkReviewsSynced(h.db, pushed))
				if byJob {
					require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, true))
				} else {
					require.NoError(t, h.db.MarkReviewClosed(pushed[0].ID, true))
				}
				pending, err := GetReviewsToSync(h.db, h.machineID, 10)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				assert.True(t, pending[0].Closed)
				assert.False(t, pending[0].MetadataOnly)
			})
		})
	}
}

func TestPulledReviewKeepsSubsecondEditOrder(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("subsecond-edit-order")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	markReviewSynced(t, h.db, review.ID)
	first := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	incoming := PulledReview{
		UUID: *review.UUID, JobUUID: *job.UUID, Agent: "test",
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: *job.SourceMachineID,
		StructuredOutput: testutil.ReviewFixtureJSON("Review result."),
		CreatedAt:        review.CreatedAt, UpdatedByMachineID: storagetest.TestUUID("peer-editor"),
	}
	for _, edit := range []struct {
		offset  time.Duration
		closed  bool
		changed bool
	}{{time.Microsecond, false, true}, {2 * time.Microsecond, true, true}, {time.Microsecond, false, false}} {
		incoming.UpdatedAt, incoming.Closed = first.Add(edit.offset), edit.closed
		changed, err := upsertPulledReview(h.db, incoming)
		require.NoError(t, err)
		assert.Equal(t, edit.changed, changed)
	}
	current, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(t, current.Closed)
}

func TestPulledOwnReviewWithFutureTimestampIsNotDirty(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("future-review-echo")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	producer := storagetest.TestUUID("remote-producer")
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, producer, job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))
	// Imported jobs can echo this machine's own edit back with PostgreSQL's
	// timestamp, which may be later than the local acknowledgment time.
	markReviewSynced(t, h.db, review.ID)
	incoming := PulledReview{
		UUID: *review.UUID, JobUUID: *job.UUID, Agent: "test",
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: producer,
		StructuredOutput: testutil.ReviewFixtureJSON("Review result."),
		CreatedAt:        review.CreatedAt, UpdatedAt: time.Now().Add(time.Hour),
		UpdatedByMachineID: h.machineID,
	}
	require.NoError(t, UpsertPulledReview(h.db, incoming))
	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "a pulled echo is already synced regardless of the server clock")
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, true))
	pending, err = GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.True(t, pending[0].Closed)
	assert.False(t, pending[0].MetadataOnly)
	changed, err := upsertPulledReview(h.db, incoming)
	require.NoError(t, err)
	assert.False(t, changed, "a newer server timestamp cannot overwrite a pending local edit")
	current, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(t, current.Closed)
}

func TestPulledParentReconcilesPendingReviewIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status, identity string
		keep, retry            bool
	}{
		{"same review repair", "done", "same", true, false},
		{"association pending", "done", "", true, true},
		{"different review", "done", "different", false, false},
		{"failed rerun", "failed", "", false, false},
		{"canceled rerun", "canceled", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("pending-parent-repair")
			review, err := h.db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			producer := storagetest.TestUUID("parent-producer")
			_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, producer, job.ID)
			require.NoError(t, err)
			require.NoError(t, MarkJobSynced(h.db, job.ID))
			require.NoError(t, h.db.MarkReviewClosed(review.ID, true))
			incoming := PulledJob{
				UUID: *job.UUID, SourceMachineID: producer, GitRef: job.GitRef,
				Agent: "test", JobType: storage.JobTypeReview, Status: tc.status,
				EnqueuedAt: job.EnqueuedAt.Add(time.Hour), UpdatedAt: time.Now().Add(time.Hour),
			}
			switch tc.identity {
			case "same":
				incoming.CurrentReviewUUID = review.UUID
			case "different":
				incoming.CurrentReviewUUID = new(storagetest.TestUUID("replacement-review"))
			}
			changed, err := upsertPulledJob(h.db, incoming, h.repo.ID, nil)
			if tc.retry {
				require.ErrorIs(t, err, errReviewAttemptPending)
				assert.False(t, changed)
			} else {
				require.NoError(t, err)
				assert.True(t, changed)
			}
			pending, err := GetReviewsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			if tc.keep {
				require.Len(t, pending, 1)
				assert.Equal(t, *review.UUID, pending[0].UUID)
				assert.True(t, pending[0].Closed)
				assert.False(t, pending[0].MetadataOnly)
				if tc.retry {
					assert.Less(t, pending[0].JobEnqueuedAt.UnixMicro(), incoming.EnqueuedAt.UnixMicro())
				} else {
					assert.Equal(t, incoming.EnqueuedAt.UnixMicro(), pending[0].JobEnqueuedAt.UnixMicro())
				}
			} else {
				assert.Empty(t, pending, "an obsolete review must never upload under the new attempt")
				_, err := h.db.GetReviewByJobID(job.ID)
				assert.ErrorIs(t, err, sql.ErrNoRows)
			}
		})
	}
}
