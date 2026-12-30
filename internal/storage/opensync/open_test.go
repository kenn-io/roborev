// Keep this test separate from storage tests that disable SQLite syncing.
package opensync_test

import (
	"database/sql/driver"
	"errors"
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
	const full int64 = 2
	path := filepath.Join(t.TempDir(), "reviews.db")
	interrupted := errors.New("interrupted")
	interrupt := true
	var levels []driver.Value
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if interrupt {
			return interrupted
		}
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

	_, err := storage.Open(path)
	require.ErrorIs(t, err, interrupted)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "an interrupted first start leaves no database")

	interrupt = false
	db, err := storage.Open(path)
	require.NoError(t, err)
	defer db.Close()
	for range 2 {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
	}
	require.GreaterOrEqual(t, len(levels), 2)
	for _, level := range levels {
		assert.Equal(t, full, level)
	}
}
