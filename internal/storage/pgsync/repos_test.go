package pgsync

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestMoveRepo(t *testing.T) {
	t.Parallel()
	t.Run("updates root_path", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "move-test")
		newPath := filepath.Join(t.TempDir(), "new-location")

		err := db.MoveRepo(repo.ID, newPath, "")
		require.NoError(t, err)

		updated, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err)
		assert.Equal(t, filepath.ToSlash(newPath), updated.RootPath)
	})

	t.Run("updates identity when provided", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "move-identity-test")
		newPath := filepath.Join(t.TempDir(), "new-location")
		newIdentity := "local://" + filepath.ToSlash(newPath)

		err := db.MoveRepo(repo.ID, newPath, newIdentity)
		require.NoError(t, err)

		updated, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err)
		assert.Equal(t, filepath.ToSlash(newPath), updated.RootPath)

		// Verify identity was updated
		fetched, err := GetRepoByIdentity(db, newIdentity)
		require.NoError(t, err)
		require.NotNil(t, fetched)
		assert.Equal(t, repo.ID, fetched.ID)
	})

	t.Run("preserves the source of an unchanged identity", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		repo, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:org/project.git", "remote")
		require.NoError(t, err)
		require.NoError(t, db.MoveRepo(repo.ID, t.TempDir(), repo.Identity))
		moved, err := GetRepoByIdentity(db, repo.Identity)
		require.NoError(t, err)
		require.NotNil(t, moved)
		assert.Equal(t, "remote", moved.IdentitySource)
	})

	t.Run("preserves jobs after move", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "move-jobs-test")
		commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")
		_ = commit

		// Verify a job exists for this repo
		var beforeCount int
		err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, repo.ID).Scan(&beforeCount)
		require.NoError(t, err)
		assert.Equal(t, 1, beforeCount)

		newPath := filepath.Join(t.TempDir(), "moved-repo")
		err = db.MoveRepo(repo.ID, newPath, "")
		require.NoError(t, err)

		// Commits remain associated by repo_id
		var afterCount int
		err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, repo.ID).Scan(&afterCount)
		require.NoError(t, err)
		assert.Equal(t, 1, afterCount)
	})

	t.Run("returns ErrRepoPathConflict when another repo has the target path", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repoA := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo-a"))
		repoB := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo-b"))

		err := db.MoveRepo(repoA.ID, repoB.RootPath, "")
		require.ErrorIs(t, err, storage.ErrRepoPathConflict)

		// Verify repo-a was not modified
		unchanged, err := db.GetRepoByID(repoA.ID)
		require.NoError(t, err)
		assert.Equal(t, repoA.RootPath, unchanged.RootPath)
	})

	t.Run("returns ErrRepoPathConflict for normalized Windows target path", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repoA := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo-a"))
		_, err := db.ExecContext(t.Context(),
			`INSERT INTO repos (root_path, name) VALUES (?, ?)`,
			`C:/Users/dev/workspace/repo-b`,
			"repo-b",
		)
		require.NoError(t, err)

		err = db.MoveRepo(repoA.ID, `C:\Users\dev\workspace\repo-b`, "")
		require.ErrorIs(t, err, storage.ErrRepoPathConflict)

		unchanged, err := db.GetRepoByID(repoA.ID)
		require.NoError(t, err)
		assert.Equal(t, repoA.RootPath, unchanged.RootPath)
	})

	t.Run("moving to same path is a no-op", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "move-same-path-test")

		err := db.MoveRepo(repo.ID, repo.RootPath, "")
		require.NoError(t, err)

		updated, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err)
		assert.Equal(t, repo.RootPath, updated.RootPath)
	})
}

func TestListRepos(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	t.Run("empty database", func(t *testing.T) {
		repos, err := db.ListRepos()
		require.NoError(t, err, "ListRepos failed: %v")

		assert.Empty(t, repos)
	})

	// Create repos
	a := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo-a"))
	require.NoError(t, SetRepoIdentity(db, a.ID, "example.org/team/repo-a"))
	storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo-b"))

	t.Run("lists repos in order", func(t *testing.T) {
		repos, err := db.ListRepos()
		require.NoError(t, err, "ListRepos failed: %v")

		require.Len(t, repos, 2)
		assert.Equal(t, "example.org/team/repo-a", repos[0].Identity)
		assert.Equal(t, "repo-b", repos[1].Name)
		assert.Empty(t, repos[1].Identity)
	})
}

func TestGetRepoByID(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "getbyid-test")
	const identity = "https://github.com/acme/api.git"
	require.NoError(t, SetRepoIdentity(db, repo.ID, identity))

	t.Run("found", func(t *testing.T) {
		found, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err, "GetRepoByID failed: %v")

		assert.Equal(t, found.ID, repo.ID)
		assert.Equal(t, found.RootPath, repo.RootPath)
		assert.Equal(t, identity, found.Identity)
	})

	t.Run("not found", func(t *testing.T) {
		_, err := db.GetRepoByID(99999)
		require.Error(t, err)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}

func TestRemoteHistoryIsSeparateFromIdenticalExplicitID(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	ctx := t.Context()
	const origin = "http://example.com/team/project.git"
	legacy, err := GetOrCreateRepoByIdentity(db, origin, "")
	require.NoError(t, err)
	explicit, err := db.GetOrCreateRepo(t.TempDir(), origin, "explicit")
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: explicit.ID, GitRef: "abc123", Agent: "test", JobType: storage.JobTypeReview})
	require.NoError(t, err)

	fresh := storage.Repo{RootPath: t.TempDir(), Identity: origin, IdentitySource: "remote"}
	ids, err := db.HistoryRepoIDs(ctx, fresh)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{legacy}, ids)
	remote, err := db.GetOrCreateRepo(fresh.RootPath, origin, "remote")
	require.NoError(t, err)
	clone, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
	require.NoError(t, err)
	ids, err = db.HistoryRepoIDs(ctx, *remote)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{legacy, remote.ID, clone.ID}, ids)
	ids, err = db.HistoryRepoIDs(ctx, *explicit)
	require.NoError(t, err)
	assert.Equal(t, []int64{explicit.ID}, ids)

	opts := storage.EnqueueOpts{RepoID: remote.ID, GitRef: "abc123", Agent: "test", JobType: storage.JobTypeReview}
	_, duplicate, err := db.EnqueuePostCommitJob(ctx, opts)
	require.NoError(t, err)
	assert.False(t, duplicate)
	opts.RepoID = clone.ID
	_, duplicate, err = db.EnqueuePostCommitJob(ctx, opts)
	require.NoError(t, err)
	assert.True(t, duplicate)
}
