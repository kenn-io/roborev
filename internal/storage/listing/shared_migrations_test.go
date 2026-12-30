package listing

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

var migratedDBs sync.Map // schema version -> func() ([]byte, error)

// openDBAtVersion returns an empty database that already ran the first version
// migrations. They run once per version; each test gets its own copy.
func openDBAtVersion(t *testing.T, version int) *storage.DB {
	t.Helper()
	build, _ := migratedDBs.LoadOrStore(version, sync.OnceValues(func() ([]byte, error) {
		dir, err := os.MkdirTemp("", "roborev-migrated-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "reviews.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			return nil, err
		}
		// Later tests share the result, so this test's end must not cancel it.
		err = (&storage.DB{DB: raw}).RunSchemaMigrations(context.WithoutCancel(t.Context()), storage.SchemaMigrations[:version])
		if err := errors.Join(err, raw.Close()); err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	}))
	data, err := build.(func() ([]byte, error))()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "reviews.db")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	return &storage.DB{DB: raw}
}
