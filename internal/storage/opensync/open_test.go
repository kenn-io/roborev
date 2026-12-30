// Keep this test separate from storage tests that disable SQLite syncing.
package opensync_test

import (
	"database/sql/driver"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"go.kenn.io/roborev/internal/storage"
)

func TestOpenRelaxesSyncingOnlyWhileCreatingSchema(t *testing.T) {
	const normal, full int64 = 1, 2
	path := filepath.Join(t.TempDir(), "reviews.db")

	var levels []driver.Value
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !strings.HasPrefix(dsn, path+"?") {
			return nil
		}
		rows, err := conn.QueryContext(t.Context(), "PRAGMA synchronous", nil)
		if err != nil {
			return err
		}
		defer rows.Close()
		var row [1]driver.Value
		if err := rows.Next(row[:]); err != nil {
			return err
		}
		levels = append(levels, row[0])
		return nil
	})
	// Register the process-wide SQLite hook before other parallel tests run.
	t.Parallel()

	check := func(want ...driver.Value) {
		t.Helper()
		levels = nil
		db, err := storage.Open(path)
		require.NoError(t, err)
		defer db.Close()
		for range 2 {
			conn, err := db.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			var level int64
			require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&level))
			assert.Equal(t, full, level)
		}
		assert.Equal(t, want, slices.Compact(levels))
	}
	check(normal, full)
	check(full)
}
