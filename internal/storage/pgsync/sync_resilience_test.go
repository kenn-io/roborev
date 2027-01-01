package pgsync

import (
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestReviewCloseStateTimestampMonotonicOnLaggingClock(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("lagging-clock-sha")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	// Simulate pulling a close from another machine whose clock is 1 hour ahead.
	futureClose := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	peerID := storagetest.TestUUID("fast-clock-peer")
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &futureClose,
		ClosedUpdatedByMachineID: &peerID,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerID,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                futureClose,
	})
	require.NoError(t, err)
	assert.True(changed)

	// Reopening locally with a behind clock must advance closed_updated_at past
	// the pulled future timestamp so the local reopen wins on sync.
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, false))

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.False(pending[0].Closed)
	require.NotNil(t, pending[0].ClosedUpdatedAt)
	assert.True(pending[0].ClosedUpdatedAt.After(futureClose),
		"expected %v > %v", pending[0].ClosedUpdatedAt, futureClose)
	require.NotNil(t, pending[0].ClosedUpdatedByMachineID)
	assert.Equal(h.machineID, *pending[0].ClosedUpdatedByMachineID)
}

func TestUpsertPulledReviewOrdersCloseStateByTimestampAndMachineID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("close-lww-sha")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	peerLow := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	peerHigh := uuid.MustParse("00000000-0000-4000-8000-000000000002")

	// Start with a synced reopen at t2.
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   false,
		ClosedUpdatedAt:          &t2,
		ClosedUpdatedByMachineID: &peerLow,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerLow,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2,
	})
	require.NoError(t, err)
	assert.True(changed)

	// A late-arriving older close at t1 must NOT revert the t2 reopen, even if
	// its server updated_at is later.
	_, err = upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &t1,
		ClosedUpdatedByMachineID: &peerHigh,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerHigh,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2.Add(5 * time.Minute),
	})
	require.NoError(t, err)
	stored, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.False(stored.Closed, "older close must not undo newer reopen")

	// At the exact same microsecond t2, the higher machine ID deterministically wins.
	changed, err = upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &t2,
		ClosedUpdatedByMachineID: &peerHigh,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerHigh,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2,
	})
	require.NoError(t, err)
	assert.True(changed)
	stored, err = h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(stored.Closed, "tie at same microsecond must break by machine ID")
}

func TestClearAllSyncedAtQueuesImportedHistoryForPush(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	otherMachine := storagetest.TestUUID("retired-machine")
	now := time.Now().UTC().Truncate(time.Microsecond)
	jobUUID := storagetest.TestUUID("retired-job")
	reviewUUID := storagetest.TestUUID("retired-review")
	respUUID := storagetest.TestUUID("retired-comment")
	commit := storagetest.CreateCommit(t, h.db, h.repo.ID, "retired-sha")

	require.NoError(t, UpsertPulledJob(h.db, PulledJob{
		UUID:            jobUUID,
		GitRef:          "retired-sha",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          string(storage.JobStatusDone),
		EnqueuedAt:      now,
		FinishedAt:      &now,
		SourceMachineID: otherMachine,
		UpdatedAt:       now,
	}, h.repo.ID, &commit.ID))
	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		UUID:               reviewUUID,
		JobUUID:            jobUUID,
		Agent:              "test",
		JobEnqueuedAt:      now,
		JobSourceMachineID: otherMachine,
		Closed:             true,
		ClosedUpdatedAt:    &now,
		StructuredOutput:   testutil.ReviewFixtureJSON("Retired machine review."),
		UpdatedByMachineID: otherMachine,
		CreatedAt:          now,
		UpdatedAt:          now,
	}))
	require.NoError(t, UpsertPulledResponse(h.db, PulledResponse{
		UUID:            respUUID,
		JobUUID:         jobUUID,
		Responder:       "alice",
		Response:        "Retired machine comment",
		Source:          storage.ResponseSourceLocal,
		SourceMachineID: otherMachine,
		CreatedAt:       now,
	}))
	expDef := storage.SyncableExperimentDefinition{
		ExperimentID:    "retired-exp",
		DefinitionHash:  "def-hash",
		DefinitionJSON:  `{"ratio":0.5}`,
		FirstSeenAt:     now,
		SourceMachineID: otherMachine,
	}
	require.NoError(t, h.db.UpsertPulledExperimentDefinition(t.Context(), expDef))
	s, err := newPullSession(t.Context(), h.db)
	require.NoError(t, err)
	defer s.close()
	require.NoError(t, s.begin(t.Context(), false))
	require.NoError(t, s.upsertPulledExperimentAssignment(t.Context(), storage.SyncableExperimentAssignment{
		ReviewUnitKind:      storage.ReviewUnitJob,
		ReviewUnitUUID:      jobUUID,
		ExperimentID:        expDef.ExperimentID,
		Arm:                 "experiment",
		SubjectHash:         "subj",
		EffectiveConfigHash: "cfg",
		EffectiveConfigJSON: `{"agent":"test"}`,
		AssignedAt:          now,
		SourceMachineID:     otherMachine,
	}))
	require.NoError(t, s.commit(t.Context()))

	// Steady-state: nothing pending to push for imported rows.
	jobs, err := GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(jobs)
	reviews, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(reviews)
	comments, err := GetCommentsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(comments)

	// Switching to a new PostgreSQL database clears synced_at on every table.
	require.NoError(t, ClearAllSyncedAt(h.db))

	jobs, err = GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(jobUUID, jobs[0].UUID)
	assert.Equal(otherMachine, jobs[0].SourceMachineID)

	require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{NewJobSyncMark(jobs[0])}))

	reviews, err = GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.Equal(reviewUUID, reviews[0].UUID)
	assert.Equal(otherMachine, reviews[0].UpdatedByMachineID)
	assert.False(reviews[0].MetadataOnly)
	assert.True(reviews[0].Closed)

	comments, err = GetCommentsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(respUUID, comments[0].UUID)
	assert.Equal(otherMachine, comments[0].SourceMachineID)

	defs, err := h.db.GetExperimentDefinitionsToSync(h.machineID)
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(expDef.ExperimentID, defs[0].ExperimentID)

	assignments, err := h.db.GetExperimentAssignmentsToSync(t.Context(), h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, assignments, 1)
	assert.Equal(jobUUID, assignments[0].ReviewUnitUUID)
	assert.Equal(otherMachine, assignments[0].SourceMachineID)
}

func TestUpsertPulledJobPreservesLocalRebaseForSameAttemptAndPatch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	otherMachine := storagetest.TestUUID("creator-machine")
	now := time.Now().UTC().Truncate(time.Microsecond)
	jobUUID := storagetest.TestUUID("rebased-foreign-job")
	oldCommit := storagetest.CreateCommit(t, h.db, h.repo.ID, "old-sha")

	pulled := PulledJob{
		UUID:            jobUUID,
		GitRef:          "old-sha",
		PatchID:         "patch-same",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          string(storage.JobStatusDone),
		EnqueuedAt:      now,
		FinishedAt:      &now,
		SourceMachineID: otherMachine,
		UpdatedAt:       now,
	}
	require.NoError(t, UpsertPulledJob(h.db, pulled, h.repo.ID, &oldCommit.ID))

	remapped, _, err := h.db.RemapJob(h.repo.ID, "old-sha", "new-sha", "patch-same", "Author", "Subject", now)
	require.NoError(t, err)
	require.Equal(t, 1, remapped)
	// Simulate a rebase happening minutes after the job was pulled so
	// updated_at is strictly after synced_at on the foreign job.
	_, err = h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET updated_at = ? WHERE uuid = ?`,
		now.Add(5*time.Minute).Format(time.RFC3339), jobUUID)
	require.NoError(t, err)

	// Re-pulling the same attempt with an updated token_usage must keep the
	// local rebased commit while still accepting the non-commit update.
	pulled.TokenUsage = `{"has_cost":true,"cost_usd":0.42}`
	pulled.UpdatedAt = now.Add(time.Minute)
	changed, err := upsertPulledJob(h.db, pulled, h.repo.ID, &oldCommit.ID)
	require.NoError(t, err)
	assert.True(changed)

	var gotRef, gotUsage string
	var gotCommitID sql.NullInt64
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, commit_id, COALESCE(token_usage, '') FROM review_jobs WHERE uuid = ?`, jobUUID,
	).Scan(&gotRef, &gotCommitID, &gotUsage))
	assert.Equal("new-sha", gotRef)
	assert.True(gotCommitID.Valid)
	assert.NotEqual(oldCommit.ID, gotCommitID.Int64)
	assert.Equal(`{"has_cost":true,"cost_usd":0.42}`, gotUsage)

	// A strictly newer attempt from the remote machine replaces the commit.
	newerCommit := storagetest.CreateCommit(t, h.db, h.repo.ID, "rerun-sha")
	pulled.GitRef = "rerun-sha"
	pulled.EnqueuedAt = now.Add(time.Hour)
	pulled.UpdatedAt = now.Add(time.Hour)
	changed, err = upsertPulledJob(h.db, pulled, h.repo.ID, &newerCommit.ID)
	require.NoError(t, err)
	assert.True(changed)

	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, commit_id FROM review_jobs WHERE uuid = ?`, jobUUID,
	).Scan(&gotRef, &gotCommitID))
	assert.Equal("rerun-sha", gotRef)
	assert.Equal(newerCommit.ID, gotCommitID.Int64)
}

func TestUpsertPulledJobPreservesRawPromptOnSameAttemptUpdate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	rawPrompt := "raw\x00prompt\xffbytes"
	rawDiff := "diff\x00content\xfe"
	job := h.createCompletedJob("raw-prompt-sha")
	require.NoError(t, h.db.SaveJobPrompt(job.ID, rawPrompt))
	require.NoError(t, storage.SetJobContent(t.Context(), h.db, job.ID, "diff_content", rawDiff))
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	sanitizedPrompt := sanitizePostgresText(rawPrompt)
	sanitizedDiff := sanitizePostgresText(rawDiff)
	require.NotEqual(t, rawPrompt, sanitizedPrompt)
	require.NotEqual(t, rawDiff, sanitizedDiff)

	now := time.Now().UTC().Truncate(time.Microsecond)
	changed, err := upsertPulledJob(h.db, PulledJob{
		UUID:            *job.UUID,
		GitRef:          job.GitRef,
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          string(storage.JobStatusDone),
		EnqueuedAt:      storedJobEnqueuedAt(t, h.db, job.ID),
		FinishedAt:      &now,
		Prompt:          sanitizedPrompt,
		DiffContent:     &sanitizedDiff,
		TokenUsage:      `{"has_cost":true,"cost_usd":1.25}`,
		SourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		UpdatedAt:       now,
	}, h.repo.ID, job.CommitID)
	require.NoError(t, err)
	assert.True(changed)

	got, err := h.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(`{"has_cost":true,"cost_usd":1.25}`, got.TokenUsage)
	assert.Equal(rawPrompt, got.Prompt, "same-attempt update must not overwrite raw SQLite prompt with sanitized copy")
	require.NotNil(t, got.DiffContent)
	assert.Equal(rawDiff, *got.DiffContent, "same-attempt update must not overwrite raw SQLite diff with sanitized copy")
}

func TestUpsertPulledReviewDoesNotStrandUnsyncedImportedClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	otherMachine := storagetest.TestUUID("retired-closer")
	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	jobUUID := storagetest.TestUUID("imported-close-job")
	reviewUUID := storagetest.TestUUID("imported-close-review")
	commit := storagetest.CreateCommit(t, h.db, h.repo.ID, "imported-close-sha")

	require.NoError(t, UpsertPulledJob(h.db, PulledJob{
		UUID: jobUUID, GitRef: "imported-close-sha", Agent: "test", JobType: storage.JobTypeReview,
		Status: string(storage.JobStatusDone), EnqueuedAt: t1, FinishedAt: &t1,
		SourceMachineID: otherMachine, UpdatedAt: t1,
	}, h.repo.ID, &commit.ID))
	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		UUID: reviewUUID, JobUUID: jobUUID, Agent: "test",
		JobEnqueuedAt: t1, JobSourceMachineID: otherMachine,
		Closed: true, ClosedUpdatedAt: &t2, ClosedUpdatedByMachineID: &otherMachine,
		StructuredOutput:   testutil.ReviewFixtureJSON("Imported review."),
		UpdatedByMachineID: otherMachine, CreatedAt: t1, UpdatedAt: t2,
	}))

	// Simulate target switch where this imported review has not been pushed yet
	// (e.g. beyond the manual 500-item batch limit) when Pull runs.
	require.NoError(t, ClearAllSyncedAt(h.db))
	var jobID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, jobUUID).Scan(&jobID))
	require.NoError(t, MarkJobSynced(h.db, jobID))

	// Pull an older open version from the target DB; must NOT stamp synced_at
	// and strand the newer imported close locally.
	peer := storagetest.TestUUID("target-peer")
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID: reviewUUID, JobUUID: jobUUID, Agent: "test",
		JobEnqueuedAt: t1, JobSourceMachineID: otherMachine,
		Closed: false, ClosedUpdatedAt: &t1, ClosedUpdatedByMachineID: &peer,
		StructuredOutput:   testutil.ReviewFixtureJSON("Imported review."),
		UpdatedByMachineID: peer, CreatedAt: t1, UpdatedAt: t2.Add(time.Minute),
	})
	require.NoError(t, err)
	assert.False(changed)

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "newer imported close must remain queued for push")
	assert.True(pending[0].Closed)
}
