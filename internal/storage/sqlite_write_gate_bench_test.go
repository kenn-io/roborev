//go:build unix

package storage

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkIdleWorkerPoll measures the queries an idle daemon worker repeats
// every poll interval, reporting process CPU per poll alongside wall time.
func BenchmarkIdleWorkerPoll(b *testing.B) {
	db := openTestDB(b)
	repo, err := db.GetOrCreateRepo(b.TempDir())
	require.NoError(b, err)
	for range 1000 {
		job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
		require.NoError(b, err)
		_, err = db.ExecContext(b.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
		require.NoError(b, err)
	}
	// RunParallel goroutines may not stop the benchmark, so poll reports.
	poll := func(b *testing.B) {
		paused, err := db.IsQueuePaused()
		if err != nil || paused {
			b.Errorf("IsQueuePaused = %v, %v", paused, err)
		}
		if job, err := db.ClaimJobContext(b.Context(), "bench-worker"); err != nil || job != nil {
			b.Errorf("ClaimJobContext = %v, %v", job, err)
		}
	}

	b.Run("serial", func(b *testing.B) {
		before := processCPU(b)
		for b.Loop() {
			poll(b)
		}
		b.ReportMetric(float64(processCPU(b)-before)/float64(b.N), "cpu-ns/op")
	})
	b.Run("parallel", func(b *testing.B) {
		before := processCPU(b)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				poll(b)
			}
		})
		b.ReportMetric(float64(processCPU(b)-before)/float64(b.N), "cpu-ns/op")
	})
}

func processCPU(b *testing.B) time.Duration {
	var usage syscall.Rusage
	require.NoError(b, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}
