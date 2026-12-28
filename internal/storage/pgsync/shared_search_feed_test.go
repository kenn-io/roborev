package pgsync

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

type searchFeedFixture struct {
	jobType      string
	status       storage.JobStatus
	gitRef       string
	output       string
	structured   string
	panelRole    string
	panelRunUUID string
	legacy       bool
	noCommit     bool
}

// feedDocument returns the search feed's source for one document key.
func feedDocument(db *storage.DB, key string) (*storage.SearchReviewSource, error) {
	sources, err := db.ListSearchDocuments(context.Background(), 0, 1000)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		if storage.SearchDocumentKey(sources[i].ReviewID, sources[i].ReviewUUID) == key {
			return &sources[i], nil
		}
	}
	return nil, sql.ErrNoRows
}

func seedSearchFeedBase(t *testing.T, db *storage.DB) (int64, int64) {
	t.Helper()
	repoResult, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES ('/synthetic/widgets', 'widgets', 'https://example.invalid/widgets.git')`)
	require.NoError(t, err)
	repoID, err := repoResult.LastInsertId()
	require.NoError(t, err)
	commitResult, err := db.ExecContext(t.Context(), `INSERT INTO commits (repo_id, sha, author, subject, timestamp)
		VALUES (?, 'abc1234567890abcdef1234567890abcdef12345', 'Example Author', 'Improve retry persistence', '2026-09-15T09:00:00Z')`, repoID)
	require.NoError(t, err)
	commitID, err := commitResult.LastInsertId()
	require.NoError(t, err)
	return repoID, commitID
}

func seedSearchFeedReview(t *testing.T, db *storage.DB, repoID, commitID int64, sequence int, fixture searchFeedFixture) int64 {
	t.Helper()
	gitRef := fixture.gitRef
	if gitRef == "" {
		gitRef = "abc1234567890abcdef1234567890abcdef12345"
	}
	var selectedCommit any = commitID
	if fixture.noCommit {
		selectedCommit = nil
	}
	jobUUID := fmt.Sprintf("00000000-0000-4000-8000-%012d", sequence)
	jobResult, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs
			(repo_id, commit_id, git_ref, branch, agent, status, enqueued_at, finished_at,
			 job_type, review_type, uuid, panel_role, panel_run_uuid)
		VALUES (?, ?, ?, 'feature/search', 'codex', ?, '2026-09-15T10:00:00Z',
			'2026-09-15T11:00:00Z', ?, 'security', ?, ?, NULLIF(?, ''))`,
		repoID, selectedCommit, gitRef, fixture.status, fixture.jobType, jobUUID,
		fixture.panelRole, fixture.panelRunUUID)
	require.NoError(t, err)
	jobID, err := jobResult.LastInsertId()
	require.NoError(t, err)

	var reviewUUID any = fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+sequence)
	if fixture.legacy {
		reviewUUID = nil
	}
	var structured any
	if fixture.structured != "" {
		structured = fixture.structured
	}
	reviewResult, err := db.ExecContext(t.Context(), `
		INSERT INTO reviews (job_id, agent, output, structured_output, created_at, closed, uuid)
		VALUES (?, 'codex', ?, ?, '2026-09-15T11:00:00Z', 0, ?)`,
		jobID, fixture.output, structured, reviewUUID)
	require.NoError(t, err)
	reviewID, err := reviewResult.LastInsertId()
	require.NoError(t, err)
	return reviewID
}
