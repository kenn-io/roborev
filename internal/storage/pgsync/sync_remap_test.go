package pgsync

import (
	"database/sql"
	"testing"
	"time"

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

func TestUpsertPulledJobPreservesLocalRebaseForSameAttemptAndPatch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	owner := storagetest.TestUUID("owner-machine")
	enqueued := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	jobUUID := storagetest.TestUUID("rebased-foreign-job")
	origCommit := storagetest.CreateCommit(t, h.db, h.repo.ID, "sha-orig")

	pulled := PulledJob{
		UUID:            jobUUID,
		RepoIdentity:    h.repo.Identity,
		CommitSHA:       "sha-orig",
		GitRef:          "sha-orig",
		PatchID:         "patch-abc",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          "done",
		EnqueuedAt:      enqueued,
		UpdatedAt:       enqueued,
		SourceMachineID: owner,
	}
	require.NoError(t, UpsertPulledJob(h.db, pulled, h.repo.ID, &origCommit.ID))

	// Locally rebase the imported job on this machine.
	moved, _, err := h.db.RemapJob(h.repo.ID, "sha-orig", "sha-local-rebased", "patch-abc", "Alice", "Rebased", enqueued.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	var localCommitID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT commit_id FROM review_jobs WHERE uuid = ?`, jobUUID).Scan(&localCommitID))
	require.NotEqual(t, origCommit.ID, localCommitID)

	// Unchanged replay with the same server timestamp is a no-op and keeps the local rebase.
	changed, err := upsertPulledJob(h.db, pulled, h.repo.ID, &origCommit.ID)
	require.NoError(t, err)
	assert.False(changed, "unchanged replay after local rebase must not report a pull change")

	// A prompt-only server correction with a newer server timestamp (even if older
	// than local wall clock) still applies while keeping the local rebase.
	promptFix := pulled
	promptFix.Prompt = "corrected prompt"
	promptFix.UpdatedAt = enqueued.Add(2 * time.Minute)
	changed, err = upsertPulledJob(h.db, promptFix, h.repo.ID, &origCommit.ID)
	require.NoError(t, err)
	assert.True(changed)
	var jobID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, jobUUID).Scan(&jobID))
	reloaded, err := h.db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal("corrected prompt", reloaded.Prompt)
	assert.Equal("sha-local-rebased", reloaded.GitRef)

	// Same-attempt metadata update (token_usage) applies while keeping the local rebase.
	withCost := promptFix
	withCost.TokenUsage = `{"cost_usd":1.25,"has_cost":true}`
	withCost.UpdatedAt = enqueued.Add(3 * time.Minute)
	changed, err = upsertPulledJob(h.db, withCost, h.repo.ID, &origCommit.ID)
	require.NoError(t, err)
	assert.True(changed)

	var gotRef, gotCost string
	var gotCommitID int64
	var gotRemapped bool
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, commit_id, COALESCE(token_usage, ''), remapped_locally FROM review_jobs WHERE uuid = ?`, jobUUID).
		Scan(&gotRef, &gotCommitID, &gotCost, &gotRemapped))
	assert.Equal("sha-local-rebased", gotRef)
	assert.Equal(localCommitID, gotCommitID)
	assert.JSONEq(withCost.TokenUsage, gotCost)
	assert.True(gotRemapped)

	// A newer attempt from the owner replaces the local rebase and clears remapped_locally.
	rerunCommit := storagetest.CreateCommit(t, h.db, h.repo.ID, "sha-rerun")
	rerun := withCost
	rerun.GitRef = "sha-rerun"
	rerun.CommitSHA = "sha-rerun"
	rerun.EnqueuedAt = enqueued.Add(10 * time.Minute)
	rerun.UpdatedAt = enqueued.Add(10 * time.Minute)
	changed, err = upsertPulledJob(h.db, rerun, h.repo.ID, &rerunCommit.ID)
	require.NoError(t, err)
	assert.True(changed)

	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT git_ref, commit_id, remapped_locally FROM review_jobs WHERE uuid = ?`, jobUUID).
		Scan(&gotRef, &gotCommitID, &gotRemapped))
	assert.Equal("sha-rerun", gotRef)
	assert.Equal(rerunCommit.ID, gotCommitID)
	assert.False(gotRemapped)
}

func TestUpdateJobBranchMarksOwnedJobForSync(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	// Owned job with empty branch: UpdateJobBranch marks it pending for sync.
	owned := h.createCompletedJob("branch-owned-sha")
	_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = NULL WHERE id = ?`, owned.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, owned.ID))

	pending, err := GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(pending)

	affected, err := h.db.UpdateJobBranch(owned.ID, "feat/backfilled")
	require.NoError(t, err)
	assert.Equal(int64(1), affected)

	pending, err = GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal("feat/backfilled", pending[0].Branch)

	// Concurrent branch backfill must prevent a stale empty-branch snapshot from marking synced.
	staleMark := NewJobSyncMark(pending[0])
	staleMark.Branch = ""
	require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{staleMark}))
	stillPending, err := GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Len(stillPending, 1)

	// Imported job with empty branch: UpdateJobBranch keeps synced_at intact
	// and a subsequent same-attempt pull with empty branch preserves it.
	owner := storagetest.TestUUID("branch-remote-owner")
	enqueued := time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC)
	foreignUUID := storagetest.TestUUID("branch-foreign-job")
	pulled := PulledJob{
		UUID:            foreignUUID,
		RepoIdentity:    h.repo.Identity,
		GitRef:          "branch-foreign-sha",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          "done",
		EnqueuedAt:      enqueued,
		UpdatedAt:       enqueued,
		SourceMachineID: owner,
	}
	require.NoError(t, UpsertPulledJob(h.db, pulled, h.repo.ID, nil))
	var foreignID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, foreignUUID).Scan(&foreignID))

	affected, err = h.db.UpdateJobBranch(foreignID, "feat/local-branch")
	require.NoError(t, err)
	assert.Equal(int64(1), affected)

	pulled.TokenUsage = `{"cost_usd":0.5,"has_cost":true}`
	pulled.UpdatedAt = enqueued.Add(time.Minute)
	changed, err := upsertPulledJob(h.db, pulled, h.repo.ID, nil)
	require.NoError(t, err)
	assert.True(changed)

	var gotBranch string
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT COALESCE(branch, '') FROM review_jobs WHERE id = ?`, foreignID).Scan(&gotBranch))
	assert.Equal("feat/local-branch", gotBranch, "empty incoming branch must not erase local branch on same-attempt pull")

	// Same-attempt branch backfill from the owner must apply to locally
	// applied/rebased fix jobs without downgrading their local status to done.
	for _, localState := range []storage.JobStatus{storage.JobStatusApplied, storage.JobStatusRebased} {
		t.Run("preserves_"+string(localState), func(t *testing.T) {
			fixUUID := storagetest.TestUUID("fix-" + string(localState))
			fixPull := PulledJob{
				UUID:            fixUUID,
				RepoIdentity:    h.repo.Identity,
				GitRef:          "fix-sha-" + string(localState),
				Agent:           "test",
				JobType:         storage.JobTypeFix,
				Status:          string(storage.JobStatusDone),
				EnqueuedAt:      enqueued,
				UpdatedAt:       enqueued,
				SourceMachineID: owner,
			}
			require.NoError(t, UpsertPulledJob(h.db, fixPull, h.repo.ID, nil))
			var fixID int64
			require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, fixUUID).Scan(&fixID))
			if localState == storage.JobStatusApplied {
				require.NoError(t, h.db.MarkJobApplied(fixID))
			} else {
				require.NoError(t, h.db.MarkJobRebased(fixID))
			}

			// Branch backfill arrives both in a later second and with status=done.
			fixPull.Branch = "feat/fix-branch"
			fixPull.UpdatedAt = time.Now().UTC().Add(2 * time.Second)
			changed, err := upsertPulledJob(h.db, fixPull, h.repo.ID, nil)
			require.NoError(t, err)
			assert.True(changed)

			gotJob, err := h.db.GetJobByID(fixID)
			require.NoError(t, err)
			assert.Equal(localState, gotJob.Status, "same-attempt metadata backfill must not reset local fix status")
			assert.Equal("feat/fix-branch", gotJob.Branch)
		})
	}
}
