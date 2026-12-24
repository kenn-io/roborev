package reports

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

// Check the SQL issued by the aggregates, including their status and agent
// predicates, so a competing index cannot silently restore historical scans.
type sincePlanQuerier struct {
	storage.Querier
	t     *testing.T
	index string
}

func (q sincePlanQuerier) check(query string, args []any) {
	q.t.Helper()
	plan := storagetest.QueryPlan(q.t, q.Querier, query, args...)
	if q.index == "" {
		assert.NotContains(q.t, plan, "idx_review_jobs_enqueued_position", query)
		assert.NotContains(q.t, plan, "<expr>>?", query)
		return
	}
	assert.Contains(q.t, plan, "SEARCH j USING INDEX "+q.index, query)
	assert.Contains(q.t, plan, "<expr>>?", query)
}

func (q sincePlanQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	q.check(query, args)
	return q.Querier.Query(query, args...)
}

func (q sincePlanQuerier) QueryRow(query string, args ...any) *sql.Row {
	q.check(query, args)
	return q.Querier.QueryRow(query, args...)
}

func TestSummaryAndCostSinceUseEnqueuedIndex(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, scope := range []struct {
		name   string
		repo   string
		branch string
	}{
		{name: "all"},
		{name: "branch", branch: "selective"},
		{name: "repo", repo: "/tmp/summary-plan"},
		{name: "repo-branch", repo: "/tmp/summary-plan", branch: "main"},
	} {
		t.Run(scope.name, func(t *testing.T) {
			db := testutil.OpenTestDB(t)
			index := "idx_review_jobs_enqueued_position"
			if scope.repo != "" {
				index = "idx_review_jobs_repo_enqueued"
			}
			if scope.repo == "" && scope.branch != "" {
				index = ""
			}
			q := sincePlanQuerier{Querier: db, t: t, index: index}
			from, where, args := summaryWhere(SummaryOptions{Since: since, RepoPath: scope.repo, Branch: scope.branch})
			_, err := summaryOverview(q, from, where, args)
			require.NoError(t, err)
			_, err = summaryVerdicts(q, from, where, args)
			require.NoError(t, err)
			_, err = summaryAgents(q, from, where, args)
			require.NoError(t, err)
			// Exercise the per-agent query even when the aggregate returns no agents.
			_, err = agentMedianDuration(q, from, where, args, "test")
			require.NoError(t, err)
			_, err = summaryDurations(q, from, where, args)
			require.NoError(t, err)
			_, err = summaryJobTypes(q, from, where, args)
			require.NoError(t, err)
			_, err = summaryFailures(q, from, where, args)
			require.NoError(t, err)
			_, err = summaryRepos(q, from, where, args)
			require.NoError(t, err)
			opts := jobcost.CostOptions{Since: since, Branch: scope.branch}
			if scope.repo != "" {
				opts.RepoPaths = []string{scope.repo}
			}
			_, err = jobcost.AggregateCost(q, opts)
			require.NoError(t, err)
			if scope.name == "all" {
				opts.BranchEmpty = true
				q.index = ""
				_, err = jobcost.AggregateCost(q, opts)
				require.NoError(t, err)
			}
			if scope.name == "repo" {
				opts.RepoPaths = append(opts.RepoPaths, "/tmp/another-repo")
				q.index = "idx_review_jobs_repo_enqueued"
				opts.BranchEmpty = true
				_, err = jobcost.AggregateCost(q, opts)
				require.NoError(t, err)
			}
		})
	}
}
