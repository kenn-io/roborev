package jobcost

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

type costPlanQuerier struct {
	storage.Querier
	t *testing.T
}

func (q costPlanQuerier) QueryRow(query string, args ...any) *sql.Row {
	q.t.Helper()
	assert.Contains(q.t, storagetest.QueryPlan(q.t, q.Querier, query, args...), "USING COVERING INDEX idx_review_jobs_cost", query)
	return q.Querier.QueryRow(query, args...)
}

func TestCostAggregateReadsCostIndex(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	for _, tc := range []struct {
		name string
		opts CostOptions
	}{
		{"all", CostOptions{}},
		{"shared history", CostOptions{History: &storage.CheckoutHistory{CheckoutID: 1, RepoIDs: []int64{1, 2}}}},
		{"repo", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}}},
		{"repo branch", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}, Branch: "main"}},
		{"repo empty branch", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}, BranchEmpty: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AggregateCost(costPlanQuerier{Querier: db, t: t}, tc.opts)
			require.NoError(t, err)
		})
	}
}

func TestGetCostAggregate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/cost-repo")

	mkJob := func(sha, branch string, status storage.JobStatus, costJSON string) *storage.ReviewJob {
		commit := storagetest.CreateCommit(t, db, repo.ID, sha)
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, sha)
		storagetest.SetJobStatus(t, db, job.ID, status)
		// Done/failed/canceled rows represent an agent that actually ran, so
		// they carry the agent_invoked marker and count toward cost eligibility.
		// Priced rows also get it via storagetest.SeedCost below; this covers the unpriced
		// ones.
		switch status {
		case storage.JobStatusDone, storage.JobStatusFailed, storage.JobStatusCanceled:
			storagetest.SetJobAgentInvoked(t, db, job.ID)
		}
		if branch != "" {
			storagetest.SetJobBranch(t, db, job.ID, branch)
		}
		if costJSON != "" {
			storagetest.SeedCost(t, db, job.ID, costJSON)
		}
		return job
	}

	// Eligible jobs on branch "feat":
	mkJob("sha-done", "feat", storage.JobStatusDone, `{"cost_usd":1.00,"has_cost":true}`)           // priced
	mkJob("sha-failed", "feat", storage.JobStatusFailed, "")                                        // eligible, unpriced
	mkJob("sha-cancel-run", "feat", storage.JobStatusCanceled, `{"cost_usd":0.50,"has_cost":true}`) // priced
	// Eligible + priced on empty branch:
	mkJob("sha-empty", "", storage.JobStatusDone, `{"cost_usd":0.25,"has_cost":true}`)
	mkJob("sha-partial", "partial", storage.JobStatusDone, `{"cost_usd":0.30,"has_cost":true,"expected_provider_sessions":2,"provider_session_ids":["synthesis-session"]}`)

	// Ineligible jobs:
	mkJob("sha-running", "feat", storage.JobStatusRunning, "") // no finished_at
	mkJob("sha-queued", "feat", storage.JobStatusQueued, "")   // never ran

	skipped := mkJob("sha-skip", "feat", storage.JobStatusDone, `{"cost_usd":9.99,"has_cost":true}`)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status='skipped' WHERE id=?`, skipped.ID)
	require.NoError(t, err)
	nonTerminal := mkJob("sha-running-finished", "feat", storage.JobStatusDone, `{"cost_usd":8.88,"has_cost":true}`)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='running' WHERE id=?`, nonTerminal.ID)
	require.NoError(t, err)

	cq := mkJob("sha-cancel-queue", "feat", storage.JobStatusQueued, "")
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='canceled', started_at=NULL, finished_at=datetime('now') WHERE id=?`, cq.ID)
	require.NoError(t, err)

	// Whole repo: 6 eligible, 4 fully priced, $12.04 including partial cost.
	all, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}})
	require.NoError(t, err)
	assert.Equal(6, all.JobsTotal)
	assert.Equal(4, all.JobsWithCost)
	assert.InDelta(12.04, all.TotalUSD, 0.0001)
	assert.False(all.Complete)

	// Branch "feat": 4 eligible, 3 priced, $11.49.
	feat, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}, Branch: "feat"})
	require.NoError(t, err)
	assert.Equal(4, feat.JobsTotal)
	assert.Equal(3, feat.JobsWithCost)
	assert.InDelta(11.49, feat.TotalUSD, 0.0001)

	// Empty branch only: 1 eligible, 1 priced, $0.25, complete.
	empty, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}, BranchEmpty: true})
	require.NoError(t, err)
	assert.Equal(1, empty.JobsTotal)
	assert.Equal(1, empty.JobsWithCost)
	assert.InDelta(0.25, empty.TotalUSD, 0.0001)
	assert.True(empty.Complete)

	// The backfill sentinel belongs to the same empty-branch cost scope.
	mkJob("sha-none", "(none)", storage.JobStatusDone, `{"cost_usd":0.50,"has_cost":true}`)
	empty, err = GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}, BranchEmpty: true})
	require.NoError(t, err)
	assert.Equal(2, empty.JobsTotal)
	assert.Equal(2, empty.JobsWithCost)
	assert.InDelta(0.75, empty.TotalUSD, 0.0001)
	assert.True(empty.Complete)

	// Empty scope: no eligible jobs.
	none, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{"/tmp/does-not-exist"}})
	require.NoError(t, err)
	assert.Equal(0, none.JobsTotal)
	assert.False(none.Complete)
}

// TestGetCostAggregateEligibility pins which terminal rows count toward the
// cost denominator. A row counts once it proves an agent ran: the
// agent_invoked marker, or (the AgentRanByUsage fallback for historical,
// backfilled, or synced rows written before the marker existed) recorded
// usage. A row counts as priced only when it carries a cost_usd amount.
func TestGetCostAggregateEligibility(t *testing.T) {
	t.Parallel()
	type row struct {
		status storage.JobStatus
		usage  string
		// marked rows are priced the way the worker does (storagetest.SeedCost sets the
		// agent_invoked marker); unmarked usage is written against the session.
		marked bool
	}
	tests := []struct {
		name          string
		rows          []row
		total, priced int
		usd           float64
		complete      bool
	}{
		{
			// A panel synthesis passthrough, an all-failed/all-passed synthesis,
			// or a job that failed before any agent was available can never
			// report cost, so it must not drag coverage below 100%.
			name: "no-agent row excluded",
			rows: []row{
				{status: storage.JobStatusDone, usage: `{"cost_usd":0.50,"has_cost":true}`, marked: true},
				{status: storage.JobStatusDone},
			},
			total: 1, priced: 1, usd: 0.50, complete: true,
		},
		{
			// A pre-agent gate failure (an oversized prompt, a worktree-creation
			// error) never reached MarkJobAgentInvoked.
			name: "pre-agent failure excluded",
			rows: []row{
				{status: storage.JobStatusDone, usage: `{"cost_usd":0.40,"has_cost":true}`, marked: true},
				{status: storage.JobStatusFailed},
			},
			total: 1, priced: 1, usd: 0.40, complete: true,
		},
		{
			name:  "priced row without marker counts",
			rows:  []row{{status: storage.JobStatusDone, usage: `{"cost_usd":0.75,"has_cost":true}`}},
			total: 1, priced: 1, usd: 0.75, complete: true,
		},
		{
			// Leaving a cache-write-only row out would overstate coverage.
			name:  "cache-write-only row without marker counts unpriced",
			rows:  []row{{status: storage.JobStatusDone, usage: `{"cache_creation_tokens":8192}`}},
			total: 1,
		},
		{
			// The agentsview v0.39.0 drift: has_cost with no cost_usd has no
			// dollars to contribute, so counting it as priced would report $0
			// spend and full coverage while real money went unrecorded.
			name:  "flag with no amount is unpriced",
			rows:  []row{{status: storage.JobStatusDone, usage: `{"peak_context_tokens":100,"has_cost":true}`, marked: true}},
			total: 1,
		},
		{
			name: "explicit $0 is a priced free run",
			rows: []row{
				{status: storage.JobStatusDone, usage: `{"peak_context_tokens":100,"has_cost":true}`, marked: true},
				{status: storage.JobStatusDone, usage: `{"peak_context_tokens":100,"cost_usd":0,"has_cost":true}`, marked: true},
			},
			total: 2, priced: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			db := testutil.OpenTestDB(t)
			repo := storagetest.CreateRepo(t, db, "/tmp/cost-eligibility")
			for i, r := range tc.rows {
				sha := fmt.Sprintf("eligibility-sha-%d", i)
				job := storagetest.EnqueueJob(t, db, repo.ID, storagetest.CreateCommit(t, db, repo.ID, sha).ID, sha)
				storagetest.SetJobStatus(t, db, job.ID, r.status)
				switch {
				case r.usage == "":
				case r.marked:
					storagetest.SeedCost(t, db, job.ID, r.usage)
				default:
					sessionID := fmt.Sprintf("sess-unmarked-%d", job.ID)
					storagetest.SetJobSession(t, db, job.ID, sessionID)
					require.NoError(t, db.SaveJobTokenUsage(job.ID, sessionID, r.usage))
				}
			}

			got, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}})
			require.NoError(t, err)
			assert.Equal(tc.total, got.JobsTotal)
			assert.Equal(tc.priced, got.JobsWithCost)
			assert.InDelta(tc.usd, got.TotalUSD, 0.0001)
			assert.Equal(tc.complete, got.Complete)
		})
	}
}

func TestGetCostAggregateMultiRepo(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	mkJob := func(repoID int64, sha, costJSON string) {
		commit := storagetest.CreateCommit(t, db, repoID, sha)
		job := storagetest.EnqueueJob(t, db, repoID, commit.ID, sha)
		storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
		storagetest.SetJobBranch(t, db, job.ID, "feat")
		storagetest.SeedCost(t, db, job.ID, costJSON)
	}

	repoA := storagetest.CreateRepo(t, db, "/tmp/cost-multi-a")
	repoB := storagetest.CreateRepo(t, db, "/tmp/cost-multi-b")
	mkJob(repoA.ID, "multi-a-sha", `{"cost_usd":1.50,"has_cost":true}`)
	mkJob(repoB.ID, "multi-b-sha", `{"cost_usd":2.00,"has_cost":true}`)

	// Both repos on branch "feat": 2 eligible, 2 priced, $3.50, complete.
	both, err := GetCostAggregate(db, CostOptions{
		RepoPaths: []string{repoA.RootPath, repoB.RootPath},
		Branch:    "feat",
	})
	require.NoError(t, err)
	assert.Equal(2, both.JobsTotal)
	assert.Equal(2, both.JobsWithCost)
	assert.InDelta(3.50, both.TotalUSD, 0.0001)
	assert.True(both.Complete)

	// Scoping to one repo proves the IN clause filters.
	onlyA, err := GetCostAggregate(db, CostOptions{
		RepoPaths: []string{repoA.RootPath},
		Branch:    "feat",
	})
	require.NoError(t, err)
	assert.InDelta(1.50, onlyA.TotalUSD, 0.0001)
}

func TestGetCostAggregateIncludesPanelMembers(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/cost-panel")
	commit := storagetest.CreateCommit(t, db, repo.ID, "panel-sha")
	runUUID := storagetest.TestUUID("run-1")

	mkPanelJob := func(role string, costJSON string) *storage.ReviewJob {
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "panel-sha", Agent: "test",
			PanelRunUUID: &runUUID, PanelRole: role,
		})
		require.NoError(t, err)
		storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
		storagetest.SeedCost(t, db, job.ID, costJSON)
		return job
	}

	mkPanelJob("member", `{"cost_usd":0.30,"has_cost":true}`)
	mkPanelJob("member", `{"cost_usd":0.40,"has_cost":true}`)
	mkPanelJob("synthesis", `{"cost_usd":0.10,"has_cost":true}`)

	got, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}})
	require.NoError(t, err)
	assert.Equal(3, got.JobsTotal, "members + synthesis all counted")
	assert.Equal(3, got.JobsWithCost)
	assert.InDelta(0.80, got.TotalUSD, 0.0001)
	assert.True(got.Complete)
}

// TestGetCostAggregateRerunClearsStaleCost guards against attributing a prior
// run's spend to a re-run job. Re-enqueuing must clear token_usage and the
// agent_invoked marker, so a second run that reports no cost is counted as
// eligible-but-unpriced, not as priced.
func TestGetCostAggregateRerunClearsStaleCost(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/cost-rerun")
	commit := storagetest.CreateCommit(t, db, repo.ID, "rerun-sha")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "rerun-sha")

	// First run completes with reported cost.
	storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
	storagetest.SeedCost(t, db, job.ID, `{"cost_usd":5.00,"has_cost":true}`)

	opts := CostOptions{RepoPaths: []string{repo.RootPath}}
	before, err := GetCostAggregate(db, opts)
	require.NoError(t, err)
	assert.Equal(1, before.JobsWithCost, "first run is priced")
	assert.InDelta(5.00, before.TotalUSD, 0.0001)

	// Re-enqueue: this clears the prior attempt's cost and agent-ran marker.
	require.NoError(t, db.ReenqueueJob(job.ID, storage.ReenqueueOpts{}))
	assert.False(storagetest.GetJobAgentInvoked(t, db, job.ID),
		"rerun clears the prior attempt's agent-ran marker")

	// The second run's agent runs (agent_invoked set) but reports no cost.
	storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
	storagetest.SetJobAgentInvoked(t, db, job.ID)

	after, err := GetCostAggregate(db, opts)
	require.NoError(t, err)
	assert.Equal(1, after.JobsTotal, "still eligible after rerun")
	assert.Equal(0, after.JobsWithCost, "stale cost cleared on rerun")
	assert.InDelta(0.0, after.TotalUSD, 0.0001)
	assert.False(after.Complete)

	storagetest.SeedCost(t, db, job.ID, `{"cost_usd":0.25,"has_cost":true}`)
	priced, err := GetCostAggregate(db, opts)
	require.NoError(t, err)
	assert.Equal(CostAggregate{JobsTotal: 1, TotalUSD: 0.25}, priced)
}

func TestCostAggregateDroppedAttempt(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	partial := CostAggregate{JobsTotal: 1, TotalUSD: 0.25}
	full := CostAggregate{JobsTotal: 1, JobsWithCost: 1, TotalUSD: 0.25, Complete: true}
	pending := CostAggregate{JobsTotal: 1}
	for _, tc := range []struct {
		name string
		want CostAggregate
	}{
		{"repeated retry", partial},
		{"usage only", partial},
		{"failover", partial},
		{"update", partial},
		{"restart", partial},
		{"classifier", partial},
		{"before invocation", full},
		{"failed before invocation", pending},
		{"queued", pending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := storagetest.CreateRepo(t, db, "/tmp/dropped-attempt/"+tc.name)
			// Claims and restart recovery span repositories, so leave no jobs behind.
			t.Cleanup(func() {
				_, err := db.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM review_jobs WHERE repo_id = ?", repo.ID)
				require.NoError(t, err)
			})
			var id int64
			var err error
			if tc.name == "classifier" {
				id = storagetest.SeedRunningClassify(t, db, repo.RootPath, "retry-sha", "worker")
				require.NoError(t, db.MarkClassifyAgentInvoked(id, "worker", "test", "", "test"))
			} else {
				_, _, job := storagetest.CreateJobChain(t, db, repo.RootPath, "retry-sha")
				id = job.ID
				_, err = db.ClaimJob("worker")
				require.NoError(t, err)
				if tc.name != "before invocation" {
					storagetest.SeedCost(t, db, id, `{"cost_usd":1,"has_cost":true}`)
				}
			}
			var changed bool
			switch tc.name {
			case "classifier":
				err = db.PromoteClassifyToDesignReview(id, "worker", "test", "")
			case "restart":
				err = db.ResetStaleJobs()
			case "update":
				changed, err = db.RequeueUpdateInterruptedJob(id, "worker")
				require.True(t, changed)
			case "failover":
				changed, err = db.FailoverJobToTarget(t.Context(), id, "worker", "backup", "", "", "", "")
				require.True(t, changed)
			case "usage only":
				// Older jobs recorded usage without an invocation mark.
				storagetest.SetJobStatus(t, db, id, storage.JobStatusDone)
				_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked = 0 WHERE id = ?", id)
				require.NoError(t, err)
				err = db.ReenqueueJob(id, storage.ReenqueueOpts{})
			default:
				changed, err = db.RetryJob(id, "worker", 2, 0)
				require.True(t, changed)
			}
			require.NoError(t, err)
			if tc.name == "repeated retry" {
				_, err = db.ClaimJob("worker")
				require.NoError(t, err)
				changed, err = db.RetryJob(id, "worker", 2, 0)
				require.NoError(t, err)
				require.True(t, changed)
			}
			switch tc.name {
			default:
				storagetest.SetJobStatus(t, db, id, storage.JobStatusDone)
				storagetest.SeedCost(t, db, id, `{"cost_usd":0.25,"has_cost":true}`)
			case "queued":
				// Leave the retry pending.
			case "failed before invocation":
				storagetest.SetJobStatus(t, db, id, storage.JobStatusFailed)
			}
			got, err := GetCostAggregate(db, CostOptions{RepoPaths: []string{repo.RootPath}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
