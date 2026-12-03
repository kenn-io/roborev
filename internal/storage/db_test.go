package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoDesignDedup_ConcurrentProducers(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()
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
	defer db.Close()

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
	defer db.Close()
	repoID := createRepo(t, db, "/synthetic/commitless").ID
	commitID := createCommit(t, db, repoID, "dirty").ID
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: repoID, GitRef: "dirty"}))
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: repoID, GitRef: "dirty"}))
	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repoID, CommitID: commitID, GitRef: "dirty", ReviewType: "design"})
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
	defer db.Close()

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
