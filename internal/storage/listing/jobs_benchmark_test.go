package listing

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

// Reuse the large-prompt history: queue counts must not walk payload overflow
// pages just to read status, panel role, source, and closed state.
func BenchmarkJobQueue(b *testing.B) {
	db, _ := storagetest.OpenAnalyticsBenchmarkDB(b)
	opts := []storage.ListJobsOption{storage.WithoutPrompt(), storage.WithHideClassifyJobs(), storage.WithExcludePanelRole(storage.PanelRoleMember)}
	b.Run("ListFirstPage", func(b *testing.B) {
		for b.Loop() {
			jobs, err := ListJobs(db, "", "", 51, 0, opts...)
			require.NoError(b, err)
			require.Len(b, jobs, 51)
		}
	})
	b.Run("CountStats", func(b *testing.B) {
		for b.Loop() {
			stats, err := CountJobStats(db, "", "", opts...)
			require.NoError(b, err)
			require.Equal(b, 3000, stats.Done)
		}
	})
}
