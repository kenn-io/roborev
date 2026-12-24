package storagetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// ForgetSchemaVersion makes a database look like one written before numbered
// migrations existed, so the next Open runs the baseline migration again.
func ForgetSchemaVersion(t *testing.T, db *storage.DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `DROP TABLE schema_migrations`)
	require.NoError(t, err)
}
