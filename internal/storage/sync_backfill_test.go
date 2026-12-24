package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoIdentitySourceBackfillCursor(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	const cursor = "generation:42"
	_, err := db.ExecContext(t.Context(), `INSERT OR REPLACE INTO sync_state (key, value) VALUES (?, ?)`, JobIdentitySourceBackfill, cursor)
	require.NoError(t, err)

	root := t.TempDir()
	const identity = "https://example.com/team/project.git"
	repo, err := db.GetOrCreateRepo(root, identity, "remote")
	require.NoError(t, err)
	assert.Equal(t, "remote", repo.IdentitySource)
	var got string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, JobIdentitySourceBackfill).Scan(&got))
	assert.Equal(t, cursor, got)

	repo, err = db.GetOrCreateRepo(root, identity, "explicit")
	require.NoError(t, err)
	assert.Equal(t, "explicit", repo.IdentitySource)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, JobIdentitySourceBackfill).Scan(&got))
	assert.NotEqual(t, cursor, got)

	legacyRoot := t.TempDir()
	_, err = db.GetOrCreateRepo(legacyRoot, identity)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE sync_state SET value = ? WHERE key = ?`, cursor, JobIdentitySourceBackfill)
	require.NoError(t, err)
	repo, err = db.GetOrCreateRepo(legacyRoot, identity, "remote")
	require.NoError(t, err)
	assert.Equal(t, "remote", repo.IdentitySource)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, JobIdentitySourceBackfill).Scan(&got))
	assert.NotEqual(t, cursor, got)
}
