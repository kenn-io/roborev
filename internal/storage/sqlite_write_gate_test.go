package storage

import (
	"context"
	"database/sql"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteGateCanceledWaiterDoesNotBlockNextWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		db := openTestDB(t)
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('holder', 'rolled back')`)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := db.ExecContext(ctx, `INSERT INTO sync_state (key, value) VALUES ('canceled', 'absent')`)
			canceled <- err
		}()
		synctest.Wait()
		next := make(chan error, 1)
		go func() {
			_, err := db.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('next', 'committed')`)
			next <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.NoError(t, tx.Rollback())
		require.NoError(t, <-next)
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sync_state WHERE key IN ('holder', 'canceled')`).Scan(&count))
		assert.Equal(t, 0, count)
	})
}

func TestWriteGateReleasesAfterFailedBeginOrRollback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		db := openTestDB(t)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, beginImmediate(t.Context(), conn))
		_, err = conn.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('rollback', 'absent')`)
		require.NoError(t, err)
		require.NoError(t, rollbackConn(conn))
		// Invalid SQL fails after acquiring the gate. Keep the connection
		// open to prove the error itself releases it.
		_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE invalid")
		require.Error(t, err)

		// A leaked gate makes this wait out the fake-clock write timeout.
		_, err = db.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('next', 'committed')`)
		require.NoError(t, err)
	})
}

func TestUserWritesQueueBehindPullTransaction(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"enqueue", "post-commit", "close"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newSyncTestHelper(t)
				job := h.createCompletedJob("existing")
				_, err := h.db.ExecContext(t.Context(), `
					CREATE TABLE write_order (id INTEGER PRIMARY KEY, writer TEXT);
					CREATE TRIGGER job_write_order AFTER INSERT ON review_jobs BEGIN
						INSERT INTO write_order (writer) VALUES (NEW.git_ref);
					END;
					CREATE TRIGGER close_write_order AFTER UPDATE ON reviews BEGIN
						INSERT INTO write_order (writer) VALUES ('user');
					END;
				`)
				require.NoError(t, err)

				conn, err := h.db.Conn(t.Context())
				require.NoError(t, err)
				defer conn.Close()
				var gate *writeGate
				require.NoError(t, conn.Raw(func(raw any) error {
					gate = raw.(*writeGateConn).gate
					return nil
				}))
				require.NoError(t, conn.Close())
				require.NoError(t, gate.acquire(t.Context()))

				userDone := make(chan error, 1)
				go func() {
					userDone <- func() error {
						opts := EnqueueOpts{RepoID: h.repo.ID, GitRef: "user", Agent: "test"}
						switch kind {
						case "enqueue":
							_, err := h.db.EnqueueJob(opts)
							return err
						case "post-commit":
							_, _, err := h.db.EnqueuePostCommitJob(t.Context(), opts)
							return err
						default: // close
							return h.db.MarkReviewClosedByJobID(job.ID, true)
						}
					}()
				}()
				synctest.Wait()
				var committed int
				require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT count(*) FROM write_order`).Scan(&committed))
				assert.Equal(t, 0, committed, "user write must wait for admission")
				pullDone := make(chan error, 1)
				go func() {
					pullDone <- h.db.UpsertPulledJob(PulledJob{
						UUID: testUUID("queued-pull"), GitRef: "pull", Agent: "test",
						JobType: JobTypeReview, Status: string(JobStatusDone),
						EnqueuedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
						SourceMachineID: testUUID("peer"),
					}, h.repo.ID, nil)
				}()
				synctest.Wait()
				gate.queue.Release(1)
				require.NoError(t, <-userDone)
				require.NoError(t, <-pullDone)

				var order string
				require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT group_concat(writer, ',') FROM (SELECT writer FROM write_order ORDER BY id)`).Scan(&order))
				assert.Equal(t, "user,pull", order)
			})
		})
	}
}

func TestReadTransactionDoesNotHoldWriters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSyncTestHelper(t)
		job := h.createCompletedJob("read-transaction")
		tx, err := h.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var count int
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews`).Scan(&count))
		// A gated reader would leave this write to time out on the fake clock.
		_, err = h.db.AddCommentToJob(job.ID, "user", "comment beside reader")
		require.NoError(t, err)
	})
}

func TestRemapJobWaitsForPullWriter(t *testing.T) {
	t.Parallel()
	t.Run("RemapJob", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createPendingJob("old-ref")
			conn, err := h.db.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, beginImmediate(t.Context(), conn))
			defer func() { _ = rollbackConn(conn) }()
			_, err = conn.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('pull-writer', 'committed')`)
			require.NoError(t, err)

			type result struct {
				count int
				err   error
			}
			done := make(chan result, 1)
			go func() {
				count, err := h.db.RemapJob(h.repo.ID, "old-ref", "new-ref", "patch", "author", "subject", time.Now())
				done <- result{count, err}
			}()
			// The remap waits on the gate while SQLite holds the writer.
			synctest.Wait()
			_, err = conn.ExecContext(t.Context(), "COMMIT")
			require.NoError(t, err)
			converted := <-done
			require.NoError(t, converted.err)
			assert.Equal(t, 1, converted.count)
			stored, err := h.db.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, "new-ref", stored.GitRef)
		})
	})
}

// TestCachedStatementServesOneQueryAtATime verifies a query issued again while
// its cached statement still has open rows runs on its own statement, so
// neither result set disturbs the other.
func TestCachedStatementServesOneQueryAtATime(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	for _, key := range []string{"a", "b", "c"} {
		_, err := conn.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES (?, ?)`, "cache-"+key, key)
		require.NoError(t, err)
	}
	const query = `SELECT value FROM sync_state WHERE key LIKE ? ORDER BY key`

	read := func(pattern string) []string {
		rows, err := conn.QueryContext(t.Context(), query, pattern)
		require.NoError(t, err)
		defer rows.Close()
		var values []string
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(t, rows.Err())
		return values
	}

	rows, err := conn.QueryContext(t.Context(), query, "cache-%")
	require.NoError(t, err)
	var outer, inner []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		outer = append(outer, value)
		inner = append(inner, read("cache-"+value)...)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []string{"a", "b", "c"}, outer)
	assert.Equal(t, []string{"a", "b", "c"}, inner)
	assert.Equal(t, []string{"a", "b", "c"}, read("cache-%"), "the statement is reusable after its rows close")
}
