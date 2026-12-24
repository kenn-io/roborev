package pgsync

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestClaimSetupFinishedRequiresReadableReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		fixture      searchFeedFixture
		remote, want bool
	}{
		{name: "done", fixture: searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusDone, output: "Review"}, want: true},
		{name: "remote", fixture: searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusDone, output: "Review"}, remote: true, want: true},
		{name: "panel member", fixture: searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusDone, output: "Review", panelRole: storage.PanelRoleMember}, want: true},
		{name: "queued", fixture: searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusQueued, output: "Review"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testutil.OpenTestDB(t)
			if tc.name == "done" {
				claimed, err := ClaimSetupFinished(t.Context(), db)
				require.NoError(t, err)
				require.Equal(t, SetupFinishedIneligible, claimed, "an empty install has no review")
			}
			repoID, commitID := storagetest.SeedSearchFeedBase(t, db)
			reviewID := seedSearchFeedReview(t, db, repoID, commitID, 1, tc.fixture)
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			if tc.remote {
				machineID = uuid.New()
			}
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = (SELECT job_id FROM reviews WHERE id = ?)`, machineID, reviewID)
			require.NoError(t, err)
			if tc.name == "done" {
				var wg sync.WaitGroup
				type result struct {
					claim SetupFinishedClaim
					err   error
				}
				results := make(chan result, 8)
				for range 8 {
					wg.Go(func() {
						claimed, err := ClaimSetupFinished(t.Context(), db)
						results <- result{claim: claimed, err: err}
					})
				}
				wg.Wait()
				close(results)
				counts := make(map[SetupFinishedClaim]int)
				for result := range results {
					claimed := result.claim
					if result.err != nil {
						require.True(t, storage.IsSQLiteBusy(result.err), "unexpected claim error: %v", result.err)
						// The short write wait can expire under contention. Retry
						// after the concurrent writers finish, as the daemon does.
						claimed, err = ClaimSetupFinished(t.Context(), db)
						require.NoError(t, err)
						require.Equal(t, SetupFinishedExisting, claimed)
					}
					counts[claimed]++
				}
				assert.Equal(t, map[SetupFinishedClaim]int{SetupFinishedNewClaim: 1, SetupFinishedExisting: 7}, counts)
			} else {
				claimed, err := ClaimSetupFinished(t.Context(), db)
				require.NoError(t, err)
				assert.Equal(t, tc.want, claimed == SetupFinishedNewClaim)
			}
			marker, err := db.GetSyncState(SyncStateSetupFinished)
			require.NoError(t, err)
			if tc.want {
				assert.Equal(t, "1", marker)
			} else {
				assert.Empty(t, marker)
			}
			claimed, err := ClaimSetupFinished(t.Context(), db)
			require.NoError(t, err)
			if tc.want {
				assert.Equal(t, SetupFinishedExisting, claimed)
			} else {
				assert.Equal(t, SetupFinishedIneligible, claimed)
			}
		})
	}
}

func TestClaimSetupFinishedQueuedWriter(t *testing.T) {
	t.Parallel()
	for _, canceled := range []bool{false, true} {
		name := "budget"
		if canceled {
			name = "cancellation"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := testutil.OpenTestDB(t)
				repoID, commitID := storagetest.SeedSearchFeedBase(t, db)
				seedSearchFeedReview(t, db, repoID, commitID, 1, searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusDone, output: "Review"})
				writer, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = writer.Rollback() }()
				_, err = writer.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('writer-lock', 'held')`)
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				start := time.Now()
				go func() {
					claim, err := ClaimSetupFinished(ctx, db)
					assert.Equal(t, SetupFinishedIneligible, claim)
					done <- err
				}()
				synctest.Wait()
				if canceled {
					cancel()
				}
				err = <-done
				if canceled {
					require.ErrorIs(t, err, context.Canceled)
					assert.Equal(t, time.Duration(0), time.Since(start))
				} else {
					require.Error(t, err)
					assert.True(t, storage.IsSQLiteBusy(err), "claim contention must be retryable: %v", err)
					assert.Equal(t, 50*time.Millisecond, time.Since(start))
				}
				marker, err := db.GetSyncState(SyncStateSetupFinished)
				require.NoError(t, err)
				assert.Empty(t, marker)
				require.NoError(t, writer.Rollback())
				claim, err := ClaimSetupFinished(t.Context(), db)
				require.NoError(t, err)
				assert.Equal(t, SetupFinishedNewClaim, claim)
			})
		})
	}
}

type cancelSetupClaimConnector struct {
	driver driver.Driver
	dsn    string
	cancel context.CancelFunc
}

func (c cancelSetupClaimConnector) Driver() driver.Driver { return c.driver }

func (c cancelSetupClaimConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &cancelSetupClaimConn{Conn: conn, cancel: c.cancel}, nil
}

type cancelSetupClaimConn struct {
	driver.Conn
	cancel context.CancelFunc
}

func (c *cancelSetupClaimConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil && query == "COMMIT" {
		// Cancel after SQLite commits, before the driver reports its result.
		c.cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return result, err
}

func TestClaimSetupFinishedKeepsCommittedResultAfterCancellation(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repoID, commitID := storagetest.SeedSearchFeedBase(t, db)
	seedSearchFeedReview(t, db, repoID, commitID, 1, searchFeedFixture{jobType: storage.JobTypeReview, status: storage.JobStatusDone, output: "Review"})
	var path string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	pool := sql.OpenDB(cancelSetupClaimConnector{driver: db.Driver(), dsn: path + "?_pragma=busy_timeout(30000)", cancel: cancel})
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	claimDB := &storage.DB{DB: pool}
	claim, err := ClaimSetupFinished(ctx, claimDB)
	require.NoError(t, err)
	assert.Equal(t, SetupFinishedNewClaim, claim)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	marker, err := db.GetSyncState(SyncStateSetupFinished)
	require.NoError(t, err)
	assert.Equal(t, "1", marker)
}
