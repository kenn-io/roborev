package storagetest

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func PrepareMigratedDB(
	t *testing.T, dbName, schema, seedData string,
) *storage.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), dbName)
	SetupOldSchemaDB(t, dbPath, schema, seedData)

	db, err := storage.Open(dbPath)
	require.NoError(t, err, "Open() failed after migration")
	t.Cleanup(func() { db.Close() })
	return db
}

func SetupOldSchemaDB(t *testing.T, dbPath string, schema string, seedData string) {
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
