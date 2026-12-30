package storagetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// FeedDocument returns the search feed's source for one document key.
func FeedDocument(db *storage.DB, key string) (*storage.SearchReviewSource, error) {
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

func SeedSearchFeedBase(t *testing.T, db *storage.DB) (int64, int64) {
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
