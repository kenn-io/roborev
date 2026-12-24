package reports

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// openPanelHistoryDB seeds posted CI panels, each with three members, a
// synthesis job, their reviews, and one experiment assignment.
func openPanelHistoryDB(b *testing.B, panels int) *storage.DB {
	b.Helper()
	db, err := storage.Open(filepath.Join(b.TempDir(), "reviews.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	tx, err := db.BeginTx(b.Context(), nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO repos (id, root_path, name) VALUES (1, '/example/api', 'api')`, nil},
		{`INSERT INTO experiment_definitions VALUES ('exp', 'hash', '{}', '2026-01-01', 'machine', NULL)`, nil},
		{`WITH RECURSIVE panel(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM panel WHERE n < ?),
			slot(i) AS (VALUES (0), (1), (2), (3))
		INSERT INTO review_jobs (repo_id, git_ref, agent, status, job_type, uuid, source,
			panel_run_uuid, panel_name, panel_role, panel_member_name, panel_member_index,
			enqueued_at, started_at, finished_at, agent_invoked, token_usage)
		SELECT 1, 'base..head', 'test', 'done', CASE i WHEN 3 THEN 'synthesis' ELSE 'range' END,
			printf('0000000%d-0000-4000-8000-%012d', i, n), 'ci',
			printf('00000009-0000-4000-8000-%012d', n), 'panel',
			CASE i WHEN 3 THEN 'synthesis' ELSE 'member' END, 'member-' || i, i,
			datetime('2026-01-01', n || ' minutes'), datetime('2026-01-01', n || ' minutes'),
			datetime('2026-01-01', (n + 1) || ' minutes'), 1, '{"has_cost":true,"cost_usd":0.25}'
		FROM panel CROSS JOIN slot`, []any{panels}},
		{`INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, created_at, uuid)
		SELECT id, agent, '', '{"schema_version":2,"summary":"ok","verdict":"pass","findings":[]}', 1,
			finished_at, printf('0000000a-0000-4000-8000-%012d', id)
		FROM review_jobs`, nil},
		{`INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id, posted_at, outcome)
		SELECT 'acme/api', id, 'head-' || id, panel_run_uuid, id, finished_at, ?
		FROM review_jobs WHERE panel_role = 'synthesis'`, []any{cistore.PanelOutcomeReviewPosted}},
		{`INSERT INTO experiment_assignments
		SELECT ?, panel_run_uuid, 'exp', 'experiment', 'subject', 'config', '{}', '2026-01-01', 'machine', NULL
		FROM review_jobs WHERE panel_role = 'synthesis'`, []any{storage.ReviewUnitPanel}},
	} {
		_, err := tx.ExecContext(b.Context(), statement.query, statement.args...)
		require.NoError(b, err)
	}
	require.NoError(b, tx.Commit())
	return db
}

// BenchmarkExportCIMetricsPage reads ten panels from the middle of a growing
// history. Its cost should follow the page size.
func BenchmarkExportCIMetricsPage(b *testing.B) {
	for _, panels := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("panels-%d", panels), func(b *testing.B) {
			db := openPanelHistoryDB(b, panels)
			half, err := ExportCIMetrics(db, ExportCIMetricsOptions{Limit: panels / 2})
			require.NoError(b, err)
			require.NotNil(b, half.NextCursor)
			b.ReportAllocs()
			for b.Loop() {
				page, err := ExportCIMetrics(db, ExportCIMetricsOptions{Limit: 10, Cursor: *half.NextCursor})
				require.NoError(b, err)
				require.Len(b, page.Panels, 10)
			}
		})
	}
}

// BenchmarkExportReviewsPage reads one page of panel reviews with their
// members and experiments.
func BenchmarkExportReviewsPage(b *testing.B) {
	db := openPanelHistoryDB(b, 5000)
	for _, limit := range []int{500, 5000} {
		b.Run(fmt.Sprintf("reviews-%d", limit), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: limit})
				require.NoError(b, err)
				require.Len(b, page.Reviews, limit)
			}
		})
	}
}

// BenchmarkFindingStatsPanels reads statistics for a window of panel reviews.
func BenchmarkFindingStatsPanels(b *testing.B) {
	const panels = 5000
	db := openPanelHistoryDB(b, panels)
	opts := SummaryOptions{AsOf: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	for _, group := range []string{"severity", "arm", "member"} {
		b.Run(group, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				stats, err := GetFindingStats(b.Context(), db, opts, group)
				require.NoError(b, err)
				require.Equal(b, panels, stats.LogicalReviews)
			}
		})
	}
}
