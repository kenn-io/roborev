package pgsync

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func mustMarshalDoc(t *testing.T, doc structuredreview.Document) jsontext.Value {
	t.Helper()
	raw, err := doc.MarshalJSON()
	require.NoError(t, err)
	return jsontext.Value(raw)
}

func TestServerSwitchKeepsAutomaticPushLocalAndPreviewsOtherMachines(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "target-switch-preview")
	localMachine, err := db.GetMachineID()
	require.NoError(t, err)
	peerA := storagetest.TestUUID("peer-machine-a")
	peerB := storagetest.TestUUID("peer-machine-b")
	now := time.Now().UTC()

	// Local machine's own job, review, and comment.
	localJob, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "local-sha", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, localJob.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, localJob.ID, "test", "local prompt", "local output"))
	_, err = db.AddCommentToJob(localJob.ID, "user", "local comment")
	require.NoError(t, err)

	// Cached rows pulled from two other machines.
	jobA := storagetest.TestUUID("peer-a-job")
	revA := storagetest.TestUUID("peer-a-review")
	respA := storagetest.TestUUID("peer-a-comment")
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID: jobA, RepoIdentity: repo.Identity, GitRef: "peer-a-sha", Agent: "test",
		JobType: "review", Status: "done", EnqueuedAt: now, SourceMachineID: peerA, UpdatedAt: now,
	}, repo.ID, nil))
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		UUID: revA, JobUUID: jobA, Agent: "test", Output: "peer a output",
		StructuredOutput: mustMarshalDoc(t, structuredreview.Document{
			Summary: "Clean", Verdict: structuredreview.VerdictPass, Findings: []structuredreview.Finding{},
		}),
		VerdictBool:        new(true),
		UpdatedByMachineID: peerA, CreatedAt: now, UpdatedAt: now,
		JobEnqueuedAt: now, JobSourceMachineID: peerA,
	}))
	require.NoError(t, UpsertPulledResponse(db, PulledResponse{
		UUID: respA, JobUUID: jobA, Responder: "peer-a", Response: "peer a note",
		SourceMachineID: peerA, CreatedAt: now, InsertedAt: now,
	}))

	jobB := storagetest.TestUUID("peer-b-job")
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID: jobB, RepoIdentity: repo.Identity, GitRef: "peer-b-sha", Agent: "test",
		JobType: "review", Status: "done", EnqueuedAt: now, SourceMachineID: peerB, UpdatedAt: now,
	}, repo.ID, nil))

	// Simulate switching to a new PostgreSQL server.
	require.NoError(t, ClearAllSyncedAt(db))

	// Normal automatic push queries only select this machine's own rows.
	autoJobs, err := GetJobsToSync(db, localMachine, 100)
	require.NoError(t, err)
	require.Len(t, autoJobs, 1)
	assert.Equal(t, localMachine, autoJobs[0].SourceMachineID)

	// Preview counts all cached rows from the two other machines.
	preview, err := GetCrossMachinePushPreview(t.Context(), db, localMachine)
	require.NoError(t, err)
	assert.Equal(t, 2, preview.OtherMachines)
	assert.Equal(t, 2, preview.Jobs)
	assert.Equal(t, 1, preview.Reviews)
	assert.Equal(t, 1, preview.Comments)
	assert.Equal(t, 4, preview.TotalRows())

	// Explicit cross-machine query includes both local and cached peer jobs.
	allJobs, err := jobsToSyncAllMachines(db, localMachine, 0, 100)
	require.NoError(t, err)
	assert.Len(t, allJobs, 3)
}

func TestCrossMachinePushPreviewCountsReviewOwnerAfterLocalCloseAndComment(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "preview-owner-count")
	localMachine, err := db.GetMachineID()
	require.NoError(t, err)
	peerA := storagetest.TestUUID("peer-review-owner")
	now := time.Now().UTC()

	// Peer A's job and review are already synced locally.
	jobA := storagetest.TestUUID("peer-owner-job")
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID: jobA, RepoIdentity: repo.Identity, GitRef: "owner111", Agent: "test",
		JobType: "review", Status: "done", EnqueuedAt: now, SourceMachineID: peerA, UpdatedAt: now,
	}, repo.ID, nil))
	revA := storagetest.TestUUID("peer-owner-rev")
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		UUID: revA, JobUUID: jobA, Agent: "test", Output: "ok",
		StructuredOutput:   mustMarshalDoc(t, structuredreview.Document{Summary: "ok", Verdict: structuredreview.VerdictPass}),
		UpdatedByMachineID: peerA, CreatedAt: now, UpdatedAt: now,
		JobEnqueuedAt: now, JobSourceMachineID: peerA,
	}))

	// Local machine closes and comments on Peer A's already-synced review.
	var localJobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, jobA).Scan(&localJobID))
	require.NoError(t, db.MarkReviewClosedByJobID(localJobID, true))
	_, err = db.AddCommentToJob(localJobID, "reviewer", "local comment on peer review")
	require.NoError(t, err)

	preview, err := GetCrossMachinePushPreview(t.Context(), db, localMachine)
	require.NoError(t, err)
	assert.Equal(t, 0, preview.Jobs)
	assert.Equal(t, 1, preview.Reviews)
	assert.Equal(t, 1, preview.Comments)
	assert.Equal(t, 2, preview.TotalRows())
	assert.Equal(t, 1, preview.OtherMachines, "must count the review owner rather than reporting 0 machines")
}

func TestJobsToSyncAllMachinesUsesOwnerCommitMappingAfterLocalRebase(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "push-all-owner-commit")
	localMachine, err := db.GetMachineID()
	require.NoError(t, err)
	peerA := storagetest.TestUUID("peer-owner-a")
	now := time.Now().UTC()

	const commitBSHA = "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
	commitA, err := db.GetOrCreateCommit(repo.ID, "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", "Author", "Commit A", now)
	require.NoError(t, err)

	jobA := storagetest.TestUUID("peer-rebased-job")
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID: jobA, RepoIdentity: repo.Identity, CommitSHA: commitA.SHA, GitRef: commitA.SHA,
		Agent: "test", JobType: "review", Status: "done", EnqueuedAt: now,
		SourceMachineID: peerA, UpdatedAt: now,
	}, repo.ID, &commitA.ID))

	// Locally rebase peer A's review onto commit B on this machine.
	remapped, _, err := db.RemapJob(repo.ID, commitA.SHA, commitBSHA, "patch-ab", "Author", "Commit B", now)
	require.NoError(t, err)
	require.Equal(t, 1, remapped)

	// Simulate server switch clearing synced_at, then inspect push-all selection.
	require.NoError(t, ClearAllSyncedAt(db))
	allJobs, err := jobsToSyncAllMachines(db, localMachine, 0, 100)
	require.NoError(t, err)
	require.Len(t, allJobs, 1)
	assert.Equal(t, commitA.SHA, allJobs[0].GitRef, "push-all must publish the owner's commit, not the peer's local rebase")
	assert.Equal(t, commitA.SHA, allJobs[0].CommitSHA)
	require.NotNil(t, allJobs[0].CommitID)
	assert.Equal(t, commitA.ID, *allJobs[0].CommitID)
}

func TestUpsertPulledReviewUnratedConversionClearsOldPassAndConvergesWithClockAhead(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "unrated-conversion-and-clock-ahead")
	ownerMachine := storagetest.TestUUID("owner-machine")
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	jobUUID := storagetest.TestUUID("job-unrated-conv")
	revUUID := storagetest.TestUUID("rev-unrated-conv")
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID: jobUUID, RepoIdentity: repo.Identity, GitRef: "abc123", Agent: "test",
		JobType: "review", Status: "done", EnqueuedAt: base, SourceMachineID: ownerMachine, UpdatedAt: base,
	}, repo.ID, nil))

	// Initially store a legacy review with a stale pass verdict (true) and a
	// local updated_at clock 10 minutes ahead of PostgreSQL.
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		UUID: revUUID, JobUUID: jobUUID, Agent: "test", Output: "No issues found.",
		StructuredOutput: mustMarshalDoc(t, structuredreview.Document{
			Legacy: &structuredreview.LegacyDocument{Markdown: "No issues found.", RecordedVerdict: new(true)},
		}),
		VerdictBool:        new(true),
		UpdatedByMachineID: ownerMachine, CreatedAt: base, UpdatedAt: base.Add(10 * time.Minute),
		JobEnqueuedAt: base, JobSourceMachineID: ownerMachine,
	}))

	// Pull an authoritative unrated converted review (VerdictBool == nil) whose
	// server updated_at is earlier than our skewed local updated_at.
	require.NoError(t, UpsertPulledReview(db, PulledReview{
		UUID: revUUID, JobUUID: jobUUID, Agent: "test", Output: "",
		StructuredOutput: mustMarshalDoc(t, structuredreview.Document{
			Summary:  "real bug",
			Verdict:  structuredreview.VerdictUnableToReview,
			Findings: []structuredreview.Finding{},
		}),
		VerdictBool:        nil,
		UpdatedByMachineID: storagetest.TestUUID("mirror-author"),
		CreatedAt:          base,
		UpdatedAt:          base.Add(1 * time.Minute),
		JobEnqueuedAt:      base, JobSourceMachineID: ownerMachine,
	}))

	var verdict sqlNullBool
	var structured string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT verdict_bool, structured_output FROM reviews WHERE uuid = ?`, revUUID).Scan(&verdict, &structured))
	assert.False(t, verdict.Valid, "unrated structured conversion must clear stale legacy pass verdict")
	assert.Contains(t, structured, `"real bug"`, "authoritative server conversion must replace local copy even when local clock is ahead")
}

type sqlNullBool struct {
	Bool  bool
	Valid bool
}

func (n *sqlNullBool) Scan(value any) error {
	if value == nil {
		n.Bool, n.Valid = false, false
		return nil
	}
	n.Valid = true
	switch v := value.(type) {
	case int64:
		n.Bool = v != 0
	case bool:
		n.Bool = v
	}
	return nil
}
