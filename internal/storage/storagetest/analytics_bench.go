package storagetest

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// AnalyticsBenchmarkJobs and AnalyticsBenchmarkPrompt size the history the
// Analytics benchmarks share. Both tables carry prompt payloads comparable to
// real histories. Those payloads matter: the analytics columns are stored
// after review_jobs.prompt and reviews.prompt, so any query that reads them
// from the table instead of the analytics indexes walks each prompt's
// overflow pages.
const (
	AnalyticsBenchmarkJobs   = 5000
	AnalyticsBenchmarkPrompt = 32 << 10
)

// OpenAnalyticsBenchmarkDB returns an on-disk database holding 60 days of
// finished jobs and reviews that end at the returned time.
func OpenAnalyticsBenchmarkDB(b *testing.B) (*storage.DB, time.Time) {
	const historyDays = 60
	db, err := storage.Open(filepath.Join(b.TempDir(), "reviews.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })

	until := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	prompt := strings.Repeat("p", AnalyticsBenchmarkPrompt)
	tx, err := db.BeginTx(b.Context(), nil)
	require.NoError(b, err)
	repoIDs := make([]int64, 8)
	for i := range repoIDs {
		result, err := tx.ExecContext(b.Context(), `INSERT INTO repos (root_path, name) VALUES (?, ?)`,
			fmt.Sprintf("/synthetic/repo-%d", i), fmt.Sprintf("repo-%d", i))
		require.NoError(b, err)
		repoIDs[i], err = result.LastInsertId()
		require.NoError(b, err)
	}
	sources := []string{storage.JobSourcePostCommit, storage.JobSourceCI, storage.JobSourceAutoDesign, ""}
	statuses := []storage.JobStatus{storage.JobStatusDone, storage.JobStatusDone, storage.JobStatusDone, storage.JobStatusFailed, storage.JobStatusSkipped}
	for i := range AnalyticsBenchmarkJobs {
		finished := until.Add(-time.Duration(i) * (historyDays * 24 * time.Hour / AnalyticsBenchmarkJobs))
		started := finished.Add(-90 * time.Second)
		result, err := tx.ExecContext(b.Context(), `INSERT INTO review_jobs
			(repo_id, git_ref, agent, model, status, enqueued_at, started_at, finished_at,
			 job_type, source, token_usage, agent_invoked)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			repoIDs[i%len(repoIDs)], fmt.Sprintf("sha-%d", i),
			fmt.Sprintf("agent-%d", i%3), fmt.Sprintf("model-%d", i%5), statuses[i%len(statuses)],
			started.Add(-time.Minute).Format(time.RFC3339), started.Format(time.RFC3339),
			finished.Format(time.RFC3339), storage.JobTypeReview, sources[i%len(sources)],
			fmt.Sprintf(`{"cost_usd":%d.25,"has_cost":true,"total_output_tokens":1200}`, i%4))
		require.NoError(b, err)
		jobID, err := result.LastInsertId()
		require.NoError(b, err)
		_, err = tx.ExecContext(b.Context(), `INSERT INTO job_content (job_id, prompt) VALUES (?, zstd_compress(?))`, jobID, prompt)
		require.NoError(b, err)
		_, err = tx.ExecContext(b.Context(), `INSERT INTO reviews (job_id, agent, output, closed, verdict_bool)
			VALUES (?, 'agent', '', ?, ?)`, jobID, i%7 == 0, i%2)
		require.NoError(b, err)
	}
	require.NoError(b, tx.Commit())
	return db, until
}
