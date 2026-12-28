package storagetest

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// OpenLegacyContentDB creates a database at schema version 1, the layout
// before job_content: payloads in review_jobs, a second prompt copy in
// reviews, and a third in the legacy_reviews archive that earlier releases
// created.
func OpenLegacyContentDB(t *testing.T) (string, *storage.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	db := &storage.DB{DB: raw}
	require.NoError(t, db.RunSchemaMigrations(t.Context(), storage.SchemaMigrations[:1]))
	_, err = db.ExecContext(t.Context(), `CREATE TABLE legacy_reviews (
		archive_id INTEGER PRIMARY KEY,
		id INTEGER, job_id INTEGER NOT NULL, agent TEXT NOT NULL, prompt TEXT NOT NULL,
		output TEXT NOT NULL, created_at TEXT NOT NULL, closed INTEGER NOT NULL,
		reviewed_file_count INTEGER, excluded_file_count INTEGER, verdict_bool INTEGER,
		structured_output TEXT, uuid TEXT UNIQUE, updated_by_machine_id TEXT,
		updated_at TEXT, synced_at TEXT, migration_error TEXT NOT NULL, resolved_at TEXT)`)
	require.NoError(t, err)
	return path, db
}
