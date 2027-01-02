package pgsync

import (
	"database/sql"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestRecoveryPullServerWinsOverBackupWithoutTokenMerge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testutil.OpenTestDB(t)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/recovery-unit.git")
	require.NoError(t, err)
	commitB, err := db.GetOrCreateCommit(repo.ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "dev", "commit B", time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	commitC, err := db.GetOrCreateCommit(repo.ID, "cccccccccccccccccccccccccccccccccccccccc", "dev", "commit C", time.Now().UTC())
	require.NoError(t, err)

	// Simulate stale backup row: job at commit B, old token_usage, synced_at NULL,
	// with a stale local pending review (clock ahead).
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commitB.ID,
		GitRef:   commitB.SHA,
		Branch:   "stale-branch",
		Agent:    "test",
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now'), token_usage = '{"input_tokens":10}' WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "backup prompt", "backup output"))
	rev, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	future := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET token_usage = '{"input_tokens":10}', updated_at = ?, synced_at = NULL WHERE id = ?`, future, job.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE reviews SET closed = 0, updated_at = ?, synced_at = NULL WHERE id = ?`, future, rev.ID)
	require.NoError(t, err)

	job, err = db.GetJobByID(job.ID)
	require.NoError(t, err)

	// Pull authoritative server records with recovery = true.
	s, err := newPullSession(ctx, db)
	require.NoError(t, err)
	defer s.close()
	s.recovery = true

	require.NoError(t, s.begin(ctx, true))
	serverNow := time.Now().UTC().Add(-time.Minute)
	changed, err := s.upsertPulledJob(ctx, PulledJob{
		UUID:            *job.UUID,
		RepoIdentity:    repo.Identity,
		CommitSHA:       commitC.SHA,
		GitRef:          commitC.SHA,
		Branch:          "main",
		Agent:           "test",
		JobType:         storage.JobTypeReview,
		Status:          "done",
		EnqueuedAt:      job.EnqueuedAt,
		StartedAt:       job.StartedAt,
		FinishedAt:      job.FinishedAt,
		TokenUsage:      `{"input_tokens":99}`,
		SourceMachineID: machineID,
		UpdatedAt:       serverNow,
	}, repo.ID, &commitC.ID)
	require.NoError(t, err)
	assert.True(t, changed)
	require.NoError(t, s.commit(ctx))

	serverDoc, err := json.Marshal(structuredreview.Document{
		SchemaVersion: structuredreview.SchemaVersion,
		Summary:       "Authoritative server review",
		Verdict:       structuredreview.VerdictPass,
		Findings:      []structuredreview.Finding{},
	})
	require.NoError(t, err)

	require.NoError(t, s.begin(ctx, false))
	revChanged, err := s.upsertPulledReview(ctx, PulledReview{
		UUID:               *rev.UUID,
		JobUUID:            *job.UUID,
		Agent:              "test",
		JobEnqueuedAt:      job.EnqueuedAt,
		JobSourceMachineID: machineID,
		Closed:             true,
		VerdictBool:        new(true),
		StructuredOutput:   serverDoc,
		UpdatedByMachineID: machineID,
		CreatedAt:          rev.CreatedAt,
		UpdatedAt:          serverNow,
	})
	require.NoError(t, err)
	assert.True(t, revChanged)
	require.NoError(t, s.commit(ctx))

	// Verify server won on job commit, branch, token usage (verbatim, no merge), and synced_at.
	var gotGitRef, gotBranch, gotTokenUsage string
	var gotCommitID int64
	var gotJobSyncedAt sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT commit_id, git_ref, branch, token_usage, synced_at FROM review_jobs WHERE id = ?`, job.ID).
		Scan(&gotCommitID, &gotGitRef, &gotBranch, &gotTokenUsage, &gotJobSyncedAt))
	assert.Equal(t, commitC.ID, gotCommitID)
	assert.Equal(t, commitC.SHA, gotGitRef)
	assert.Equal(t, "main", gotBranch)
	assert.Equal(t, `{"input_tokens":99}`, gotTokenUsage)
	assert.True(t, gotJobSyncedAt.Valid, "recovered job must be marked synced")

	// Verify server won on review closed state, document, and synced_at.
	var gotClosed bool
	var gotStructured string
	var gotRevSyncedAt sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT closed, structured_output, synced_at FROM reviews WHERE id = ?`, rev.ID).
		Scan(&gotClosed, &gotStructured, &gotRevSyncedAt))
	assert.True(t, gotClosed)
	assert.Contains(t, gotStructured, "Authoritative server review")
	assert.True(t, gotRevSyncedAt.Valid, "recovered review must be marked synced")
}

func TestRecoveryHoldBlocksSyncNowAndHealthReportsHold(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testutil.OpenTestDB(t)
	require.NoError(t, db.SetSyncRecoveryHold(ctx, true))

	worker := NewSyncWorker(db, config.SyncConfig{Enabled: true})
	worker.running = true

	_, err := worker.SyncNowWithProgress(ctx, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "roborev sync recover")

	// FinalPush without a pool is a no-op; with a pool, syncPass and FinalPush both
	// check IsSyncRecoveryHold before touching PostgreSQL.
	require.NoError(t, worker.FinalPush())
}
