package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

type columnListFault struct {
	table     string
	failAfter int // < 0 fails Query directly; >= 0 fails Rows.Next after failAfter rows
	err       error
}

type faultConnector struct {
	dsn   string
	fault columnListFault
}

func (c *faultConnector) Connect(context.Context) (driver.Conn, error) {
	base, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &faultConn{Conn: base, fault: c.fault}, nil
}

func (c *faultConnector) Driver() driver.Driver { return &sqlite.Driver{} }

type faultConn struct {
	driver.Conn
	fault columnListFault
}

func (c *faultConn) matches(query string, args []driver.NamedValue) bool {
	if !strings.Contains(query, "pragma_table_info(") || !strings.Contains(query, "SELECT name FROM") {
		return false
	}
	if len(args) == 1 {
		if table, ok := args[0].Value.(string); ok {
			return table == c.fault.table
		}
	}
	return strings.Contains(query, "'"+c.fault.table+"'")
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.matches(query, args) && c.fault.failAfter < 0 {
		return nil, c.fault.err
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if c.matches(query, args) {
		return &faultRows{Rows: rows, failAfter: c.fault.failAfter, err: c.fault.err}, nil
	}
	return rows, nil
}

type faultRows struct {
	driver.Rows
	failAfter int
	seen      int
	err       error
}

func (r *faultRows) Next(dest []driver.Value) error {
	if r.seen >= r.failAfter {
		return r.err
	}
	if err := r.Rows.Next(dest); err != nil {
		return err
	}
	r.seen++
	return nil
}

func openFaultDB(t *testing.T, dbPath string, fault columnListFault) *DB {
	t.Helper()
	sqlDB := sql.OpenDB(&faultConnector{
		dsn:   dbPath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)",
		fault: fault,
	})
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return &DB{DB: sqlDB}
}

func TestTableRebuildColumnReadError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("injected column read error")

	t.Run("migrateJobStatusConstraint aborts on rows.Err and keeps columns", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "status.db")
		setupOldSchemaDB(t, dbPath, `
			CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT UNIQUE NOT NULL, name TEXT NOT NULL);
			CREATE TABLE commits (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL, sha TEXT NOT NULL);
			CREATE TABLE review_jobs (
				id INTEGER PRIMARY KEY,
				repo_id INTEGER NOT NULL REFERENCES repos(id),
				commit_id INTEGER REFERENCES commits(id),
				git_ref TEXT NOT NULL,
				agent TEXT NOT NULL DEFAULT 'codex',
				status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed','canceled')) DEFAULT 'queued',
				enqueued_at TEXT NOT NULL DEFAULT (datetime('now')),
				model TEXT,
				uuid TEXT
			);
		`, `
			INSERT INTO repos (id, root_path, name) VALUES (1, '/repo', 'repo');
			INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, model, uuid)
				VALUES (1, 1, 'abc123', 'codex', 'done', 'gpt-5', 'u-1');
		`)

		db := openFaultDB(t, dbPath, columnListFault{table: "review_jobs", failAfter: 7, err: sentinel})
		err := db.migrateJobStatusConstraint()
		require.ErrorIs(t, err, sentinel)

		var model, jobUUID string
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT model, uuid FROM review_jobs WHERE id = 1`,
		).Scan(&model, &jobUUID))
		assert.Equal(t, "gpt-5", model)
		assert.Equal(t, "u-1", jobUUID)
	})

	t.Run("migrateReviewJobsConstraintsForAutoDesign aborts on rows.Err and keeps columns", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "autodesign.db")
		setupOldSchemaDB(t, dbPath, `
			CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT UNIQUE NOT NULL, name TEXT NOT NULL);
			CREATE TABLE commits (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL, sha TEXT NOT NULL);
			CREATE TABLE review_jobs (
				id INTEGER PRIMARY KEY,
				repo_id INTEGER NOT NULL REFERENCES repos(id),
				commit_id INTEGER REFERENCES commits(id),
				git_ref TEXT NOT NULL,
				agent TEXT NOT NULL DEFAULT 'codex',
				status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed','canceled','applied','rebased')) DEFAULT 'queued',
				enqueued_at TEXT NOT NULL DEFAULT (datetime('now')),
				review_type TEXT,
				model TEXT,
				uuid TEXT
			);
		`, `
			INSERT INTO repos (id, root_path, name) VALUES (1, '/repo', 'repo');
			INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, review_type, model, uuid)
				VALUES (1, 1, 'abc123', 'codex', 'done', 'design', 'gpt-5', 'u-2');
		`)

		db := openFaultDB(t, dbPath, columnListFault{table: "review_jobs", failAfter: 7, err: sentinel})
		err := db.migrateReviewJobsConstraintsForAutoDesign()
		require.ErrorIs(t, err, sentinel)

		var model, jobUUID string
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT model, uuid FROM review_jobs WHERE id = 1`,
		).Scan(&model, &jobUUID))
		assert.Equal(t, "gpt-5", model)
		assert.Equal(t, "u-2", jobUUID)
	})

	for _, tc := range []struct {
		name      string
		failAfter int
	}{
		{name: "query error", failAfter: -1},
		{name: "mid-iteration error", failAfter: 4},
	} {
		t.Run("legacy review_jobs rebuild aborts on "+tc.name, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "legacy-jobs.db")
			setupOldSchemaDB(t, dbPath, `
				CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT UNIQUE NOT NULL, name TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
				CREATE TABLE commits (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL REFERENCES repos(id), sha TEXT NOT NULL, author TEXT NOT NULL, subject TEXT NOT NULL, timestamp TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
				CREATE TABLE review_jobs (
					id INTEGER PRIMARY KEY,
					repo_id INTEGER NOT NULL REFERENCES repos(id),
					commit_id INTEGER REFERENCES commits(id),
					git_ref TEXT NOT NULL,
					agent TEXT NOT NULL DEFAULT 'codex',
					status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed')) DEFAULT 'queued',
					enqueued_at TEXT NOT NULL DEFAULT (datetime('now')),
					started_at TEXT,
					finished_at TEXT,
					worker_id TEXT,
					error TEXT,
					prompt TEXT,
					retry_count INTEGER NOT NULL DEFAULT 0,
					branch TEXT,
					model TEXT,
					output_prefix TEXT
				);
				CREATE TABLE reviews (id INTEGER PRIMARY KEY, job_id INTEGER UNIQUE NOT NULL REFERENCES review_jobs(id), agent TEXT NOT NULL, prompt TEXT NOT NULL, output TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')), closed INTEGER NOT NULL DEFAULT 0);
				CREATE TABLE responses (id INTEGER PRIMARY KEY, commit_id INTEGER REFERENCES commits(id), job_id INTEGER REFERENCES review_jobs(id), responder TEXT NOT NULL, response TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
			`, `
				INSERT INTO repos (id, root_path, name) VALUES (1, '/repo', 'repo');
				INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, branch, model, output_prefix)
					VALUES (1, 1, 'abc123', 'codex', 'done', 'main', 'gpt-5', 'pfx');
			`)

			db := openFaultDB(t, dbPath, columnListFault{table: "review_jobs", failAfter: tc.failAfter, err: sentinel})
			err := db.migrate()
			require.ErrorIs(t, err, sentinel)

			var branch, model, prefix string
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT branch, model, output_prefix FROM review_jobs WHERE id = 1`,
			).Scan(&branch, &model, &prefix))
			assert.Equal(t, "main", branch)
			assert.Equal(t, "gpt-5", model)
			assert.Equal(t, "pfx", prefix)
		})

		t.Run("legacy responses rebuild aborts on "+tc.name, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "legacy-responses.db")
			setupOldSchemaDB(t, dbPath, `
				CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT UNIQUE NOT NULL, name TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
				CREATE TABLE commits (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL REFERENCES repos(id), sha TEXT NOT NULL, author TEXT NOT NULL, subject TEXT NOT NULL, timestamp TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
				CREATE TABLE review_jobs (
					id INTEGER PRIMARY KEY,
					repo_id INTEGER NOT NULL REFERENCES repos(id),
					commit_id INTEGER REFERENCES commits(id),
					git_ref TEXT NOT NULL,
					branch TEXT,
					session_id TEXT,
					agent TEXT NOT NULL DEFAULT 'codex',
					model TEXT,
					provider TEXT,
					requested_model TEXT,
					requested_provider TEXT,
					reasoning TEXT NOT NULL DEFAULT 'thorough',
					status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed','canceled','applied','rebased')) DEFAULT 'queued',
					enqueued_at TEXT NOT NULL DEFAULT (datetime('now')),
					started_at TEXT,
					finished_at TEXT,
					worker_id TEXT,
					error TEXT,
					prompt TEXT,
					retry_count INTEGER NOT NULL DEFAULT 0,
					diff_content TEXT,
					dirty_files TEXT,
					agentic INTEGER NOT NULL DEFAULT 0,
					output_prefix TEXT
				);
				CREATE TABLE reviews (id INTEGER PRIMARY KEY, job_id INTEGER UNIQUE NOT NULL REFERENCES review_jobs(id), agent TEXT NOT NULL, prompt TEXT NOT NULL, output TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')), closed INTEGER NOT NULL DEFAULT 0);
				CREATE TABLE responses (
					id INTEGER PRIMARY KEY,
					commit_id INTEGER NOT NULL REFERENCES commits(id),
					responder TEXT NOT NULL,
					response TEXT NOT NULL,
					created_at TEXT NOT NULL DEFAULT (datetime('now')),
					job_id INTEGER REFERENCES review_jobs(id)
				);
			`, `
				INSERT INTO repos (id, root_path, name) VALUES (1, '/repo', 'repo');
				INSERT INTO commits (id, repo_id, sha, author, subject, timestamp) VALUES (1, 1, 'abc123', 'a', 's', '2026-01-01T00:00:00Z');
				INSERT INTO review_jobs (id, repo_id, commit_id, git_ref, agent, status) VALUES (1, 1, 1, 'abc123', 'codex', 'done');
				INSERT INTO responses (id, commit_id, job_id, responder, response) VALUES (1, 1, 1, 'alice', 'kept');
			`)

			db := openFaultDB(t, dbPath, columnListFault{table: "responses", failAfter: tc.failAfter, err: sentinel})
			err := db.migrate()
			require.ErrorIs(t, err, sentinel)

			var jobID sql.NullInt64
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT job_id FROM responses WHERE id = 1`,
			).Scan(&jobID))
			require.True(t, jobID.Valid)
			assert.Equal(t, int64(1), jobID.Int64)
		})
	}
}
