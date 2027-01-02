// Keep this test separate from storage tests that disable SQLite syncing.
package opensync_test

import (
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"go.kenn.io/roborev/internal/storage"
)

func TestOpenPublishesOnlyACompleteDatabase(t *testing.T) {
	const off, full int64 = 0, 2
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(dir, "reviews.db")
	interrupted := errors.New("interrupted")
	interrupt := true
	var setupLevels, levels []driver.Value
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !inTestDir(dsn, dir) {
			return nil
		}
		if interrupt {
			return interrupted
		}
		level, err := queryValue(t, conn, "PRAGMA synchronous")
		if err != nil {
			return err
		}
		if name, _, _ := strings.Cut(dsn, "?"); name != path {
			setupLevels = append(setupLevels, level)
			return nil
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return nil // SQLite opens the empty file to discard stale logs.
		}
		levels = append(levels, level)
		// Check before the final open can finish any missing migrations.
		count, err := queryValue(t, conn, "SELECT COUNT(*) FROM schema_migrations")
		if err != nil {
			return err
		}
		assert.Equal(t, int64(len(storage.SchemaMigrations)), count, "migrations recorded at publication")
		return nil
	})
	// Register the process-wide SQLite hook before other parallel tests run.
	t.Parallel()

	_, err = storage.Open(path)
	require.ErrorIs(t, err, interrupted)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "an interrupted first start leaves no database")

	interrupt = false
	db, err := storage.Open(path)
	require.NoError(t, err)
	defer db.Close()
	require.NotEmpty(t, setupLevels)
	for _, level := range setupLevels {
		assert.Equal(t, off, level)
	}
	require.NotEmpty(t, levels)
	for _, level := range levels {
		assert.Equal(t, full, level)
	}
}

func queryValue(t *testing.T, conn sqlite.ExecQuerierContext, query string) (driver.Value, error) {
	rows, err := conn.QueryContext(t.Context(), query, nil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var row [1]driver.Value
	if err := rows.Next(row[:]); err != nil {
		return nil, err
	}
	return row[0], nil
}

func inTestDir(dsn, dir string) bool {
	if !strings.HasPrefix(dsn, "file:") {
		return strings.HasPrefix(dsn, dir+string(filepath.Separator))
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return false
	}
	if filepath.Separator == '\\' {
		u.Path = strings.TrimPrefix(u.Path, "/")
	}
	return filepath.Dir(filepath.FromSlash(u.Path)) == dir
}
