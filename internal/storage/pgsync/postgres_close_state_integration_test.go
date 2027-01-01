//go:build postgres

package pgsync

import (
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// TestIntegration_SyncReviewCloseDeliveryOrders replays concurrent close/reopen
// edits in every sync delivery order (A-first vs B-first, cursor behind vs ahead)
// and verifies PostgreSQL and both machines converge to the newest change.
func TestIntegration_SyncReviewCloseDeliveryOrders(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	tEarly := base
	tLate := base.Add(time.Minute)

	cases := []struct {
		name       string
		aClosed    bool
		aAt        time.Time
		bClosed    bool
		bAt        time.Time
		wantClosed bool
	}{
		{"older offline close vs newer reopen", false, tLate, true, tEarly, false},
		{"newer offline close vs older reopen", false, tEarly, true, tLate, true},
		{"newer close vs older close", true, tLate, true, tEarly, true},
	}

	for _, tc := range cases {
		for _, aFirst := range []bool{true, false} {
			for _, cursorAhead := range []bool{false, true} {
				orderName := "B_then_A"
				if aFirst {
					orderName = "A_then_B"
				}
				sub := fmt.Sprintf("%s/%s/cursorAhead=%t", tc.name, orderName, cursorAhead)
				t.Run(sub, func(t *testing.T) {
					assert := assert.New(t)
					env := newIntegrationEnv(t)
					const identity = "https://example.com/team/close-orders.git"
					a := env.setupNode("machine-a", identity, "1h")
					b := env.setupNode("machine-b", identity, "1h")

					jobA, _ := createCompletedReview(t, a.DB, a.Repo.ID, "sha-order", "Alice", "Initial", "prompt", "Found an issue.")
					_, err := a.Worker.SyncNow()
					require.NoError(t, err)
					_, err = b.Worker.SyncNow()
					require.NoError(t, err)
					jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)

					// Both machines edit offline at controlled timestamps.
					require.NoError(t, a.DB.MarkReviewClosedByJobID(jobA.ID, tc.aClosed))
					_, err = a.DB.ExecContext(t.Context(),
						`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
						storage.PreciseTimestampAt(tc.aAt), storage.PreciseTimestampAt(tc.aAt), jobA.ID)
					require.NoError(t, err)

					require.NoError(t, b.DB.MarkReviewClosedByJobID(jobB.ID, tc.bClosed))
					_, err = b.DB.ExecContext(t.Context(),
						`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
						storage.PreciseTimestampAt(tc.bAt), storage.PreciseTimestampAt(tc.bAt), jobB.ID)
					require.NoError(t, err)

					first, second := b, a
					if aFirst {
						first, second = a, b
					}
					_, err = first.Worker.SyncNow()
					require.NoError(t, err)
					if cursorAhead {
						// Even if the second machine's pull cursor is already ahead,
						// push reconciliation must still converge its losing edit.
						require.NoError(t, second.DB.SetSyncState(SyncStateLastReviewCursor,
							formatTimestampIDCursor(time.Now().UTC().Add(time.Hour), 0)))
					}
					_, err = second.Worker.SyncNow()
					require.NoError(t, err)
					_, err = first.Worker.SyncNow()
					require.NoError(t, err)

					var pgClosed bool
					require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
						`SELECT closed FROM reviews WHERE job_uuid = $1`, jobA.UUID).Scan(&pgClosed))
					assert.Equal(tc.wantClosed, pgClosed, "PostgreSQL close state")

					revA, err := a.DB.GetReviewByJobID(jobA.ID)
					require.NoError(t, err)
					assert.Equal(tc.wantClosed, revA.Closed, "machine A close state")

					revB, err := b.DB.GetReviewByJobID(jobB.ID)
					require.NoError(t, err)
					assert.Equal(tc.wantClosed, revB.Closed, "machine B close state")

					for _, node := range []testNode{a, b} {
						mid, err := node.DB.GetMachineID()
						require.NoError(t, err)
						pending, err := GetReviewsToSync(node.DB, mid, 10)
						require.NoError(t, err)
						assert.Empty(pending)
					}
				})
			}
		}
	}

	t.Run("pre-upgrade synced owner reopen beats cached peer close across v29-v30 and v31-v32 upgrade", func(t *testing.T) {
		assert := assert.New(t)
		pool := openTestPgPoolRawAtVersion(t, 29)
		ctx := t.Context()

		ownerID := uuid.New()
		peerID := uuid.New()
		_, err := pool.pool.Exec(ctx,
			`INSERT INTO roborev.machines (machine_id, name) VALUES ($1, 'owner'), ($2, 'peer')`,
			ownerID, peerID)
		require.NoError(t, err)

		repoIdentity := "https://example.com/team/pre-upgrade-reopen.git"
		pgRepoID := createTestRepo(t, pool.Pool(), TestRepoOpts{Identity: repoIdentity})
		pgCommitID := createTestCommit(t, pool.Pool(), TestCommitOpts{RepoID: pgRepoID, SHA: "sha-pre-upgrade"})
		jobUUID := uuid.New()
		revUUID := uuid.New()
		enqueued := base.Add(-10 * time.Minute)
		createTestJob(t, pool.Pool(), TestJobOpts{
			UUID:            jobUUID,
			RepoID:          pgRepoID,
			CommitID:        pgCommitID,
			SourceMachineID: ownerID,
			EnqueuedAt:      enqueued,
		})

		// Before upgrade: owner reopened the review at tLate and synced to v29 PostgreSQL.
		_, err = pool.pool.Exec(ctx, `
			INSERT INTO roborev.reviews
			  (uuid, job_uuid, job_enqueued_at, job_source_machine_id, agent, prompt, output, closed,
			   structured_output, updated_by_machine_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'test', '', '', FALSE, $5::jsonb, $4, $6, $7)
		`, revUUID, jobUUID, enqueued, ownerID,
			`{"schema_version":1,"summary":"Issue.","findings":[]}`,
			enqueued, tLate)
		require.NoError(t, err)

		// Upgrade PostgreSQL v29 -> v30.
		require.NoError(t, pool.EnsureSchema(ctx))

		// Peer holds an older cached offline close from tEarly (migrated from SQLite v31 -> v32).
		peerDB := openSQLiteAtV31(t)
		require.NoError(t, peerDB.SetSyncState(storage.SyncStateMachineID, peerID.String()))
		peerRepo, err := peerDB.GetOrCreateRepo(t.TempDir(), repoIdentity)
		require.NoError(t, err)
		peerCommit, err := peerDB.GetOrCreateCommit(peerRepo.ID, "sha-pre-upgrade", "Alice", "Pre-upgrade", enqueued)
		require.NoError(t, err)
		res, err := peerDB.ExecContext(ctx, `
			INSERT INTO review_jobs (repo_id, commit_id, git_ref, agent, status, enqueued_at, uuid, source_machine_id, updated_at, synced_at)
			VALUES (?, ?, 'sha-pre-upgrade', 'test', 'done', ?, ?, ?, ?, ?)
		`, peerRepo.ID, peerCommit.ID, storage.PreciseTimestampAt(enqueued), jobUUID, ownerID,
			storage.PreciseTimestampAt(enqueued), storage.PreciseTimestampAt(enqueued))
		require.NoError(t, err)
		peerJobID, err := res.LastInsertId()
		require.NoError(t, err)
		_, err = peerDB.ExecContext(ctx, `
			INSERT INTO reviews (job_id, agent, output, closed, uuid, structured_output, updated_by_machine_id, created_at, updated_at, synced_at)
			VALUES (?, 'test', '', 1, ?, '{"schema_version":1,"summary":"Issue.","findings":[]}', ?, ?, ?, NULL)
		`, peerJobID, revUUID, peerID, storage.PreciseTimestampAt(enqueued), storage.PreciseTimestampAt(tEarly))
		require.NoError(t, err)

		// Upgrade peer SQLite v31 -> v32.
		require.NoError(t, peerDB.RunSchemaMigrations(ctx, storage.SchemaMigrations))

		// Peer syncs its older cached close against upgraded PostgreSQL.
		peerWorker := startSyncWorkerNoSync(t, peerDB, getTestPostgresURL(t), "peer", "1h")
		_, err = peerWorker.SyncNow()
		require.NoError(t, err)

		var pgClosed bool
		require.NoError(t, pool.pool.QueryRow(ctx, `SELECT closed FROM roborev.reviews WHERE uuid = $1`, revUUID).Scan(&pgClosed))
		assert.False(pgClosed, "pre-upgrade synced owner reopen must beat older cached peer close")

		peerRev, err := peerDB.GetReviewByJobID(peerJobID)
		require.NoError(t, err)
		assert.False(peerRev.Closed, "peer must converge to owner's pre-upgrade reopen")
	})

	t.Run("v29-v30 upgrade handles automatic legacy conversions where updated_at follows resolved_at", func(t *testing.T) {
		assert := assert.New(t)
		pool := openTestPgPoolRawAtVersion(t, 29)
		ctx := t.Context()

		ownerID := uuid.New()
		peerID := uuid.New()
		converterID := uuid.New()
		_, err := pool.pool.Exec(ctx,
			`INSERT INTO roborev.machines (machine_id, name) VALUES ($1, 'owner'), ($2, 'peer'), ($3, 'converter')`,
			ownerID, peerID, converterID)
		require.NoError(t, err)

		repoIdentity := "https://example.com/team/pre-upgrade-conv.git"
		pgRepoID := createTestRepo(t, pool.Pool(), TestRepoOpts{Identity: repoIdentity})
		enqueued := base.Add(-10 * time.Minute)
		closedBeforeConvAt := base.Add(-6 * time.Minute)
		convResolvedAt := base.Add(-1 * time.Minute)
		// Automatic PG conversion runs INSERT INTO legacy_reviews (resolved_at = clock_timestamp())
		// BEFORE UPDATE reviews (updated_at = clock_timestamp()), so updated_at > resolved_at.
		convUpdatedAt := convResolvedAt.Add(15 * time.Millisecond)

		insertCase := func(sha string, closed bool, preUpdatedAt time.Time, preBy uuid.UUID, postClosed bool, postUpdatedAt time.Time, postBy uuid.UUID) uuid.UUID {
			t.Helper()
			cID := createTestCommit(t, pool.Pool(), TestCommitOpts{RepoID: pgRepoID, SHA: sha})
			jUUID := uuid.New()
			rUUID := uuid.New()
			createTestJob(t, pool.Pool(), TestJobOpts{
				UUID:            jUUID,
				RepoID:          pgRepoID,
				CommitID:        cID,
				SourceMachineID: ownerID,
				EnqueuedAt:      enqueued,
			})
			_, err := pool.pool.Exec(ctx, `
				INSERT INTO roborev.reviews
				  (uuid, job_uuid, job_enqueued_at, job_source_machine_id, agent, prompt, output, closed,
				   structured_output, updated_by_machine_id, created_at, updated_at)
				VALUES ($1, $2, $3, $4, 'test', '', '', $5, $6::jsonb, $7, $8, $9)
			`, rUUID, jUUID, enqueued, ownerID, postClosed,
				`{"schema_version":1,"summary":"Converted.","findings":[]}`,
				postBy, enqueued, postUpdatedAt)
			require.NoError(t, err)
			_, err = pool.pool.Exec(ctx, `
				INSERT INTO roborev.legacy_reviews (uuid, record, migration_error, resolved_at)
				VALUES ($1::uuid, jsonb_build_object(
					'uuid', ($1::uuid)::text,
					'closed', $2::boolean,
					'created_at', $3::timestamptz,
					'updated_at', $4::timestamptz,
					'updated_by_machine_id', ($5::uuid)::text
				), '', $6)
			`, rUUID, closed, enqueued, preUpdatedAt, preBy, convResolvedAt)
			require.NoError(t, err)
			return rUUID
		}

		openConvUUID := insertCase("sha-open-conv", false, enqueued, ownerID, false, convUpdatedAt, converterID)
		closedConvUUID := insertCase("sha-closed-conv", true, closedBeforeConvAt, peerID, true, convUpdatedAt, converterID)
		reopenedPostConvUUID := insertCase("sha-reopened-post-conv", true, closedBeforeConvAt, peerID, false, convUpdatedAt, ownerID)

		require.NoError(t, pool.EnsureSchema(ctx))

		check := func(rUUID uuid.UUID, wantAt time.Time, wantBy uuid.UUID, label string) {
			t.Helper()
			var gotAt time.Time
			var gotBy uuid.UUID
			require.NoError(t, pool.pool.QueryRow(ctx,
				`SELECT closed_updated_at, closed_updated_by_machine_id FROM roborev.reviews WHERE uuid = $1`, rUUID,
			).Scan(&gotAt, &gotBy))
			assert.True(gotAt.Equal(wantAt), "%s: got %v, want %v", label, gotAt, wantAt)
			assert.Equal(wantBy, gotBy, label)
		}
		check(openConvUUID, enqueued, ownerID, "open automatic conversion uses created_at")
		check(closedConvUUID, closedBeforeConvAt, peerID, "closed automatic conversion restores pre-conversion close timestamp and writer")
		check(reopenedPostConvUUID, convUpdatedAt, ownerID, "same-second reopen changing closed keeps updated_at")
	})
}

func openSQLiteAtV31(t *testing.T) *storage.DB {
	t.Helper()
	path := t.TempDir() + "/v31.db"
	db, err := storage.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	// Reset migration 32 to simulate a pre-v32 database before upgrading.
	_, err = db.ExecContext(t.Context(), `
		UPDATE reviews SET closed_updated_at = NULL, closed_updated_by_machine_id = NULL;
		DELETE FROM schema_migrations WHERE version >= 32;
	`)
	require.NoError(t, err)
	return db
}
