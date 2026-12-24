package listing

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestJobSortKeysMigrationBackfillAndRetry(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted=%t", interrupted), func(t *testing.T) {
			db := openDBAtVersion(t, 25)
			_, jobs := storagetest.SeedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-sort", 3)
			_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status='done', started_at='2026-01-01 00:00:00', finished_at='2026-01-01 00:01:00', token_usage='{"has_cost":true,"cost_usd":1.5}'`)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed, verdict_bool, structured_output) VALUES (?, 'test', 'review', 1, 0, ?), (?, 'test', 'review', 0, 1, ?), (?, 'test', 'No issues found.', 0, NULL, ?)`, jobs[0].ID, sortDoc("\u00a0high\u2003"), jobs[1].ID, `{"findings":["legacy"]}`, jobs[2].ID, sortDoc())
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type='fix' WHERE id=?`, jobs[2].ID)
			require.NoError(t, err)
			if interrupted {
				// Migration 26 can commit before its version row is recorded.
				require.NoError(t, storage.MigrateJobSortKeys(t.Context(), db))
			}
			require.NoError(t, db.RunSchemaMigrations(t.Context(), storage.SchemaMigrations))
			var stale int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE sort_stale = 1`).Scan(&stale))
			assert.Zero(t, stale)
			for range 2 {
				var verdict string
				var closed, findings, elapsed int
				var cost, from float64
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict, sort_closed, sort_cost, sort_findings, sort_elapsed, sort_elapsed_from FROM review_jobs WHERE id=?`, jobs[0].ID).Scan(&verdict, &closed, &cost, &findings, &elapsed, &from))
				assert.Equal(t, "F", verdict)
				assert.Equal(t, 1, closed)
				assert.InDelta(t, 1.5, cost, 0.00001)
				assert.Equal(t, 100000000, findings)
				assert.Equal(t, 60, elapsed)
				assert.InDelta(t, 2461041.5006944444, from, 0.00000001)
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, jobs[1].ID).Scan(&findings))
				assert.Equal(t, -1, findings)
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict FROM review_jobs WHERE id=?`, jobs[2].ID).Scan(&verdict))
				assert.Equal(t, "P", verdict)
				require.NoError(t, storage.MigrateJobSortKeys(t.Context(), db))
			}
			_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output=? WHERE job_id=?`, sortDoc("low"), jobs[1].ID)
			require.NoError(t, err)
			_, err = ListJobs(db, "", "", 1, 0, storage.WithSort(storage.JobSort{Column: storage.JobSortFindings}))
			require.NoError(t, err)
			var findings int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, jobs[1].ID).Scan(&findings))
			assert.Equal(t, 1, findings)
		})
	}
}
