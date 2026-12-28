package pgsync

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestGetOrCreateRepoByIdentity(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	t.Run("creates placeholder repo for local identity", func(t *testing.T) {
		localIdentity := "local:my-local-project"

		// Create repo by identity
		repoID, err := GetOrCreateRepoByIdentity(db, localIdentity, "")
		require.NoError(t, err, "GetOrCreateRepoByIdentity failed: %v")

		assert.NotEqual(t, 0, repoID)

		// Verify repo has correct fields
		var rootPath, name, identity string
		err = db.QueryRowContext(t.Context(), `SELECT root_path, name, identity FROM repos WHERE id = ?`, repoID).Scan(&rootPath, &name, &identity)
		require.NoError(t, err, "Query repo failed: %v")

		assert.Equal(t, rootPath, localIdentity)
		// Name is extracted from identity
		assert.Equal(t, "my-local-project", name)
		assert.Equal(t, identity, localIdentity)
	})

	t.Run("returns same ID on subsequent calls", func(t *testing.T) {
		localIdentity := "local:another-project"

		id1, err := GetOrCreateRepoByIdentity(db, localIdentity, "")
		require.NoError(t, err, "First GetOrCreateRepoByIdentity failed: %v")

		id2, err := GetOrCreateRepoByIdentity(db, localIdentity, "")
		require.NoError(t, err, "Second GetOrCreateRepoByIdentity failed: %v")

		assert.Equal(t, id1, id2)
	})

	t.Run("creates different repos for different identities", func(t *testing.T) {
		id1, err := GetOrCreateRepoByIdentity(db, "local:project-a", "")
		require.NoError(t, err, "First GetOrCreateRepoByIdentity failed: %v")

		id2, err := GetOrCreateRepoByIdentity(db, "local:project-b", "")
		require.NoError(t, err, "Second GetOrCreateRepoByIdentity failed: %v")

		assert.NotEqual(t, id1, id2)
	})

	t.Run("works with git URL identities too", func(t *testing.T) {
		gitIdentity := "https://github.com/user/repo.git"

		repoID, err := GetOrCreateRepoByIdentity(db, gitIdentity, "")
		require.NoError(t, err, "GetOrCreateRepoByIdentity failed: %v")

		// Verify identity is set correctly and name is extracted
		var identity, name string
		err = db.QueryRowContext(t.Context(), `SELECT identity, name FROM repos WHERE id = ?`, repoID).Scan(&identity, &name)
		require.NoError(t, err, "Query repo failed: %v")

		assert.Equal(t, identity, gitIdentity)
		assert.Equal(t, "repo", name)
	})

	t.Run("reuses single local repo when one exists", func(t *testing.T) {
		// When exactly one local repo has the identity, use it directly (no placeholder)
		singleIdentity := "git@github.com:org/single-clone-repo.git"

		// Create one local clone with the identity
		result, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)`,
			"/home/user/single-clone", "single-clone", singleIdentity)
		require.NoError(t, err, "Insert single clone failed: %v")

		localRepoID, _ := result.LastInsertId()

		// GetOrCreateRepoByIdentity should return the existing local repo, not create a placeholder
		gotID, err := GetOrCreateRepoByIdentity(db, singleIdentity, "")
		require.NoError(t, err, "GetOrCreateRepoByIdentity failed: %v")

		assert.Equal(t, gotID, localRepoID)

		// Verify no placeholder was created
		var count int
		err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM repos WHERE root_path = ?`, singleIdentity).Scan(&count)
		require.NoError(t, err, "Count query failed: %v")

		assert.Equal(t, 0, count)
	})

	t.Run("creates placeholder when multiple local clones exist", func(t *testing.T) {
		// When multiple local clones have the same identity, create a placeholder
		sharedIdentity := "git@github.com:org/shared-repo.git"

		// Create two local clones with the same identity
		_, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)`,
			"/home/user/clone-1", "clone-1", sharedIdentity)
		require.NoError(t, err, "Insert clone-1 failed: %v")

		_, err = db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)`,
			"/home/user/clone-2", "clone-2", sharedIdentity)
		require.NoError(t, err, "Insert clone-2 failed: %v")

		// GetOrCreateRepoByIdentity should create a placeholder
		placeholderID, err := GetOrCreateRepoByIdentity(db, sharedIdentity, "")
		require.NoError(t, err, "GetOrCreateRepoByIdentity should succeed with duplicates, got: %v")

		// Verify it created a placeholder (root_path == identity)
		var rootPath, name string
		err = db.QueryRowContext(t.Context(), `SELECT root_path, name FROM repos WHERE id = ?`, placeholderID).Scan(&rootPath, &name)
		require.NoError(t, err, "Query placeholder failed: %v")

		assert.Equal(t, rootPath, sharedIdentity)
		assert.Equal(t, "shared-repo", name)

		// Subsequent calls should return the same placeholder
		placeholderID2, err := GetOrCreateRepoByIdentity(db, sharedIdentity, "")
		require.NoError(t, err, "Second GetOrCreateRepoByIdentity failed: %v")

		assert.Equal(t, placeholderID, placeholderID2)
	})

	t.Run("prefers single local repo over existing placeholder", func(t *testing.T) {
		// This tests the fix for review #2658: when a placeholder exists from
		// a previous sync (e.g., when there were 0 clones), but now there's
		// exactly one local repo, we should prefer the local repo.
		placeholderIdentity := "git@github.com:org/placeholder-then-clone.git"

		// First, create a placeholder (simulates sync with no local clone)
		_, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)`,
			placeholderIdentity, "placeholder-then-clone", placeholderIdentity)
		require.NoError(t, err, "Insert placeholder failed: %v")

		// Now create a single local clone (user cloned the repo after syncing)
		result, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)`,
			"/home/user/new-clone", "new-clone", placeholderIdentity)
		require.NoError(t, err, "Insert local clone failed: %v")

		localRepoID, _ := result.LastInsertId()

		// GetOrCreateRepoByIdentity should return the local repo, not the placeholder
		gotID, err := GetOrCreateRepoByIdentity(db, placeholderIdentity, "")
		require.NoError(t, err, "GetOrCreateRepoByIdentity failed: %v")

		assert.Equal(t, gotID, localRepoID)
	})
}

func TestSetRepoIdentity(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	// Create test repo
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err, "GetOrCreateRepo failed: %v")

	// Set identity
	err = SetRepoIdentity(db, repo.ID, "https://github.com/user/repo.git")
	require.NoError(t, err, "SetRepoIdentity failed: %v")

	// Verify via GetRepoByIdentity
	found, err := GetRepoByIdentity(db, "https://github.com/user/repo.git")
	require.NoError(t, err, "GetRepoByIdentity failed: %v")

	assert.NotNil(t, found)
	assert.Equal(t, found.ID, repo.ID)
	assert.Equal(t, "https://github.com/user/repo.git", found.Identity)
}

func TestGetRepoByIdentity_NotFound(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	found, err := GetRepoByIdentity(db, "nonexistent")
	require.NoError(t, err, "GetRepoByIdentity failed: %v")

	assert.Nil(t, found)
}

func TestGetRepoByIdentity_DuplicateError(t *testing.T) {
	t.Parallel()
	// This test verifies GetRepoByIdentity returns an error if duplicates exist.
	// Multiple repos can share the same identity (e.g., multiple clones of the same remote),
	// but GetRepoByIdentity should return an error when asked to find a unique repo.
	db := testutil.OpenTestDB(t)

	// Create two repos with same identity (simulates two clones of the same remote)
	_, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/path1', 'repo1', 'same-id')`)
	require.NoError(t, err, "Failed to insert repo1: %v")

	_, err = db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/path2', 'repo2', 'same-id')`)
	require.NoError(t, err, "Failed to insert repo2: %v")

	// GetRepoByIdentity should return error for duplicates
	_, err = GetRepoByIdentity(db, "same-id")
	require.Error(t, err)
	assert.True(t, regexp.MustCompile(`multiple repos found`).MatchString(err.Error()))
}

func TestSyncRemoteIdentityMatching(t *testing.T) {
	t.Parallel()
	const incoming = "https://example.com/team/project.git"
	for _, tc := range []struct {
		name, checkoutSource, incomingSource string
		identities                           []string
		placeholderBefore, placeholder       bool
		wantIndex                            int
	}{
		{"ssh checkout", "remote", "remote", []string{"git@example.com:team/project.git"}, false, false, 0},
		{"exact wins", "remote", "remote", []string{"git@example.com:team/project.git", incoming}, false, false, 1},
		{"ambiguous", "remote", "remote", []string{"https://EXAMPLE.com/team/project", "git@example.com:team/project.git"}, false, true, 0},
		{"existing placeholder", "remote", "remote", []string{"git@example.com:team/project.git"}, true, false, 0},
		{"explicit checkout", "explicit", "remote", []string{"git@example.com:team/project.git"}, false, true, 0},
		{"unknown checkout", "", "remote", []string{"git@example.com:team/project.git"}, false, true, 0},
		{"explicit job", "remote", "explicit", []string{"git@example.com:team/project.git"}, false, true, 0},
		{"unknown job", "remote", "", []string{"git@example.com:team/project.git"}, false, true, 0},
		{"exact unknown", "explicit", "", []string{incoming}, false, false, 0},
		{"unverified checkout cannot retain source", "", "remote", []string{incoming}, false, true, 0},
		{"explicit URL is opaque", "remote", "explicit", []string{incoming}, false, true, 0},
		{"remote cannot claim explicit ID", "explicit", "remote", []string{incoming}, false, true, 0},
		{"user-relative SSH path", "remote", "remote", []string{"alice@example.com:team/project.git"}, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.OpenTestDB(t)
			if tc.placeholderBefore {
				_, err := GetOrCreateRepoByIdentity(db, incoming, tc.incomingSource)
				require.NoError(t, err)
			}
			var ids []int64
			for _, identity := range tc.identities {
				repo, err := db.GetOrCreateRepo(t.TempDir(), identity, tc.checkoutSource)
				require.NoError(t, err)
				ids = append(ids, repo.ID)
			}
			id, err := GetOrCreateRepoByIdentity(db, incoming, tc.incomingSource)
			require.NoError(t, err)
			if tc.placeholder {
				var root string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT root_path FROM repos WHERE id = ?`, id).Scan(&root))
				assert.Equal(t, incoming, root)
			} else {
				assert.Equal(t, ids[tc.wantIndex], id)
			}
		})
	}
}
