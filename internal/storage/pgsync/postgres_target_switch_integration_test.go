//go:build postgres

package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIntegration_SyncTargetSwitchPushesRetiredMachineHistory(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/target-switch.git"

	retired := env.setupNode("retired", identity, "1h")
	survivor := env.setupNode("survivor", identity, "1h")

	// Machine A creates a job with an experiment assignment, a structured review,
	// and a comment, then syncs to the original PostgreSQL server.
	jobA, err := retired.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: retired.Repo.ID,
		GitRef: "sha-retired-1",
		Agent:  "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID:        "exp-switch-v1",
			DefinitionHash:      "def-hash-1",
			DefinitionJSON:      `{"ratio":0.5}`,
			Arm:                 "experiment",
			SubjectHash:         "subj-hash-1",
			EffectiveConfigHash: "cfg-hash-1",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	})
	require.NoError(t, err)
	claimed, err := retired.DB.ClaimJob("worker-retired")
	require.NoError(t, err)
	require.Equal(t, jobA.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(retired.DB, jobA.ID, "test", "prompt-a", "Found issue on retired machine."))
	_, err = retired.DB.AddCommentToJob(jobA.ID, "alice", "Follow-up from retired machine")
	require.NoError(t, err)

	_, err = retired.Worker.SyncNow()
	require.NoError(t, err)
	_, err = survivor.Worker.SyncNow()
	require.NoError(t, err)

	// Confirm survivor cached everything locally, then retire machine A.
	jobB := requireLocalJobByUUID(t, survivor.DB, jobA.UUID)
	require.NotNil(t, jobB)
	retired.Worker.Stop()
	survivor.Worker.Stop()

	// Switch to a brand-new empty PostgreSQL database (new sync_target_id).
	_, err = env.Pool.pool.Exec(t.Context(), `DROP SCHEMA roborev CASCADE`)
	require.NoError(t, err)
	require.NoError(t, env.Pool.EnsureSchema(t.Context()))

	// Survivor reconnects and pushes cached history from the retired machine.
	survivorWorker := startSyncWorker(t, survivor.DB, env.pgURL, "survivor-new-pg", "1h")
	_, err = survivorWorker.SyncNow()
	require.NoError(t, err)

	// A third machine syncing from the new PostgreSQL receives the retired
	// machine's full history (job, review, comment, experiment definition/assignment).
	fresh := env.setupNode("fresh", identity, "1h")
	_, err = fresh.Worker.SyncNow()
	require.NoError(t, err)

	jobC := requireLocalJobByUUID(t, fresh.DB, jobA.UUID)
	revC, err := fresh.DB.GetReviewByJobID(jobC.ID)
	require.NoError(t, err)
	assert.Contains(revC.Output, "Found issue on retired machine.")

	commentsC, err := fresh.DB.GetCommentsForJob(jobC.ID)
	require.NoError(t, err)
	require.Len(t, commentsC, 1)
	assert.Equal("Follow-up from retired machine", commentsC[0].Response)

	assignsC, err := fresh.DB.GetExperimentAssignments(storage.ReviewUnitJob, *jobA.UUID)
	require.NoError(t, err)
	require.Len(t, assignsC, 1)
	assert.Equal("exp-switch-v1", assignsC[0].ID)
	assert.Equal("experiment", assignsC[0].Arm)
}

func TestIntegration_SyncRelayDoesNotOverwriteOwnerData(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/relay-guard.git"

	owner := env.setupNode("owner", identity, "1h")
	relay := env.setupNode("relay", identity, "1h")

	jobA, _ := createCompletedReview(t, owner.DB, owner.Repo.ID, "sha-relay-1", "Alice", "Initial", "prompt", "Initial summary.")
	_, err := owner.Worker.SyncNow()
	require.NoError(t, err)
	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	jobB := requireLocalJobByUUID(t, relay.DB, jobA.UUID)

	// Owner updates its job cost and structured review content, then syncs to PG.
	const ownerCost = `{"cost_usd":2.5,"has_cost":true}`
	_, err = owner.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET token_usage = ?, updated_at = ?, synced_at = NULL WHERE id = ?`,
		ownerCost, storage.PreciseTimestampAt(time.Now().Add(time.Minute)), jobA.ID)
	require.NoError(t, err)
	ownerDoc := testutil.ReviewFixtureJSON("Newer owner-authored structured review.")
	_, err = owner.DB.ExecContext(t.Context(),
		`UPDATE reviews SET structured_output = ?, updated_at = ?, synced_at = NULL WHERE job_id = ?`,
		string(ownerDoc), storage.PreciseTimestampAt(time.Now().Add(time.Minute)), jobA.ID)
	require.NoError(t, err)
	_, err = owner.Worker.SyncNow()
	require.NoError(t, err)

	// Relay closes its cached review (setting updated_by_machine_id = relay)
	// and clears synced_at as if re-syncing after a target switch.
	require.NoError(t, relay.DB.MarkReviewClosedByJobID(jobB.ID, true))
	require.NoError(t, ClearAllSyncedAt(relay.DB))

	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	// PostgreSQL must keep owner's token_usage and newer structured_output,
	// while still accepting relay's newer close state.
	var pgTokenUsage string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT COALESCE(token_usage, '') FROM review_jobs WHERE uuid = $1`, jobA.UUID).Scan(&pgTokenUsage))
	assert.JSONEq(ownerCost, pgTokenUsage, "non-owner relay must not wipe owner token_usage")

	var pgSummary string
	var pgClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output->>'summary', closed FROM reviews WHERE job_uuid = $1`, jobA.UUID).Scan(&pgSummary, &pgClosed))
	assert.Equal("Newer owner-authored structured review.", pgSummary, "non-owner relay must not overwrite owner review content even after closing it")
	assert.True(pgClosed, "relay's newer close state must still apply via LWW")
}

func TestIntegration_SyncRelayRepairsJobAttemptAssociation(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/relay-attempt.git"

	owner := env.setupNode("owner", identity, "1h")
	relay := env.setupNode("relay", identity, "1h")

	jobA, revA := createCompletedReview(t, owner.DB, owner.Repo.ID, "sha-attempt", "Alice", "Attempt 1", "prompt", "Attempt 1 review.")
	_, err := owner.Worker.SyncNow()
	require.NoError(t, err)
	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	// Simulate relay holding a newer job attempt timestamp for the same review
	// UUID (as happens after an attempt-association repair), while PostgreSQL
	// still has the older job_enqueued_at on both review_jobs and reviews.
	jobB := requireLocalJobByUUID(t, relay.DB, jobA.UUID)
	newerEnqueued := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	_, err = relay.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET enqueued_at = ?, updated_at = ? WHERE id = ?`,
		storage.PreciseTimestampAt(newerEnqueued), storage.PreciseTimestampAt(newerEnqueued), jobB.ID)
	require.NoError(t, err)
	require.NoError(t, ClearAllSyncedAt(relay.DB))

	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	// Verify PostgreSQL updated reviews.job_enqueued_at to match review_jobs.enqueued_at
	// so PullReviews still returns the review instead of hiding it.
	var jobEnqueued, revJobEnqueued time.Time
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT j.enqueued_at, r.job_enqueued_at FROM review_jobs j JOIN reviews r ON r.job_uuid = j.uuid WHERE r.uuid = $1`,
		revA.UUID).Scan(&jobEnqueued, &revJobEnqueued))
	assert.Equal(jobEnqueued.UTC().Truncate(time.Microsecond), revJobEnqueued.UTC().Truncate(time.Microsecond))

	pulled, _, err := env.Pool.PullReviews(t.Context(), uuid.New(), map[uuid.UUID]struct{}{*jobA.UUID: {}}, "", 10)
	require.NoError(t, err)
	require.Len(t, pulled, 1, "repaired review must stay visible to PullReviews")
	assert.Equal(*revA.UUID, pulled[0].UUID)
}

func TestIntegration_SyncFormerOwnerRelayDoesNotOverwriteCurrentOwnerReview(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/former-owner.git"

	formerOwner := env.setupNode("former-owner", identity, "1h")
	newOwner := env.setupNode("new-owner", identity, "1h")

	jobA, revA := createCompletedReview(t, formerOwner.DB, formerOwner.Repo.ID, "sha-former", "Alice", "Initial", "prompt", "Former owner review.")
	_, err := formerOwner.Worker.SyncNow()
	require.NoError(t, err)

	// New owner takes ownership of the job under a newer attempt while keeping
	// the same canonical review UUID with updated structured content on PG.
	newOwnerID, err := newOwner.DB.GetMachineID()
	require.NoError(t, err)
	newerEnqueued := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	newDoc := testutil.ReviewFixtureJSON("Current owner structured review.")
	_, err = env.Pool.pool.Exec(t.Context(), `
		UPDATE review_jobs SET enqueued_at = $1, source_machine_id = $2, updated_at = clock_timestamp() WHERE uuid = $3
	`, newerEnqueued, newOwnerID, jobA.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `
		UPDATE reviews SET job_enqueued_at = $1, job_source_machine_id = $2, structured_output = $3::jsonb, updated_by_machine_id = $2, updated_at = clock_timestamp() WHERE uuid = $4
	`, newerEnqueued, newOwnerID, string(newDoc), revA.UUID)
	require.NoError(t, err)

	// Former owner's cached SQLite still thinks formerOwner owns the job; a
	// target-switch re-push must check PostgreSQL's locked parent owner and
	// leave the current owner's structured review intact.
	require.NoError(t, ClearAllSyncedAt(formerOwner.DB))
	_, err = formerOwner.Worker.SyncNow()
	require.NoError(t, err)

	var pgSummary string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output->>'summary' FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgSummary))
	assert.Equal("Current owner structured review.", pgSummary, "former owner must not overwrite current owner's review content")
}

func TestIntegration_SyncRelayRepairsLegacyArchiveAssociation(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/relay-legacy-archive.git"

	owner := env.setupNode("owner", identity, "1h")
	relay := env.setupNode("relay", identity, "1h")

	jobA, revA := createCompletedReview(t, owner.DB, owner.Repo.ID, "sha-legacy-relay", "Alice", "Legacy", "prompt", "Legacy review.")
	legacyJSON := `{"schema_version":0,"legacy":{"markdown":"Legacy review.","recorded_verdict":true}}`
	_, err := owner.DB.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ?, synced_at = NULL WHERE uuid = ?`, legacyJSON, revA.UUID)
	require.NoError(t, err)
	_, err = owner.Worker.SyncNow()
	require.NoError(t, err)
	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	jobB := requireLocalJobByUUID(t, relay.DB, jobA.UUID)
	newerEnqueued := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	_, err = relay.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET enqueued_at = ?, updated_at = ? WHERE id = ?`,
		storage.PreciseTimestampAt(newerEnqueued), storage.PreciseTimestampAt(newerEnqueued), jobB.ID)
	require.NoError(t, err)
	require.NoError(t, ClearAllSyncedAt(relay.DB))
	_, err = relay.Worker.SyncNow()
	require.NoError(t, err)

	var archiveEnqueued time.Time
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT (record->>'job_enqueued_at')::timestamptz FROM legacy_reviews WHERE uuid = $1`, revA.UUID).Scan(&archiveEnqueued))
	assert.Equal(newerEnqueued, archiveEnqueued.UTC().Truncate(time.Microsecond), "legacy archive job_enqueued_at must stay aligned with repaired review")
}
