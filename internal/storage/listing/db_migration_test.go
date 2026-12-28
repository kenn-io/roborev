package listing

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRepoNameMigration(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)
	dbPath := ""
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&dbPath))
	// Seed the names stored by released versions, without requiring any checkout.
	_, err := db.ExecContext(t.Context(), "DELETE FROM sync_state WHERE key = 'repo_names_from_identity'")
	require.NoError(t, err)
	root := filepath.ToSlash(t.TempDir())
	fixtures := []struct{ root, name, identity, want string }{
		{root + "/worktree-a", "worktree-a", "https://example.com/team/project-a.git", "project-a"},
		{root + "/worktree-b", "worktree-b", "git@example.com:team/project-a.git", "project-a"},
		{root + "/custom", "Custom Project", "https://example.com/team/project-a.git", "Custom Project"},
		{root + "/local", "local", "local://" + root + "/local", "local"},
		{root + "/no-identity", "no-identity", "", "no-identity"},
	}
	var jobIDs []int64
	for _, f := range fixtures {
		result, err := db.ExecContext(t.Context(), "INSERT INTO repos (root_path, name, identity) VALUES (?, ?, ?)", f.root, f.name, f.identity)
		require.NoError(t, err)
		id, err := result.LastInsertId()
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: id, GitRef: "abc123", Agent: "test"})
		require.NoError(t, err)
		jobIDs = append(jobIDs, job.ID)
	}
	storagetest.ForgetSchemaVersion(t, db)
	require.NoError(t, db.Close())
	db, err = storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	for i, f := range fixtures {
		repo, err := db.GetRepoByPath(f.root)
		require.NoError(t, err)
		assert.Equal(f.want, repo.Name)
		assert.Equal(f.root, repo.RootPath)
		assert.Equal(f.identity, repo.Identity)
		job, err := db.GetJobByID(jobIDs[i])
		require.NoError(t, err)
		assert.Equal(f.want, job.RepoName)
		assert.Equal(f.root, job.RepoPath)
	}
	repos, count, err := ListReposWithReviewCounts(db)
	require.NoError(t, err)
	assert.Len(repos, len(fixtures))
	assert.Equal(len(fixtures), count)
	// A later explicit rename must survive subsequent database opens.
	_, err = db.RenameRepo(fixtures[0].root, fixtures[0].name)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = storage.Open(dbPath)
	require.NoError(t, err)
	repo, err := db.GetRepoByPath(fixtures[0].root)
	require.NoError(t, err)
	assert.Equal(fixtures[0].name, repo.Name)
}
