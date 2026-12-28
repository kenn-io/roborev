package storage

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractRepoNameFromIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		identity string
		expected string
	}{
		// SSH format
		{"git@github.com:org/repo.git", "repo"},
		{"git@github.com:user/my-project.git", "my-project"},
		{"git@gitlab.com:group/subgroup/repo.git", "repo"},

		// HTTPS format
		{"https://github.com/org/repo.git", "repo"},
		{"https://github.com/org/repo", "repo"},
		{"https://github.com/example/slashed/", "slashed"},
		{"https://gitlab.com/group/subgroup/project.git", "project"},

		// Local format
		{"local:my-project", "my-project"},
		{"local:another-repo", "another-repo"},
		{`local://C:\work\repo`, "repo"},
		{`local://C:\work/repo`, "repo"},
		{`local://C:\work\repo\`, "repo"},
		{"local:///work/repo", "repo"},
		{"/work/project/.", "project"},
		{"/work/project/subdir/..", "project"},

		// Edge cases
		{"repo.git", "repo"},
		{"repo", "repo"},
		{"", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.identity, func(t *testing.T) {
			got := ExtractRepoNameFromIdentity(tt.identity)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestCommitsMigration_SameSHADifferentRepos(t *testing.T) {
	t.Parallel()
	// This test creates an old-schema database manually, runs migration,
	// and verifies that the same SHA can now exist in different repos.
	dbPath := filepath.Join(t.TempDir(), "test.db")

	// Create database with old schema (sha TEXT UNIQUE NOT NULL)
	rawDB, err := openRawDB(dbPath)
	require.NoError(t, err, "Failed to open raw database: %v")

	// Create old schema with UNIQUE(sha) constraint
	setupLegacySchema(t, rawDB, legacySchemaV1DDL)

	// Insert two repos
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO repos (root_path, name) VALUES ('/repo1', 'repo1')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert repo1: %v")
	}
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO repos (root_path, name) VALUES ('/repo2', 'repo2')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert repo2: %v")
	}

	// Insert a commit in repo1
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO commits (repo_id, sha, author, subject, timestamp) VALUES (1, 'abc123', 'Author', 'Subject', '2024-01-01T00:00:00Z')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert commit in repo1: %v")
	}

	// Verify old schema prevents same SHA in different repo
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO commits (repo_id, sha, author, subject, timestamp) VALUES (2, 'abc123', 'Author', 'Subject', '2024-01-01T00:00:00Z')`)
	if err == nil {
		rawDB.Close()
		require.Error(t, err, "Expected error inserting duplicate SHA in old schema, but got none")
	}

	rawDB.Close()

	// Now open with our storage.Open which runs migrations
	db, err := Open(dbPath)
	require.NoError(t, err, "Failed to open database with migrations: %v")

	defer db.Close()

	// After migration, same SHA in different repo should work
	_, err = db.ExecContext(t.Context(), `INSERT INTO commits (repo_id, sha, author, subject, timestamp) VALUES (2, 'abc123', 'Author', 'Subject', '2024-01-01T00:00:00Z')`)
	require.NoError(t, err, "After migration, same SHA in different repo should succeed: %v")

	// Verify both commits exist
	var count int
	err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE sha = 'abc123'`).Scan(&count)
	require.NoError(t, err, "Failed to count commits: %v")

	assert.Equal(t, 2, count)

	// Verify duplicate in same repo is still rejected
	_, err = db.ExecContext(t.Context(), `INSERT INTO commits (repo_id, sha, author, subject, timestamp) VALUES (1, 'abc123', 'Author', 'Subject', '2024-01-01T00:00:00Z')`)
	require.Error(t, err, "Expected error inserting duplicate SHA in same repo, but got none")
}

func TestDuplicateRepoIdentity_MigrationSuccess(t *testing.T) {
	t.Parallel()
	// This test verifies that migration succeeds even when duplicate
	// repos.identity values exist. Multiple clones of the same repo
	// should be allowed (fix for https://github.com/kenn-io/roborev/issues/131).
	dbPath := filepath.Join(t.TempDir(), "test.db")

	rawDB, err := openRawDB(dbPath)
	require.NoError(t, err, "Failed to open raw database: %v")

	// Create schema with identity column but no index (simulates partial migration)
	setupLegacySchema(t, rawDB, legacySchemaV2DDL)

	// Insert two repos with the same identity (e.g., two clones of same remote)
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/repo1', 'repo1', 'git@github.com:org/repo.git')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert repo1: %v")
	}
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/repo2', 'repo2', 'git@github.com:org/repo.git')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert repo2: %v")
	}

	rawDB.Close()

	// Now open with storage.Open which runs migrations - should succeed
	db, err := Open(dbPath)
	require.NoError(t, err, "Expected migration to succeed with duplicate identities, but got error: %v")

	defer db.Close()

	// Verify both repos exist
	repos, err := db.ListRepos()
	require.NoError(t, err, "ListRepos failed: %v")

	assert.Len(t, repos, 2)
}

func TestUniqueIndexMigration(t *testing.T) {
	t.Parallel()
	// This test verifies that an existing database with the old UNIQUE index
	// on repos.identity is properly migrated to a non-unique index.
	// See: https://github.com/kenn-io/roborev/issues/131
	dbPath := filepath.Join(t.TempDir(), "test.db")

	rawDB, err := openRawDB(dbPath)
	require.NoError(t, err, "Failed to open raw database: %v")

	// Create schema with identity column AND the old unique index
	setupLegacySchema(t, rawDB, legacySchemaV3DDL)

	// Insert one repo
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/repo1', 'repo1', 'git@github.com:org/repo.git')`)
	if err != nil {
		rawDB.Close()
		require.NoError(t, err, "Failed to insert repo1: %v")
	}

	rawDB.Close()

	// Open with storage.Open which runs migrations
	db, err := Open(dbPath)
	require.NoError(t, err, "Migration failed: %v")

	// Verify we can now insert a second repo with the same identity
	// (this would fail if the unique index wasn't converted to non-unique)
	_, err = db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/repo2', 'repo2', 'git@github.com:org/repo.git')`)
	if err != nil {
		db.Close()
		require.NoError(t, err, "Inserting second repo with same identity should succeed after migration, but got: %v")
	}

	db.Close()
}
