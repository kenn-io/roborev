package storage

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type costPlanQuerier struct {
	querier
	t *testing.T
}

func (q costPlanQuerier) QueryRow(query string, args ...any) *sql.Row {
	q.t.Helper()
	assert.Contains(q.t, queryPlan(q.t, q.querier, query, args...), "USING COVERING INDEX idx_review_jobs_cost", query)
	return q.querier.QueryRow(query, args...)
}

func TestCostAggregateReadsCostIndex(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, tc := range []struct {
		name string
		opts CostOptions
	}{
		{"all", CostOptions{}},
		{"shared history", CostOptions{History: &CheckoutHistory{CheckoutID: 1, RepoIDs: []int64{1, 2}}}},
		{"repo", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}}},
		{"repo branch", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}, Branch: "main"}},
		{"repo empty branch", CostOptions{RepoPaths: []string{"/tmp/cost-plan"}, BranchEmpty: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := costAggregate(costPlanQuerier{querier: db, t: t}, tc.opts)
			require.NoError(t, err)
		})
	}
}

func TestGetCostAggregate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/cost-repo")

	mkJob := func(sha, branch string, status JobStatus, costJSON string) *ReviewJob {
		commit := createCommit(t, db, repo.ID, sha)
		job := enqueueJob(t, db, repo.ID, commit.ID, sha)
		setJobStatus(t, db, job.ID, status)
		// Done/failed/canceled rows represent an agent that actually ran, so
		// they carry the agent_invoked marker and count toward cost eligibility.
		// Priced rows also get it via seedCost below; this covers the unpriced
		// ones.
		switch status {
		case JobStatusDone, JobStatusFailed, JobStatusCanceled:
			setJobAgentInvoked(t, db, job.ID)
		}
		if branch != "" {
			setJobBranch(t, db, job.ID, branch)
		}
		if costJSON != "" {
			seedCost(t, db, job.ID, costJSON)
		}
		return job
	}

	// Eligible jobs on branch "feat":
	mkJob("sha-done", "feat", JobStatusDone, `{"cost_usd":1.00,"has_cost":true}`)           // priced
	mkJob("sha-failed", "feat", JobStatusFailed, "")                                        // eligible, unpriced
	mkJob("sha-cancel-run", "feat", JobStatusCanceled, `{"cost_usd":0.50,"has_cost":true}`) // priced
	// Eligible + priced on empty branch:
	mkJob("sha-empty", "", JobStatusDone, `{"cost_usd":0.25,"has_cost":true}`)
	mkJob("sha-partial", "partial", JobStatusDone, `{"cost_usd":0.30,"has_cost":true,"expected_provider_sessions":2,"provider_session_ids":["synthesis-session"]}`)

	// Ineligible jobs:
	mkJob("sha-running", "feat", JobStatusRunning, "") // no finished_at
	mkJob("sha-queued", "feat", JobStatusQueued, "")   // never ran

	skipped := mkJob("sha-skip", "feat", JobStatusDone, `{"cost_usd":9.99,"has_cost":true}`)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status='skipped' WHERE id=?`, skipped.ID)
	require.NoError(t, err)
	nonTerminal := mkJob("sha-running-finished", "feat", JobStatusDone, `{"cost_usd":8.88,"has_cost":true}`)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='running' WHERE id=?`, nonTerminal.ID)
	require.NoError(t, err)

	cq := mkJob("sha-cancel-queue", "feat", JobStatusQueued, "")
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='canceled', started_at=NULL, finished_at=datetime('now') WHERE id=?`, cq.ID)
	require.NoError(t, err)

	// Whole repo: 6 eligible, 4 fully priced, $12.04 including partial cost.
	all, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}})
	require.NoError(t, err)
	assert.Equal(6, all.JobsTotal)
	assert.Equal(4, all.JobsWithCost)
	assert.InDelta(12.04, all.TotalUSD, 0.0001)
	assert.False(all.Complete)

	// Branch "feat": 4 eligible, 3 priced, $11.49.
	feat, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}, Branch: "feat"})
	require.NoError(t, err)
	assert.Equal(4, feat.JobsTotal)
	assert.Equal(3, feat.JobsWithCost)
	assert.InDelta(11.49, feat.TotalUSD, 0.0001)

	// Empty branch only: 1 eligible, 1 priced, $0.25, complete.
	empty, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}, BranchEmpty: true})
	require.NoError(t, err)
	assert.Equal(1, empty.JobsTotal)
	assert.Equal(1, empty.JobsWithCost)
	assert.InDelta(0.25, empty.TotalUSD, 0.0001)
	assert.True(empty.Complete)

	// The backfill sentinel belongs to the same empty-branch cost scope.
	mkJob("sha-none", "(none)", JobStatusDone, `{"cost_usd":0.50,"has_cost":true}`)
	empty, err = db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}, BranchEmpty: true})
	require.NoError(t, err)
	assert.Equal(2, empty.JobsTotal)
	assert.Equal(2, empty.JobsWithCost)
	assert.InDelta(0.75, empty.TotalUSD, 0.0001)
	assert.True(empty.Complete)

	// Empty scope: no eligible jobs.
	none, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{"/tmp/does-not-exist"}})
	require.NoError(t, err)
	assert.Equal(0, none.JobsTotal)
	assert.False(none.Complete)
}

// TestGetCostAggregateEligibility pins which terminal rows count toward the
// cost denominator. A row counts once it proves an agent ran: the
// agent_invoked marker, or (the agentRanByUsage fallback for historical,
// backfilled, or synced rows written before the marker existed) recorded
// usage. A row counts as priced only when it carries a cost_usd amount.
func TestGetCostAggregateEligibility(t *testing.T) {
	t.Parallel()
	type row struct {
		status JobStatus
		usage  string
		// marked rows are priced the way the worker does (seedCost sets the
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
				{status: JobStatusDone, usage: `{"cost_usd":0.50,"has_cost":true}`, marked: true},
				{status: JobStatusDone},
			},
			total: 1, priced: 1, usd: 0.50, complete: true,
		},
		{
			// A pre-agent gate failure (an oversized prompt, a worktree-creation
			// error) never reached MarkJobAgentInvoked.
			name: "pre-agent failure excluded",
			rows: []row{
				{status: JobStatusDone, usage: `{"cost_usd":0.40,"has_cost":true}`, marked: true},
				{status: JobStatusFailed},
			},
			total: 1, priced: 1, usd: 0.40, complete: true,
		},
		{
			name:  "priced row without marker counts",
			rows:  []row{{status: JobStatusDone, usage: `{"cost_usd":0.75,"has_cost":true}`}},
			total: 1, priced: 1, usd: 0.75, complete: true,
		},
		{
			// Leaving a cache-write-only row out would overstate coverage.
			name:  "cache-write-only row without marker counts unpriced",
			rows:  []row{{status: JobStatusDone, usage: `{"cache_creation_tokens":8192}`}},
			total: 1,
		},
		{
			// The agentsview v0.39.0 drift: has_cost with no cost_usd has no
			// dollars to contribute, so counting it as priced would report $0
			// spend and full coverage while real money went unrecorded.
			name:  "flag with no amount is unpriced",
			rows:  []row{{status: JobStatusDone, usage: `{"peak_context_tokens":100,"has_cost":true}`, marked: true}},
			total: 1,
		},
		{
			name: "explicit $0 is a priced free run",
			rows: []row{
				{status: JobStatusDone, usage: `{"peak_context_tokens":100,"has_cost":true}`, marked: true},
				{status: JobStatusDone, usage: `{"peak_context_tokens":100,"cost_usd":0,"has_cost":true}`, marked: true},
			},
			total: 2, priced: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			db := openTestDB(t)
			repo := createRepo(t, db, "/tmp/cost-eligibility")
			for i, r := range tc.rows {
				sha := fmt.Sprintf("eligibility-sha-%d", i)
				job := enqueueJob(t, db, repo.ID, createCommit(t, db, repo.ID, sha).ID, sha)
				setJobStatus(t, db, job.ID, r.status)
				switch {
				case r.usage == "":
				case r.marked:
					seedCost(t, db, job.ID, r.usage)
				default:
					sessionID := fmt.Sprintf("sess-unmarked-%d", job.ID)
					setJobSession(t, db, job.ID, sessionID)
					require.NoError(t, db.SaveJobTokenUsage(job.ID, sessionID, r.usage))
				}
			}

			got, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}})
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
	db := openTestDB(t)

	mkJob := func(repoID int64, sha, costJSON string) {
		commit := createCommit(t, db, repoID, sha)
		job := enqueueJob(t, db, repoID, commit.ID, sha)
		setJobStatus(t, db, job.ID, JobStatusDone)
		setJobBranch(t, db, job.ID, "feat")
		seedCost(t, db, job.ID, costJSON)
	}

	repoA := createRepo(t, db, "/tmp/cost-multi-a")
	repoB := createRepo(t, db, "/tmp/cost-multi-b")
	mkJob(repoA.ID, "multi-a-sha", `{"cost_usd":1.50,"has_cost":true}`)
	mkJob(repoB.ID, "multi-b-sha", `{"cost_usd":2.00,"has_cost":true}`)

	// Both repos on branch "feat": 2 eligible, 2 priced, $3.50, complete.
	both, err := db.GetCostAggregate(CostOptions{
		RepoPaths: []string{repoA.RootPath, repoB.RootPath},
		Branch:    "feat",
	})
	require.NoError(t, err)
	assert.Equal(2, both.JobsTotal)
	assert.Equal(2, both.JobsWithCost)
	assert.InDelta(3.50, both.TotalUSD, 0.0001)
	assert.True(both.Complete)

	// Scoping to one repo proves the IN clause filters.
	onlyA, err := db.GetCostAggregate(CostOptions{
		RepoPaths: []string{repoA.RootPath},
		Branch:    "feat",
	})
	require.NoError(t, err)
	assert.InDelta(1.50, onlyA.TotalUSD, 0.0001)
}

func TestGetCostAggregateIncludesPanelMembers(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/cost-panel")
	commit := createCommit(t, db, repo.ID, "panel-sha")
	runUUID := testUUID("run-1")

	mkPanelJob := func(role string, costJSON string) *ReviewJob {
		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "panel-sha", Agent: "test",
			PanelRunUUID: &runUUID, PanelRole: role,
		})
		require.NoError(t, err)
		setJobStatus(t, db, job.ID, JobStatusDone)
		seedCost(t, db, job.ID, costJSON)
		return job
	}

	mkPanelJob("member", `{"cost_usd":0.30,"has_cost":true}`)
	mkPanelJob("member", `{"cost_usd":0.40,"has_cost":true}`)
	mkPanelJob("synthesis", `{"cost_usd":0.10,"has_cost":true}`)

	got, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}})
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
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/cost-rerun")
	commit := createCommit(t, db, repo.ID, "rerun-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, "rerun-sha")

	// First run completes with reported cost.
	setJobStatus(t, db, job.ID, JobStatusDone)
	seedCost(t, db, job.ID, `{"cost_usd":5.00,"has_cost":true}`)

	opts := CostOptions{RepoPaths: []string{repo.RootPath}}
	before, err := db.GetCostAggregate(opts)
	require.NoError(t, err)
	assert.Equal(1, before.JobsWithCost, "first run is priced")
	assert.InDelta(5.00, before.TotalUSD, 0.0001)

	// Re-enqueue: this clears the prior attempt's cost and agent-ran marker.
	require.NoError(t, db.ReenqueueJob(job.ID, ReenqueueOpts{}))
	assert.False(getJobAgentInvoked(t, db, job.ID),
		"rerun clears the prior attempt's agent-ran marker")

	// The second run's agent runs (agent_invoked set) but reports no cost.
	setJobStatus(t, db, job.ID, JobStatusDone)
	setJobAgentInvoked(t, db, job.ID)

	after, err := db.GetCostAggregate(opts)
	require.NoError(t, err)
	assert.Equal(1, after.JobsTotal, "still eligible after rerun")
	assert.Equal(0, after.JobsWithCost, "stale cost cleared on rerun")
	assert.InDelta(0.0, after.TotalUSD, 0.0001)
	assert.False(after.Complete)

	seedCost(t, db, job.ID, `{"cost_usd":0.25,"has_cost":true}`)
	priced, err := db.GetCostAggregate(opts)
	require.NoError(t, err)
	assert.Equal(CostAggregate{JobsTotal: 1, TotalUSD: 0.25}, priced)
}

// TestSaveJobTokenUsageIgnoresStaleSession guards the late-write race: a
// delayed token-usage fetch from a completed attempt must not stamp its cost
// onto the row after a rerun cleared it and a new attempt took over under a
// different session.
func TestSaveJobTokenUsageIgnoresStaleSession(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/cost-stale-session")
	commit := createCommit(t, db, repo.ID, "stale-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, "stale-sha")

	// Attempt A runs under "sess-A" and completes; its usage write lands.
	setJobStatus(t, db, job.ID, JobStatusDone)
	setJobSession(t, db, job.ID, "sess-A")
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-A", `{"cost_usd":5.00,"has_cost":true}`))

	// The job is re-enqueued (clearing session_id + token_usage) and a new
	// attempt claims it under "sess-B".
	require.NoError(t, db.ReenqueueJob(job.ID, ReenqueueOpts{}))
	setJobSession(t, db, job.ID, "sess-B")

	// Attempt A's delayed usage fetch finally writes back, keyed by the old
	// session. It must not land.
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-A", `{"cost_usd":5.00,"has_cost":true}`))
	reloaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(reloaded.TokenUsage, "stale write from the prior session is ignored")

	// A write under the current session still updates.
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-B", `{"cost_usd":1.00,"has_cost":true}`))
	reloaded, err = db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Contains(reloaded.TokenUsage, "1.00", "current-session write lands")
}

// TestResetStaleJobsClearsAttemptDataAndPreservesRebuttalSession verifies
// restart recovery clears prior attempt metadata while retaining a rebuttal's
// session.
func TestResetStaleJobsClearsAttemptDataAndPreservesRebuttalSession(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/reset-stale")
	commit := createCommit(t, db, repo.ID, "reset-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, "reset-sha")
	canceled := enqueueJob(
		t, db, repo.ID, createCommit(t, db, repo.ID, "reset-canceled-sha").ID,
		"reset-canceled-sha",
	)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'canceled', worker_id = 'stale-canceled-worker'
		WHERE id = ?
	`, canceled.ID)
	require.NoError(t, err)

	// A running job that already carries a session id, the agent_invoked marker,
	// and a cost (e.g. from a late write that landed on the running re-attempt).
	setJobStatus(t, db, job.ID, JobStatusRunning)
	setJobSession(t, db, job.ID, "sess-stale")
	setJobAgentInvoked(t, db, job.ID)
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-stale", `{"cost_usd":3.00,"has_cost":true}`))

	rebuttal, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, Agent: "test", JobType: JobTypeTask, Prompt: "task", Source: JobSourceRebuttal, SessionID: "original-session"})
	require.NoError(t, err)
	setJobStatus(t, db, rebuttal.ID, JobStatusRunning)

	require.NoError(t, db.ResetStaleJobs())

	reloaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusQueued, reloaded.Status, "running job requeued")
	assert.Empty(reloaded.SessionID, "non-rebuttal session id cleared on restart recovery")
	assert.Empty(reloaded.TokenUsage, "stale cost cleared on restart recovery")
	assert.Empty(reloaded.CommandLine, "stale command line cleared on restart recovery")
	assert.False(getJobAgentInvoked(t, db, job.ID),
		"stale agent-ran marker cleared on restart recovery")
	reloadedRebuttal, err := db.GetJobByID(rebuttal.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusQueued, reloadedRebuttal.Status)
	assert.Equal("original-session", reloadedRebuttal.SessionID)
	var resumed int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT session_resumed FROM review_jobs WHERE id = ?`, rebuttal.ID).Scan(&resumed))
	assert.Equal(1, resumed)

	reloadedCanceled, err := db.GetJobByID(canceled.ID)
	require.NoError(t, err)
	assert.Empty(reloadedCanceled.WorkerID,
		"terminal worker ownership cleared on restart recovery")
}

// TestGetCostAggregateCountsPulledUnpricedJob verifies the agent_invoked marker
// survives a pull from another machine and that a pulled terminal row which ran
// an agent but reported no cost still counts toward the denominator. command_line
// is not synced, so without the synced marker such a row (no usage locally) would
// be invisible to cost coverage. A pulled row that never ran an agent stays out.
func TestGetCostAggregateCountsPulledUnpricedJob(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo, err := db.GetOrCreateRepo("/test/repo-pulled-unpriced")
	require.NoError(t, err)

	ran := time.Now().UTC()

	// A terminal row pulled from another machine that ran an agent but reported
	// no cost. UpsertPulledJob writes the synced agent_invoked marker.
	invoked := PulledJob{
		UUID:            testUUID("pulled-invoked-uuid"),
		RepoIdentity:    "/test/repo-pulled-unpriced",
		GitRef:          "HEAD",
		Agent:           "codex",
		Status:          string(JobStatusDone),
		AgentInvoked:    true,
		StartedAt:       &ran,
		FinishedAt:      &ran,
		SourceMachineID: testUUID("machine-a"),
		EnqueuedAt:      ran,
		UpdatedAt:       ran,
	}
	require.NoError(t, db.UpsertPulledJob(invoked, repo.ID, nil))

	// A terminal row that never ran an agent (no marker, no usage) stays out of
	// the denominator even though it synced from the same machine.
	noAgent := invoked
	noAgent.UUID = testUUID("pulled-no-agent-uuid")
	noAgent.AgentInvoked = false
	require.NoError(t, db.UpsertPulledJob(noAgent, repo.ID, nil))

	got, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}})
	require.NoError(t, err)
	assert.Equal(1, got.JobsTotal, "pulled agent-invoked row counts; no-agent row excluded")
	assert.Equal(0, got.JobsWithCost, "row ran an agent but reported no cost")
	assert.InDelta(0.0, got.TotalUSD, 0.0001)
	assert.False(got.Complete, "coverage is incomplete with an unpriced eligible row")
}

func TestCostAggregateDroppedAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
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
			repo := createRepo(t, db, "/tmp/dropped-attempt/"+tc.name)
			// Claims and restart recovery span repositories, so leave no jobs behind.
			t.Cleanup(func() {
				_, err := db.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM review_jobs WHERE repo_id = ?", repo.ID)
				require.NoError(t, err)
			})
			var id int64
			var err error
			if tc.name == "classifier" {
				id = seedRunningClassify(t, db, repo.RootPath, "retry-sha", "worker")
				require.NoError(t, db.MarkClassifyAgentInvoked(id, "worker", "test", "", "test"))
			} else {
				_, _, job := createJobChain(t, db, repo.RootPath, "retry-sha")
				id = job.ID
				_, err = db.ClaimJob("worker")
				require.NoError(t, err)
				if tc.name != "before invocation" {
					seedCost(t, db, id, `{"cost_usd":1,"has_cost":true}`)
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
				changed, err = db.FailoverJobToTarget(t.Context(), id, "worker", "backup", "", "", "")
				require.True(t, changed)
			case "usage only":
				// Older jobs recorded usage without an invocation mark.
				setJobStatus(t, db, id, JobStatusDone)
				_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked = 0 WHERE id = ?", id)
				require.NoError(t, err)
				err = db.ReenqueueJob(id, ReenqueueOpts{})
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
				setJobStatus(t, db, id, JobStatusDone)
				seedCost(t, db, id, `{"cost_usd":0.25,"has_cost":true}`)
			case "queued":
				// Leave the retry pending.
			case "failed before invocation":
				setJobStatus(t, db, id, JobStatusFailed)
			}
			got, err := db.GetCostAggregate(CostOptions{RepoPaths: []string{repo.RootPath}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
