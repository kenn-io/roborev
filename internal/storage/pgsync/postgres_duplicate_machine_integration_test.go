//go:build postgres

package pgsync

import (
	"context"
	"net/url"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIntegration_DuplicateMachineIDWarning(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	ctx := t.Context()
	pg := openTestPgPool(t)
	defer pg.Close()

	pgURL := getTestPostgresURL(t)
	sharedMachineID := uuid.New()

	openDBWithMachineID := func(name string, machineID uuid.UUID) *storage.DB {
		t.Helper()
		db, err := storage.Open(filepath.Join(t.TempDir(), name+".db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.SetSyncState(storage.SyncStateMachineID, machineID.String())) //nolint:forbidigo // sync_state TEXT value boundary
		return db
	}

	startWorker := func(db *storage.DB, machineName string) *SyncWorker {
		t.Helper()
		cfg := config.SyncConfig{
			Enabled:     true,
			PostgresURL: pgURL,
			MachineName: machineName,
		}
		w := NewSyncWorker(db, cfg)
		require.NoError(t, w.SetSkipInitialSync(true))
		require.NoError(t, w.Start())
		t.Cleanup(func() { w.Stop() })
		_, err := w.connect(ctx, 10*time.Second)
		require.NoError(t, err)
		return w
	}

	// 1. Single active daemon syncs without warning.
	dbA := openDBWithMachineID("machine-a", sharedMachineID)
	workerA1 := startWorker(dbA, "host-a")
	_, err := workerA1.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA1.DuplicateMachineWarning())

	// 2. Normal daemon restart with the same machine_id stays quiet.
	workerA1.Stop()
	workerA2 := startWorker(dbA, "host-a")
	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA2.DuplicateMachineWarning())

	// 3. A second concurrent daemon sharing the same machine_id triggers the
	// warning on both daemons once they sync concurrently.
	dbB := openDBWithMachineID("machine-b-copy", sharedMachineID)
	workerB := startWorker(dbB, "host-b")
	assert.Empty(t, workerB.DuplicateMachineWarning(), "connect alone stays quiet until concurrent activity is observed")

	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, workerA2.DuplicateMachineWarning(), "first active daemon should warn once second daemon claimed its machine_id")

	_, err = workerB.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, workerB.DuplicateMachineWarning(), "second active daemon should also warn")

	// 4. Older v29 daemon (which only calls RegisterMachine and ignores
	// machine_instances) can share the same v29 PostgreSQL server freely.
	oldMachineID := uuid.New()
	require.NoError(t, pg.RegisterMachine(ctx, oldMachineID, "old-v29-host"))
	var schemaVer int
	require.NoError(t, pg.Pool().QueryRow(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&schemaVer))
	assert.Equal(t, 29, schemaVer, "machine_instances must not bump pgSchemaVersion past v29")

	// 5. After the duplicate daemon stops and 24 hours pass, the warning clears.
	workerB.Stop()
	_, err = pg.Pool().Exec(ctx, `
		UPDATE machine_instances
		SET last_seen_at = NOW() - INTERVAL '25 hours',
		    duplicate_detected_at = NOW() - INTERVAL '25 hours'
		WHERE machine_id = $1
	`, sharedMachineID)
	require.NoError(t, err)

	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA2.DuplicateMachineWarning(), "warning should clear once 24h have passed with a single active daemon")

	// 6. Missing machine_instances table (for example a role without CREATE
	// privilege) degrades to no warning without failing sync.
	_, err = pg.Pool().Exec(ctx, `DROP TABLE machine_instances`)
	require.NoError(t, err)
	dup, err := pg.RegisterMachineInstance(ctx, sharedMachineID, "host-a", uuid.New())
	require.NoError(t, err)
	assert.False(t, dup)
	dup, err = pg.TouchMachineInstance(ctx, sharedMachineID, "host-a", uuid.New())
	require.NoError(t, err)
	assert.False(t, dup)
}

func TestIntegration_DuplicateMachineIDWithoutTablePrivileges(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	ctx := t.Context()
	pg := openTestPgPool(t)

	const roleName = "roborev_no_mi_privs"
	var dbName string
	require.NoError(t, pg.Pool().QueryRow(ctx, `SELECT current_database()`).Scan(&dbName))

	cleanupRole := func() {
		cleanCtx := context.WithoutCancel(ctx)
		_, _ = pg.Pool().Exec(cleanCtx, `
			DO $$
			BEGIN
				IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+roleName+`') THEN
					EXECUTE 'REASSIGN OWNED BY `+roleName+` TO ' || quote_ident(current_user);
					EXECUTE 'DROP OWNED BY `+roleName+`';
					EXECUTE 'DROP ROLE `+roleName+`';
				END IF;
			END $$;
		`)
	}
	cleanupRole()
	t.Cleanup(cleanupRole)

	// Simulate an existing sync user that owns the roborev schema and core tables,
	// while an administrator created machine_instances without granting rights on it.
	for _, stmt := range []string{
		`CREATE ROLE ` + roleName + ` LOGIN PASSWORD 'testpass' NOSUPERUSER`,
		`GRANT CREATE ON DATABASE "` + dbName + `" TO ` + roleName,
		`DO $$
		DECLARE r record;
		BEGIN
			EXECUTE 'ALTER SCHEMA roborev OWNER TO ` + roleName + `';
			FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = 'roborev' AND tablename <> 'machine_instances' LOOP
				EXECUTE format('ALTER TABLE roborev.%I OWNER TO ` + roleName + `', r.tablename);
			END LOOP;
		END $$;`,
		`REVOKE ALL ON TABLE roborev.machine_instances FROM PUBLIC, ` + roleName,
	} {
		_, err := pg.Pool().Exec(ctx, stmt)
		require.NoError(t, err, "setup statement failed: %s", stmt)
	}

	parsed, err := url.Parse(getTestPostgresURL(t))
	require.NoError(t, err)
	parsed.User = url.UserPassword(roleName, "testpass")
	restrictedURL := parsed.String()

	// Verify the restricted role genuinely gets permission denied (42501) on machine_instances.
	restrictedPool, err := NewPgPool(ctx, restrictedURL, DefaultPgPoolConfig())
	require.NoError(t, err)
	t.Cleanup(func() { restrictedPool.Close() })
	var dummy int
	err = restrictedPool.Pool().QueryRow(ctx, `SELECT 1 FROM machine_instances LIMIT 1`).Scan(&dummy)
	code, isPg := isPgError(err)
	require.True(t, isPg, "expected PostgreSQL error querying machine_instances, got %v", err)
	require.Equal(t, "42501", code)

	// Open a local SQLite DB with one completed review to verify full sync still works.
	db, err := storage.Open(filepath.Join(t.TempDir(), "restricted.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo, err := db.GetOrCreateRepo(filepath.Join(t.TempDir(), "repo"), "https://example.com/restricted-role-repo.git")
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123def456", "Author", "Subject", time.Now().UTC())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   commit.SHA,
		Agent:    "test",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-restricted")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.NoError(t, db.CompleteJob(job.ID, "test", string(testutil.ReviewFixtureJSON("No issues found."))))
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)

	w := NewSyncWorker(db, config.SyncConfig{
		Enabled:     true,
		PostgresURL: restrictedURL,
		MachineName: "restricted-host",
	})
	require.NoError(t, w.SetSkipInitialSync(true))
	require.NoError(t, w.Start())
	t.Cleanup(func() { w.Stop() })

	connected, err := w.connect(ctx, 10*time.Second)
	require.NoError(t, err)
	require.True(t, connected)
	assert.Empty(t, w.DuplicateMachineWarning())

	stats, err := w.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedJobs)
	assert.Equal(t, 1, stats.PushedReviews)
	assert.Empty(t, w.DuplicateMachineWarning())

	var count int
	require.NoError(t, pg.Pool().QueryRow(ctx, `SELECT COUNT(*) FROM reviews WHERE uuid = $1`, review.UUID).Scan(&count))
	assert.Equal(t, 1, count)
}
