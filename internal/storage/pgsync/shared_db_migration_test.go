package pgsync

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func setupOldSchemaDB(t *testing.T, dbPath string, schema string, seedData string) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)")
	require.NoError(t, err, "Failed to open raw DB")
	defer rawDB.Close()

	_, err = rawDB.ExecContext(t.Context(), schema)
	require.NoError(t, err, "Failed to create old schema")
	if seedData != "" {
		_, err = rawDB.ExecContext(t.Context(), seedData)
		require.NoError(t, err, "Failed to insert seed data")
	}
}

const legacyReviewJobSchema = `
	CREATE TABLE repos (
		id INTEGER PRIMARY KEY,
		root_path TEXT UNIQUE NOT NULL,
		name TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE TABLE commits (
		id INTEGER PRIMARY KEY,
		repo_id INTEGER NOT NULL REFERENCES repos(id),
		sha TEXT UNIQUE NOT NULL,
		author TEXT NOT NULL,
		subject TEXT NOT NULL,
		timestamp TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT (datetime('now'))
	);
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
		retry_count INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE reviews (
		id INTEGER PRIMARY KEY,
		job_id INTEGER UNIQUE NOT NULL REFERENCES review_jobs(id),
		agent TEXT NOT NULL,
		prompt TEXT NOT NULL,
		output TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		addressed INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE responses (
		id INTEGER PRIMARY KEY,
		commit_id INTEGER NOT NULL REFERENCES commits(id),
		responder TEXT NOT NULL,
		response TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE INDEX idx_review_jobs_status ON review_jobs(status);
`

const legacyReviewJobSeed = `
	INSERT INTO repos (id, root_path, name) VALUES (1, '/tmp/test', 'test');
	INSERT INTO commits (id, repo_id, sha, author, subject, timestamp)
		VALUES (1, 1, 'abc123', 'Author', 'Subject', '2024-01-01');
	INSERT INTO review_jobs (id, repo_id, commit_id, git_ref, agent, status, enqueued_at)
		VALUES (1, 1, 1, 'abc123', 'codex', 'done', '2024-01-01');
	INSERT INTO reviews (id, job_id, agent, prompt, output)
		VALUES (1, 1, 'codex', 'test prompt', 'test output');
`

func prepareMigratedDB(
	t *testing.T, dbName, schema, seedData string,
) *storage.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), dbName)
	setupOldSchemaDB(t, dbPath, schema, seedData)

	db, err := storage.Open(dbPath)
	require.NoError(t, err, "Open() failed after migration")
	t.Cleanup(func() { db.Close() })
	return db
}
