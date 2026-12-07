package searchindex

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReconcilerInitialMirrorWithoutPlannerStats(t *testing.T) {
	t.Parallel()
	const size = 12
	db := seedCanonicalReconcilerHistory(t, size, 0)
	// A fresh install has no planner statistics.
	var statsTables int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&statsTables))
	require.Zero(t, statsTables)

	index, err := Open(t.Context(), filepath.Join(t.TempDir(), "reviews.search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	r := NewReconciler(db, index, nil, ReconcilerConfig{MirrorPageSize: 4})
	turns := 0
	for more := true; more; {
		more, err = r.reconcileTurn(t.Context())
		require.NoError(t, err)
		turns++
	}
	require.GreaterOrEqual(t, turns, 3)

	health := r.Health()
	require.True(t, health.MirrorComplete)
	require.EqualValues(t, size, health.Indexed)
	var indexed int
	require.NoError(t, index.db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_fts`).Scan(&indexed))
	require.Equal(t, size, indexed)
}

func BenchmarkReconcilerInitialMirror(b *testing.B) {
	for _, size := range []int{10000, 100000} {
		b.Run(fmt.Sprintf("reviews=%d", size), func(b *testing.B) {
			db := seedCanonicalReconcilerHistory(b, size, 0)
			var statsTables int
			require.NoError(b, db.QueryRowContext(b.Context(), `SELECT count(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&statsTables))
			require.Zero(b, statsTables)
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				index, err := Open(b.Context(), filepath.Join(b.TempDir(), "reviews.search.db"))
				require.NoError(b, err)
				r := NewReconciler(db, index, nil, ReconcilerConfig{})
				b.StartTimer()
				for more := true; more; {
					more, err = r.reconcileTurn(b.Context())
					require.NoError(b, err)
				}
				b.StopTimer()
				health := r.Health()
				require.True(b, health.MirrorComplete)
				require.EqualValues(b, size, health.Indexed)
				require.NoError(b, index.Close())
			}
		})
	}
}
