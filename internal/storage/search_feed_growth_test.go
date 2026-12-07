package storage

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchFeedPagingWithoutPlannerStats(t *testing.T) {
	t.Parallel()
	const size = 7
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	seedRangeReviews(t.Context(), t, db, repo.ID, size, "No issues found.")

	// Fresh installs have no ANALYZE statistics to guide SQLite.
	var statsTables int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&statsTables))
	require.Zero(t, statsTables)

	plan := queryPlan(t, db, listSearchDocumentsQuery, 0, 3)
	assert.Contains(t, plan, "SEARCH rv USING INTEGER PRIMARY KEY (rowid>?)")
	assert.NotContains(t, plan, "TEMP B-TREE FOR ORDER BY")

	var cursor int64
	count := 0
	pages := 0
	for {
		page, err := db.ListSearchDocuments(t.Context(), cursor, 3)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		pages++
		count += len(page)
		cursor = page[len(page)-1].ReviewID
	}
	require.Equal(t, size, count)
	require.Equal(t, 3, pages)
}

func BenchmarkSearchFeedPaging(b *testing.B) {
	for _, size := range []int{5000, 50000} {
		b.Run(fmt.Sprintf("reviews=%d", size), func(b *testing.B) {
			db := openTestDB(b)
			b.Cleanup(func() { require.NoError(b, db.Close()) })
			repo, err := db.GetOrCreateRepo(b.TempDir())
			require.NoError(b, err)
			seedRangeReviews(b.Context(), b, db, repo.ID, size, "No issues found.")

			var statsTables int
			require.NoError(b, db.QueryRowContext(b.Context(), `SELECT count(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&statsTables))
			require.Zero(b, statsTables)

			b.ReportAllocs()
			for b.Loop() {
				var cursor int64
				count := 0
				for {
					page, err := db.ListSearchDocuments(b.Context(), cursor, 500)
					require.NoError(b, err)
					if len(page) == 0 {
						break
					}
					count += len(page)
					cursor = page[len(page)-1].ReviewID
				}
				require.Equal(b, size, count)
			}
		})
	}
}
