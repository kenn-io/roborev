package listing

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// BenchmarkJobSearchByPR measures a pull request search as history grows. Jobs,
// panel runs, and pre-panel CI reviews grow together, so a query that reads the
// PR tables once per job takes about 100 times longer at 50,000 jobs than at
// 5,000.
func BenchmarkJobSearchByPR(b *testing.B) {
	for _, jobs := range []int{5000, 50000} {
		b.Run(fmt.Sprintf("jobs-%d", jobs), func(b *testing.B) {
			db := testutil.OpenTestDB(b)
			opts := []storage.ListJobsOption{
				storage.WithoutPrompt(),
				storage.WithExcludePanelRole(storage.PanelRoleMember),
				storage.WithSearch(fmt.Sprintf("#%d", seedJobSearchHistory(b, db, jobs))),
			}

			b.Run("list", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := ListJobs(db, "", "", 50, 0, opts...)
					require.NoError(b, err)
					require.Len(b, got, 5)
				}
			})
			b.Run("stats", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					stats, err := CountJobStats(db, "", "", opts...)
					require.NoError(b, err)
					require.Equal(b, 5, stats.Done)
				}
			})
		})
	}
}

// seedJobSearchHistory stores a fifth of the jobs as single reviews, half of
// them for CI, and the rest as panel runs of three members and a synthesis job.
// Each pull request has five panel runs. It returns the oldest pull request
// with a panel run. The jobs count must be a multiple of 100.
func seedJobSearchHistory(b *testing.B, db *storage.DB, jobs int) int {
	b.Helper()
	repo, err := db.GetOrCreateRepo(b.TempDir())
	require.NoError(b, err)
	single := jobs / 5
	_, err = db.ExecContext(b.Context(), `
		WITH RECURSIVE sequence(n) AS (
			SELECT 1 UNION ALL SELECT n + 1 FROM sequence WHERE n < ?1
		)
		INSERT INTO review_jobs
			(id, repo_id, git_ref, branch, agent, status, job_type, uuid, panel_run_uuid, panel_role)
		SELECT n, ?2, printf('b%039x..c%039x', n, n), 'feature/work', 'test', 'done',
			CASE WHEN n <= ?3 THEN 'review' WHEN n % 4 = 0 THEN 'synthesis' ELSE 'range' END,
			printf('10000000-0000-4000-8000-%012d', n),
			CASE WHEN n > ?3 THEN printf('20000000-0000-4000-8000-%012d', (n - 1) / 4) END,
			CASE WHEN n <= ?3 THEN NULL WHEN n % 4 = 0 THEN 'synthesis' ELSE 'member' END
		FROM sequence`, jobs, repo.ID, single)
	require.NoError(b, err)
	_, err = db.ExecContext(b.Context(), `
		INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id)
		SELECT 'acme/api', (id - 1) / 20, printf('%040x', id), panel_run_uuid, id
		FROM review_jobs WHERE panel_role = 'synthesis'`)
	require.NoError(b, err)
	_, err = db.ExecContext(b.Context(), `
		INSERT INTO ci_pr_reviews (github_repo, pr_number, head_sha, job_id)
		SELECT 'acme/api', (id - 1) / 20, printf('%040x', id), id
		FROM review_jobs WHERE id <= ?`, single/2)
	require.NoError(b, err)
	return single / 20
}
