package storage

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenIgnoresLogOfDeletedDatabase(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"direct", "symlink"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "reviews.db")
			path := target
			if name == "symlink" {
				if runtime.GOOS == "windows" {
					t.Skip("Windows keeps the WAL beside the link")
				}
				path = filepath.Join(dir, "link.db")
				require.NoError(t, os.Symlink(filepath.Base(target), path))
			}

			db, err := Open(path)
			require.NoError(t, err)
			createRepo(t, db, "/synthetic/deleted")
			wal, err := os.ReadFile(target + "-wal")
			require.NoError(t, err)
			require.NotEmpty(t, wal)
			require.NoError(t, db.Close())
			require.NoError(t, os.Remove(target))
			require.NoError(t, os.WriteFile(target+"-wal", wal, 0o600))

			db, err = Open(path)
			require.NoError(t, err)
			defer db.Close()
			require.FileExists(t, target)
			repos, err := db.ListRepos()
			require.NoError(t, err)
			assert.Empty(t, repos)
		})
	}
}

func TestOpenPreservesFilesBesideDanglingSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps logs beside the link")
	}
	path := filepath.Join(t.TempDir(), "reviews.db")
	require.NoError(t, os.Symlink("target.db", path))
	files := []string{path + "-journal", path + "-wal"}
	for _, file := range files {
		require.NoError(t, os.WriteFile(file, []byte("unrelated"), 0o600))
	}
	db, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, "unrelated", string(data))
	}
}

func TestOpenSymlinkTargetWithQuestionMark(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows disallows question marks in filenames")
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive?old")
	require.NoError(t, os.Mkdir(archive, 0o700))
	path := filepath.Join(dir, "reviews.db")
	require.NoError(t, os.Symlink(filepath.Join(archive, "reviews.db"), path))

	db, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	assert.NoFileExists(t, filepath.Join(dir, "archive"))
}

func TestOpenKeepsModeOfEmptyFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions")
	}
	path := filepath.Join(t.TempDir(), "reviews.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	db, err := Open(path)
	require.NoError(t, err)
	defer db.Close()
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestAutoDesignDedup_ConcurrentProducers(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repoID := createRepo(t, db, "/synthetic/concurrent").ID
	commitID := createCommit(t, db, repoID, "beef").ID
	const producers = 12
	start := make(chan struct{})
	errs := make(chan error, producers)
	for i := range producers {
		go func() {
			<-start
			if i%2 == 0 {
				_, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repoID, CommitID: commitID, GitRef: "beef", ReviewType: "design"})
				errs <- err
				return
			}
			errs <- db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: repoID, CommitID: commitID, GitRef: "beef"})
		}()
	}
	close(start)
	for range producers {
		require.NoError(t, <-errs)
	}
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE repo_id = ? AND source = 'auto_design'`, repoID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestAutoDesignDedup_ExplicitRowsNotAffected(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repoID := createRepo(t, db, "/tmp/repo-dedup-explicit").ID
	commitID := createCommit(t, db, repoID, "cafe").ID

	_, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type)
		VALUES (?, ?, 'cafe', 'queued', 'design')
	`, repoID, commitID)
	require.NoError(t, err)

	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repoID, CommitID: commitID, GitRef: "cafe", ReviewType: "design"})
	require.NoError(t, err)
	require.NotZero(t, id, "explicit design must not occupy the automatic design slot")
}

func TestAutoDesignDedup_CommitlessIndex(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repoID := createRepo(t, db, "/synthetic/commitless").ID
	commitID := createCommit(t, db, repoID, "beef").ID
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: repoID, GitRef: "beef"}))
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: repoID, GitRef: "beef"}))
	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repoID, CommitID: commitID, GitRef: "beef", ReviewType: "design"})
	require.NoError(t, err)
	assert.Zero(t, id)
	id, err = db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repoID, GitRef: "other", ReviewType: "design"})
	require.NoError(t, err)
	assert.NotZero(t, id)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs`).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestMigration19_Idempotent(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	// First run happens implicitly at openTestDB; run again manually.
	require.NoError(t, db.migrateReviewJobsConstraintsForAutoDesign())
	require.NoError(t, db.migrateReviewJobsConstraintsForAutoDesign())

	// Still accepts skipped + classify.
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO repos (root_path, name) VALUES ('/tmp/r2', 'r2')`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO commits (repo_id, sha, author, subject, timestamp)
		 VALUES (1, 'abc', 'a', 's', '2026-04-17T00:00:00Z')`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status)
		 VALUES (1, 1, 'abc', 'skipped')`)
	require.NoError(t, err)
}
