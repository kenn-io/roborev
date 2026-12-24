package storagetest

import (
	"testing"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func OpenReviewAttemptsTestDB(t *testing.T) *storage.DB {
	t.Helper()
	db := testutil.OpenTestDB(t)
	return db
}
