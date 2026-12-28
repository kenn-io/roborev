package reports

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGetLatestLogicalReviewJobOrdersMixedEnqueueTimestampFormats(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo, jobs := storagetest.SeedJobs(t, db, "/tmp/mixed-projection-order", 2)

	_, err := db.ExecContext(t.Context(),
		`UPDATE review_jobs SET branch = ?, enqueued_at = ? WHERE id = ?`,
		"main", "2026-08-14T08:00:00Z", jobs[0].ID,
	)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET branch = ?, enqueued_at = ? WHERE id = ?`,
		"main", "2026-08-14 09:00:00", jobs[1].ID,
	)
	require.NoError(t, err)

	latest, err := GetLatestLogicalReviewJob(db, repo.RootPath, "main")
	require.NoError(t, err)
	assert.Equal(t, jobs[1].ID, latest.ID)
}
