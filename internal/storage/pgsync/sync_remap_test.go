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

func TestPatchIDSyncRoundTrip(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	machineID, err := db.GetMachineID()
	require.NoError(t, err, "GetMachineID failed")

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err, "GetOrCreateRepo failed")
	commit, err := db.GetOrCreateCommit(
		repo.ID, "patchid-sync-sha", "Author", "Subject", time.Now(),
	)
	require.NoError(t, err, "GetOrCreateCommit failed")

	// Enqueue a job with a patch_id
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "patchid-sync-sha",
		Agent:    "test",
		PatchID:  "deadbeef9999",
	})
	require.NoError(t, err, "EnqueueJob failed")

	// Complete the job so it becomes sync-eligible
	_, err = db.ClaimJob("worker-sync")
	require.NoError(t, err, "ClaimJob: %v")

	err = testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output")
	require.NoError(t, err, "CompleteJob: %v")

	// Verify patch_id appears in GetJobsToSync
	syncJobs, err := GetJobsToSync(db, machineID, 100)
	require.NoError(t, err, "GetJobsToSync: %v")

	var found *SyncableJob
	for i := range syncJobs {
		if syncJobs[i].ID == job.ID {
			found = &syncJobs[i]
			break
		}
	}
	assert.NotNil(t, found)
	assert.Equal(t, "deadbeef9999", found.PatchID)

	// Simulate pull: upsert back into a fresh DB via UpsertPulledJob
	db2 := testutil.OpenTestDB(t)

	repo2, err := db2.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err, "db2 GetOrCreateRepo: %v")

	commitID2 := int64(0)
	if found.CommitSHA != "" {
		c, err := db2.GetOrCreateCommit(
			repo2.ID, found.CommitSHA,
			found.CommitAuthor, found.CommitSubject, found.CommitTimestamp,
		)
		require.NoError(t, err, "db2 GetOrCreateCommit: %v")

		commitID2 = c.ID
	}

	pulledJob := PulledJob{
		UUID:            found.UUID,
		RepoIdentity:    found.RepoIdentity,
		GitRef:          found.GitRef,
		Agent:           found.Agent,
		Model:           found.Model,
		Reasoning:       found.Reasoning,
		JobType:         found.JobType,
		ReviewType:      found.ReviewType,
		PatchID:         found.PatchID,
		Status:          found.Status,
		Agentic:         found.Agentic,
		EnqueuedAt:      found.EnqueuedAt,
		StartedAt:       found.StartedAt,
		FinishedAt:      found.FinishedAt,
		Prompt:          found.Prompt,
		DiffContent:     found.DiffContent,
		Error:           found.Error,
		SourceMachineID: found.SourceMachineID,
		UpdatedAt:       found.UpdatedAt,
	}

	cid := &commitID2
	err = UpsertPulledJob(db2, pulledJob, repo2.ID, cid)
	require.NoError(t, err, "UpsertPulledJob: %v")

	// Verify patch_id survived the round trip
	var patchIDVal sql.NullString
	err = db2.QueryRowContext(t.Context(),
		`SELECT patch_id FROM review_jobs WHERE uuid = ?`, found.UUID,
	).Scan(&patchIDVal)
	require.NoError(t, err, "query patch_id in db2: %v")

	assert.False(t, !patchIDVal.Valid || patchIDVal.String != "deadbeef9999")
}

func TestRemapTriggersResync(t *testing.T) {
	t.Parallel()
	// After remapping a synced job, updated_at should exceed synced_at,
	// causing GetJobsToSync to include it again.
	db := testutil.OpenTestDB(t)

	machineID, err := db.GetMachineID()
	require.NoError(t, err, "GetMachineID: %v")

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err, "GetOrCreateRepo: %v")

	commit, err := db.GetOrCreateCommit(
		repo.ID, "resync-oldsha", "Author", "Subject", time.Now(),
	)
	require.NoError(t, err, "GetOrCreateCommit: %v")

	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "resync-oldsha",
		Agent:    "test",
		PatchID:  "patchRESYNC",
	})
	require.NoError(t, err, "EnqueueJob: %v")

	// Complete and mark synced
	_, err = db.ClaimJob("worker-resync")
	require.NoError(t, err, "ClaimJob: %v")

	err = testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "output")
	require.NoError(t, err, "CompleteJob: %v")

	// Set synced_at to a past time so remap's updated_at is guaranteed later
	pastTime := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET synced_at = ?, updated_at = ? WHERE id = ?`,
		pastTime, pastTime, job.ID,
	)
	require.NoError(t, err, "set synced_at: %v")

	// Verify job is NOT returned by GetJobsToSync (updated_at == synced_at)
	preJobs, err := GetJobsToSync(db, machineID, 100)
	require.NoError(t, err, "GetJobsToSync (pre): %v")

	for _, j := range preJobs {
		assert.NotEqual(t, j.ID, job.ID)
	}

	// Remap the job — this sets updated_at to time.Now() which is after pastTime
	newCommit := storagetest.CreateCommit(t, db, repo.ID, "resync-newsha")
	n, err := db.RemapJobGitRef(
		repo.ID, "resync-oldsha", "resync-newsha",
		"patchRESYNC", newCommit.ID,
	)
	require.NoError(t, err, "RemapJobGitRef: %v")

	assert.Equal(t, 1, n)

	// Now GetJobsToSync should include it again
	postJobs, err := GetJobsToSync(db, machineID, 100)
	require.NoError(t, err, "GetJobsToSync (post): %v")

	found := false
	for _, j := range postJobs {
		if j.ID == job.ID {
			found = true
			assert.Equal(t, "resync-newsha", j.GitRef)
			break
		}
	}
	assert.True(t, found)
}

func TestMovingAReviewKeepsItsCommentsSyncable(t *testing.T) {
	t.Parallel()
	for name, imported := range map[string]bool{"made here": false, "made on another computer": true} {
		t.Run(name, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("old-sha")
			if imported {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`,
					storagetest.TestUUID("other-computer"), job.ID)
				require.NoError(t, err)
			}
			require.NoError(t, MarkJobSynced(h.db, job.ID))

			moved, _, err := h.db.RemapJob(h.repo.ID, "old-sha", "new-sha", "", "author", "subject", time.Now())
			require.NoError(t, err)
			require.Equal(t, 1, moved)

			jobs, err := GetJobsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			if !imported {
				require.Len(t, jobs, 1, "the new commit must be sent")
				assert.Equal(t, "new-sha", jobs[0].GitRef)
				require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{NewJobSyncMark(jobs[0])}))
			} else {
				assert.Empty(t, jobs, "only its own computer sends it")
			}
			_, err = h.db.AddCommentToJob(job.ID, "alice", "synthetic comment")
			require.NoError(t, err)
			comments, err := GetCommentsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			assert.Len(t, comments, 1)
		})
	}
}

func TestUpsertPulledJobPreservesLocalRebaseAndTracksOwnerCommitSeparately(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	_, err := h.db.GetMachineID()
	require.NoError(t, err)
	owner := uuid.New()
	enqueued := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	commitA, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-orig-a", "Alice", "Feature", enqueued)
	require.NoError(t, err)

	jobUUID := uuid.New()
	pull := PulledJob{
		UUID:            jobUUID,
		RepoIdentity:    h.repo.Identity,
		CommitSHA:       "sha-orig-a",
		GitRef:          "sha-orig-a",
		PatchID:         "patch-1",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          string(storage.JobStatusDone),
		EnqueuedAt:      enqueued,
		UpdatedAt:       enqueued,
		SourceMachineID: owner,
	}
	require.NoError(t, UpsertPulledJob(h.db, pull, h.repo.ID, &commitA.ID))

	var jobID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, jobUUID).Scan(&jobID))

	// Peer rebases locally A -> B.
	remapped, running, err := h.db.RemapJob(h.repo.ID, "sha-orig-a", "sha-local-b", "patch-1", "Alice", "Feature", enqueued)
	require.NoError(t, err)
	require.Equal(t, 1, remapped)
	require.Empty(t, running)

	// Owner moves A -> C and peer pulls C (same attempt, same patch).
	// Peer keeps local override B in git_ref/commit_id while updating
	// owner_git_ref/owner_commit_id to C.
	commitC, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-owner-c", "Alice", "Feature", enqueued)
	require.NoError(t, err)
	pullC := pull
	pullC.CommitSHA = "sha-owner-c"
	pullC.GitRef = "sha-owner-c"
	pullC.Branch = "feat/owner-branch"
	pullC.UpdatedAt = enqueued.Add(time.Minute)
	changed, err := upsertPulledJob(h.db, pullC, h.repo.ID, &commitC.ID)
	require.NoError(t, err)
	assert.True(changed)

	var gitRef, ownerGitRef, branch string
	var commitID, ownerCommitID sql.NullInt64
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, commit_id, COALESCE(owner_git_ref, ''), owner_commit_id, COALESCE(branch, '') FROM review_jobs WHERE id = ?`, jobID).
		Scan(&gitRef, &commitID, &ownerGitRef, &ownerCommitID, &branch))
	assert.Equal("sha-local-b", gitRef, "local lookup must stay on peer's rebased commit B")
	assert.Equal("sha-owner-c", ownerGitRef, "owner commit mapping must advance to owner's C")
	require.True(t, ownerCommitID.Valid)
	assert.Equal(commitC.ID, ownerCommitID.Int64)
	assert.Equal("feat/owner-branch", branch)

	// Even if jobsToSync is queried with the owner's machine ID after clearing
	// synced_at, it must read the owner's commit C — never the peer's local B.
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = NULL WHERE id = ?`, jobID)
	require.NoError(t, err)
	ownerJobs, err := GetJobsToSync(h.db, owner, 10)
	require.NoError(t, err)
	require.Len(t, ownerJobs, 1)
	assert.Equal("sha-owner-c", ownerJobs[0].GitRef)
	assert.Equal("sha-owner-c", ownerJobs[0].CommitSHA)
	require.NotNil(t, ownerJobs[0].CommitID)
	assert.Equal(commitC.ID, *ownerJobs[0].CommitID)

	// Replaying C again must be a no-op.
	changed, err = upsertPulledJob(h.db, pullC, h.repo.ID, &commitC.ID)
	require.NoError(t, err)
	assert.False(changed)

	// If owner converges onto B, the local override clears cleanly.
	commitB, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-local-b", "Alice", "Feature", enqueued)
	require.NoError(t, err)
	pullConverged := pullC
	pullConverged.CommitSHA = "sha-local-b"
	pullConverged.GitRef = "sha-local-b"
	pullConverged.UpdatedAt = enqueued.Add(2 * time.Minute)
	changed, err = upsertPulledJob(h.db, pullConverged, h.repo.ID, &commitB.ID)
	require.NoError(t, err)
	assert.True(changed)

	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, COALESCE(owner_git_ref, ''), owner_commit_id FROM review_jobs WHERE id = ?`, jobID).
		Scan(&gitRef, &ownerGitRef, &ownerCommitID))
	assert.Equal("sha-local-b", gitRef)
	assert.Empty(ownerGitRef)
	assert.False(ownerCommitID.Valid)
}

func TestUpsertPulledJobClearsLocalOverrideOnPatchChangeOrNewerAttempt(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	_, err := h.db.GetMachineID()
	require.NoError(t, err)
	owner := uuid.New()
	enqueued := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	setupPeerRemap := func(t *testing.T, origSHA, localSHA, patchID string) (uuid.UUID, int64, PulledJob) {
		t.Helper()
		commitOrig, err := h.db.GetOrCreateCommit(h.repo.ID, origSHA, "Alice", "Commit", enqueued)
		require.NoError(t, err)
		u := uuid.New()
		p := PulledJob{
			UUID:            u,
			RepoIdentity:    h.repo.Identity,
			CommitSHA:       origSHA,
			GitRef:          origSHA,
			PatchID:         patchID,
			Agent:           "test",
			JobType:         storage.JobTypeReview,
			Status:          string(storage.JobStatusDone),
			EnqueuedAt:      enqueued,
			UpdatedAt:       enqueued,
			SourceMachineID: owner,
		}
		require.NoError(t, UpsertPulledJob(h.db, p, h.repo.ID, &commitOrig.ID))
		n, _, err := h.db.RemapJob(h.repo.ID, origSHA, localSHA, patchID, "Alice", "Commit", enqueued)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		var id int64
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, u).Scan(&id))
		return u, id, p
	}

	t.Run("different patch replaces local override", func(t *testing.T) {
		_, id, p := setupPeerRemap(t, "sha-patch-a", "sha-patch-b", "patch-old")
		commitNew, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-patch-c", "Alice", "Changed", enqueued)
		require.NoError(t, err)
		p.CommitSHA = "sha-patch-c"
		p.GitRef = "sha-patch-c"
		p.PatchID = "patch-new"
		p.UpdatedAt = enqueued.Add(time.Minute)
		changed, err := upsertPulledJob(h.db, p, h.repo.ID, &commitNew.ID)
		require.NoError(t, err)
		assert.True(changed)

		var gitRef, ownerGitRef string
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT git_ref, COALESCE(owner_git_ref, '') FROM review_jobs WHERE id = ?`, id).Scan(&gitRef, &ownerGitRef))
		assert.Equal("sha-patch-c", gitRef)
		assert.Empty(ownerGitRef)
	})

	t.Run("newer attempt replaces local override", func(t *testing.T) {
		_, id, p := setupPeerRemap(t, "sha-rerun-a", "sha-rerun-b", "patch-same")
		commitD, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-rerun-d", "Alice", "Rerun", enqueued.Add(time.Minute))
		require.NoError(t, err)
		p.CommitSHA = "sha-rerun-d"
		p.GitRef = "sha-rerun-d"
		p.EnqueuedAt = enqueued.Add(time.Minute)
		p.UpdatedAt = enqueued.Add(time.Minute)
		changed, err := upsertPulledJob(h.db, p, h.repo.ID, &commitD.ID)
		require.NoError(t, err)
		assert.True(changed)

		var gitRef, ownerGitRef string
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT git_ref, COALESCE(owner_git_ref, '') FROM review_jobs WHERE id = ?`, id).Scan(&gitRef, &ownerGitRef))
		assert.Equal("sha-rerun-d", gitRef)
		assert.Empty(ownerGitRef)
	})
}

func TestUpdateJobBranchSyncAndAppliedStatusPreservation(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	localMachine, err := h.db.GetMachineID()
	require.NoError(t, err)
	peerMachine := uuid.New()

	// Owner job: backfilling branch clears synced_at so the owner uploads it.
	ownerCommit, err := h.db.GetOrCreateCommit(h.repo.ID, "sha-branch-owner", "Alice", "Owner", time.Now().UTC())
	require.NoError(t, err)
	ownerJob, err := h.db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   h.repo.ID,
		CommitID: ownerCommit.ID,
		GitRef:   "sha-branch-owner",
		Agent:    "test",
	})
	require.NoError(t, err)
	_, err = h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET status = 'done', source_machine_id = ?, synced_at = '2026-06-01 10:00:00' WHERE id = ?`,
		localMachine, ownerJob.ID)
	require.NoError(t, err)

	affected, err := h.db.UpdateJobBranch(ownerJob.ID, "feat/synced-branch")
	require.NoError(t, err)
	assert.Equal(int64(1), affected)

	pending, err := GetJobsToSync(h.db, localMachine, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(ownerJob.ID, pending[0].ID)
	assert.Equal("feat/synced-branch", pending[0].Branch)

	// MarkJobsSynced must refuse to mark a snapshot whose branch changed since read.
	staleMark := NewJobSyncMark(pending[0])
	staleMark.Branch = ""
	require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{staleMark}))
	stillPending, err := GetJobsToSync(h.db, localMachine, 10)
	require.NoError(t, err)
	assert.Len(stillPending, 1)

	require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{NewJobSyncMark(pending[0])}))
	afterMark, err := GetJobsToSync(h.db, localMachine, 10)
	require.NoError(t, err)
	assert.Empty(afterMark)

	// Peer job: backfilling branch locally must not clear synced_at, and same-attempt
	// branch updates from PostgreSQL must preserve local applied/rebased fix states.
	for _, localState := range []storage.JobStatus{storage.JobStatusApplied, storage.JobStatusRebased} {
		t.Run("preserve_"+string(localState), func(t *testing.T) {
			enqueued := time.Now().UTC().Truncate(time.Second)
			fixUUID := uuid.New()
			fixPull := PulledJob{
				UUID:            fixUUID,
				RepoIdentity:    h.repo.Identity,
				GitRef:          "fix-sha-" + string(localState),
				Agent:           "test",
				JobType:         storage.JobTypeFix,
				Status:          string(storage.JobStatusDone),
				EnqueuedAt:      enqueued,
				UpdatedAt:       enqueued,
				SourceMachineID: peerMachine,
			}
			require.NoError(t, UpsertPulledJob(h.db, fixPull, h.repo.ID, nil))
			var fixID int64
			require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, fixUUID).Scan(&fixID))
			_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET status = ? WHERE id = ?`, string(localState), fixID)
			require.NoError(t, err)

			// Same-second branch backfill arrives with status=done.
			fixPull.Branch = "feat/fix-same-second"
			changed, err := upsertPulledJob(h.db, fixPull, h.repo.ID, nil)
			require.NoError(t, err)
			assert.True(changed)

			gotJob, err := h.db.GetJobByID(fixID)
			require.NoError(t, err)
			assert.Equal(localState, gotJob.Status)
			assert.Equal("feat/fix-same-second", gotJob.Branch)

			// Later-second metadata update arrives with empty branch and status=done:
			// both local fix state and non-empty branch must be preserved.
			fixPull.Branch = ""
			fixPull.TokenUsage = `{"input_tokens":100}`
			fixPull.UpdatedAt = enqueued.Add(2 * time.Second)
			changed, err = upsertPulledJob(h.db, fixPull, h.repo.ID, nil)
			require.NoError(t, err)
			assert.True(changed)

			gotJob, err = h.db.GetJobByID(fixID)
			require.NoError(t, err)
			assert.Equal(localState, gotJob.Status)
			assert.Equal("feat/fix-same-second", gotJob.Branch)
		})
	}
}
