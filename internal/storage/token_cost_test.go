package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenCostCandidateQueriesSeekStartedAtIndex(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, tc := range []struct {
		name  string
		build func(int64, int, time.Time, uuid.UUID) (string, []any)
	}{
		{"costs", listTokenCostCandidatesQuery},
		{"logs", listTokenUsageLogCandidatesQuery},
		{"due costs", func(afterJobID int64, limit int, startedAfter time.Time, machineID uuid.UUID) (string, []any) {
			return listDueTokenCostCandidatesQuery(afterJobID, limit, startedAfter, time.Now(), machineID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args := tc.build(0, 20, cutoff, machineID)
			plan := queryPlan(t, db, query, args...)
			assert.Contains(t, plan, "SEARCH j USING INDEX idx_review_jobs_source_started (source_machine_id=? AND <expr>>?)")
		})
	}
}

func TestMigrationMakesLegacyLocalJobEligibleForTokenReconciliation(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(dbPath)
	require.NoError(t, err)
	_, jobs := seedJobs(t, db, filepath.Join(t.TempDir(), "repo"), 1)
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now'),
		    finished_at = datetime('now'), session_id = 'legacy-session',
		    agent_invoked = 1, token_usage = '', source_machine_id = NULL
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	forgetSchemaVersion(t, db)
	require.NoError(t, db.Close())

	db, err = Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	var sourceMachineID uuid.UUID
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT source_machine_id FROM review_jobs WHERE id = ?`, jobs[0].ID,
	).Scan(&sourceMachineID))
	assert.Equal(t, machineID, sourceMachineID)
	var historyCount int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM review_job_session_history
		WHERE source_machine_id = ? AND session_id = 'legacy-session'`,
		machineID,
	).Scan(&historyCount))
	assert.Equal(t, 1, historyCount)

	candidates, err := db.ListTokenCostCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, jobs[0].ID, candidates[0].JobID)
}

func TestSaveRunningJobTokenUsageRequiresCurrentWorkerAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, jobs := seedJobs(t, db, filepath.Join(t.TempDir(), "running-token-usage"), 1)
	job, err := db.ClaimJob("worker-a")
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, jobs[0].ID, job.ID)

	saved, err := db.SaveRunningJobTokenUsage(
		job.ID, "stale-worker", job.StartedAtRaw, `{"provider_session_ids":["planner"]}`,
	)
	require.NoError(t, err)
	assert.False(t, saved)

	saved, err = db.SaveRunningJobTokenUsage(
		job.ID, "worker-a", job.StartedAtRaw, `{"provider_session_ids":["planner"]}`,
	)
	require.NoError(t, err)
	assert.True(t, saved)

	retried, err := db.RetryJob(job.ID, "worker-a", 3, 0)
	require.NoError(t, err)
	assert.True(t, retried)
	newAttempt, err := db.ClaimJob("worker-b")
	require.NoError(t, err)
	require.NotNil(t, newAttempt)
	require.Equal(t, job.ID, newAttempt.ID)

	saved, err = db.SaveRunningJobTokenUsage(
		job.ID, "worker-a", job.StartedAtRaw, `{"provider_session_ids":["stale-planner"]}`,
	)
	require.NoError(t, err)
	assert.False(t, saved)
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, updated.TokenUsage)
}

func TestListTokenCostCandidatesSelectsRecoverableTerminalJobs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-candidates", 14)

	seeds := []struct {
		status       JobStatus
		sessionID    string
		agentInvoked bool
		tokenUsage   string
	}{
		{JobStatusDone, "done-session", true, `{}`},
		{JobStatusFailed, "failed-session", true, `{}`},
		{JobStatusCanceled, "canceled-session", true, `{}`},
		{JobStatusSkipped, "skipped-session", true, `{}`},
		{JobStatusApplied, "applied-session", true, `{}`},
		{JobStatusRebased, "rebased-session", true, `{}`},
		{JobStatusDone, "usage-evidence-session", false, `{"total_output_tokens":42}`},
		{JobStatusDone, "priced-session", true, `{"has_cost":true,"cost_usd":0.25}`},
		{JobStatusDone, "no-agent-session", false, `{}`},
		{JobStatusRunning, "running-session", true, `{}`},
		{JobStatusDone, "", true, `{}`},
		{JobStatusDone, "reused-session", true, `{}`},
		{JobStatusFailed, "reused-session", true, `{}`},
		{JobStatusQueued, "queued-session", true, `{}`},
	}
	for i, seed := range seeds {
		invoked := 0
		if seed.agentInvoked {
			invoked = 1
		}
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = ?, started_at = datetime('now'),
			    finished_at = CASE WHEN ? IN ('queued', 'running') THEN NULL ELSE datetime('now') END,
			    session_id = ?, agent_invoked = ?, token_usage = ?
			WHERE id = ?`,
			seed.status, seed.status, seed.sessionID, invoked, seed.tokenUsage, jobs[i].ID)
		require.NoError(t, err)
	}

	got, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)

	assert := assert.New(t)
	require.Len(t, got, 7)
	assert.Equal(jobs[0].ID, got[0].JobID)
	assert.Equal(jobs[1].ID, got[1].JobID)
	assert.Equal(jobs[2].ID, got[2].JobID)
	assert.Equal(jobs[3].ID, got[3].JobID)
	assert.Equal(jobs[4].ID, got[4].JobID)
	assert.Equal(jobs[5].ID, got[5].JobID)
	assert.Equal(jobs[6].ID, got[6].JobID)
	assert.Equal("usage-evidence-session", got[6].SessionID)
	assert.Equal(`{"total_output_tokens":42}`, got[6].TokenUsage)
}

func TestListTokenCostCandidatesPagesByExclusiveJobID(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-pages", 4)
	for i, job := range jobs {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = datetime('now'), finished_at = datetime('now'),
			    session_id = ?, agent_invoked = 1, token_usage = '{}'
			WHERE id = ?`,
			"page-session-"+string(rune('a'+i)), job.ID)
		require.NoError(t, err)
	}

	first, err := db.ListTokenCostCandidates(0, 2, time.Time{})
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, jobs[0].ID, first[0].JobID)
	assert.Equal(t, jobs[1].ID, first[1].JobID)

	second, err := db.ListTokenCostCandidates(first[1].JobID, 2, time.Time{})
	require.NoError(t, err)
	require.Len(t, second, 2)
	assert.Equal(t, jobs[2].ID, second[0].JobID)
	assert.Equal(t, jobs[3].ID, second[1].JobID)

	last, err := db.ListTokenCostCandidates(second[1].JobID, 2, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, last)

	got, err := db.GetTokenCostCandidate(jobs[2].ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, jobs[2].ID, got.JobID)

	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET token_usage = '{"has_cost":true,"cost_usd":0}' WHERE id = ?`,
		jobs[2].ID)
	require.NoError(t, err)
	got, err = db.GetTokenCostCandidate(jobs[2].ID)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestListTokenCostCandidatesExcludesAttemptsBeforeCutoff(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-cutoff", 2)
	for i, startedAt := range []string{
		"datetime('now', '-30 days')", "datetime('now', '-1 hour')",
	} {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = `+startedAt+`,
			    finished_at = datetime('now'), session_id = ?,
			    agent_invoked = 1, token_usage = '{}'
			WHERE id = ?`,
			fmt.Sprintf("cutoff-session-%d", i), jobs[i].ID)
		require.NoError(t, err)
	}

	bounded, err := db.ListTokenCostCandidates(
		0, 100, time.Now().Add(-7*24*time.Hour),
	)
	require.NoError(t, err)
	require.Len(t, bounded, 1)
	assert.Equal(t, jobs[1].ID, bounded[0].JobID)

	unbounded, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	assert.Len(t, unbounded, 2)
}

func TestListTokenCostCandidatesIncludesSerializedUnpricedUsage(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-unpriced-json", 1)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now'),
		    finished_at = datetime('now'), session_id = 'unpriced-session',
		    agent_invoked = 1,
		    token_usage = '{"total_output_tokens":42,"cost_usd":0}'
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)

	got, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, jobs[0].ID, got[0].JobID)
}

func TestListTokenUsageLogCandidatesSelectsMissingSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-log-candidates", 3)
	tokenUsage := []string{"", "", `{"has_cost":true,"cost_usd":0.25}`}
	for i, sessionID := range []string{"", "stored-session", ""} {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = datetime('now'),
			    finished_at = datetime('now'), session_id = ?,
			    agent_invoked = 1, token_usage = ?
			WHERE id = ?`,
			sessionID,
			tokenUsage[i],
			jobs[i].ID,
		)
		require.NoError(t, err)
	}

	got, err := db.ListTokenUsageLogCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, jobs[0].ID, got[0].JobID)
	assert.False(t, got[0].StartedAt.IsZero())
}

func TestListTokenUsageLogCandidatesExcludesAttemptsBeforeCutoff(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-log-cutoff", 2)
	for i, startedAt := range []string{
		"datetime('now', '-30 days')", "datetime('now', '-1 hour')",
	} {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = `+startedAt+`,
			    finished_at = datetime('now'), session_id = '',
			    agent_invoked = 1, token_usage = ''
			WHERE id = ?`, jobs[i].ID)
		require.NoError(t, err)
	}

	bounded, err := db.ListTokenUsageLogCandidates(
		0, 100, time.Now().Add(-7*24*time.Hour),
	)
	require.NoError(t, err)
	require.Len(t, bounded, 1)
	assert.Equal(t, jobs[1].ID, bounded[0].JobID)

	unbounded, err := db.ListTokenUsageLogCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	assert.Len(t, unbounded, 2)
}

func TestTokenReconciliationWaitsForCanceledWorkerRelease(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-canceled-release", 2)

	costJob, err := db.ClaimJob("cost-worker")
	require.NoError(t, err)
	require.Equal(t, jobs[0].ID, costJob.ID)
	require.NoError(t, db.MarkJobAgentInvoked(
		costJob.ID, "cost-worker", "codex review",
	))
	require.NoError(t, db.SaveJobSessionID(
		costJob.ID, "cost-worker", "canceled-cost-session",
	))
	require.NoError(t, db.CancelJob(costJob.ID))

	logJob, err := db.ClaimJob("log-worker")
	require.NoError(t, err)
	require.Equal(t, jobs[1].ID, logJob.ID)
	require.NoError(t, db.MarkJobAgentInvoked(
		logJob.ID, "log-worker", "codex review",
	))
	require.NoError(t, db.CancelJob(logJob.ID))

	costCandidates, err := db.ListTokenCostCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, costCandidates)
	logCandidates, err := db.ListTokenUsageLogCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, logCandidates)

	released, err := db.ReleaseCanceledJob(costJob.ID, "cost-worker")
	require.NoError(t, err)
	require.True(t, released)
	released, err = db.ReleaseCanceledJob(logJob.ID, "log-worker")
	require.NoError(t, err)
	require.True(t, released)

	costCandidates, err = db.ListTokenCostCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, costCandidates, 1)
	assert.Equal(t, costJob.ID, costCandidates[0].JobID)
	logCandidates, err = db.ListTokenUsageLogCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, logCandidates, 1)
	assert.Equal(t, logJob.ID, logCandidates[0].JobID)
}

func TestTokenUsageCandidatesExcludeImportedJobs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-ownership", 4)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	for i, seed := range []struct {
		sessionID       string
		sourceMachineID uuid.UUID
	}{
		{sessionID: "local-cost-session", sourceMachineID: machineID},
		{sessionID: "remote-cost-session", sourceMachineID: testUUID("remote-machine")},
		{sourceMachineID: machineID},
		{sourceMachineID: testUUID("remote-machine")},
	} {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = datetime('now'), finished_at = datetime('now'),
			    session_id = ?, agent_invoked = 1, token_usage = '',
			    source_machine_id = ?, synced_at = datetime('now')
			WHERE id = ?`, seed.sessionID, seed.sourceMachineID, jobs[i].ID)
		require.NoError(t, err)
	}

	costCandidates, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	require.Len(t, costCandidates, 1)
	assert.Equal(t, jobs[0].ID, costCandidates[0].JobID)

	logCandidates, err := db.ListTokenUsageLogCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	require.Len(t, logCandidates, 1)
	assert.Equal(t, jobs[2].ID, logCandidates[0].JobID)
}

func TestTokenCostCandidateRejectsSessionReusedByPriorAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-attempt-history", 1)

	first, err := db.ClaimJob("first-worker")
	require.NoError(t, err)
	require.Equal(t, jobs[0].ID, first.ID)
	// Use a fixed prior-attempt time so session-history uniqueness does not
	// depend on the host clock's resolution between two immediate claims.
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET started_at = ? WHERE id = ?`,
		"2000-01-01T00:00:00.000000000Z", first.ID,
	)
	require.NoError(t, err)
	require.NoError(t, db.MarkJobAgentInvoked(first.ID, "first-worker", "codex review"))
	require.NoError(t, db.SaveJobSessionID(first.ID, "first-worker", "reused-session"))
	retried, err := db.RetryJob(first.ID, "first-worker", 3, 0)
	require.NoError(t, err)
	require.True(t, retried)

	second, err := db.ClaimJob("second-worker")
	require.NoError(t, err)
	require.Equal(t, jobs[0].ID, second.ID)
	require.NoError(t, db.MarkJobAgentInvoked(second.ID, "second-worker", "codex review"))
	require.NoError(t, db.SaveJobSessionID(second.ID, "second-worker", "reused-session"))
	require.NoError(t, completeReviewFixture(db,
		second.ID, "codex", "prompt", "No issues found.",
	))

	candidates, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, candidates)

	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:                second.ID,
		SessionID:            "reused-session",
		TokenUsageJSON:       `{"has_cost":true,"cost_usd":0.25}`,
		ExpectedStartedAt:    second.StartedAtRaw,
		RequireUniqueSession: true,
	})
	require.NoError(t, err)
	assert.False(t, updated)
}

func TestTokenCostCandidateRejectsPrepopulatedSessionReusedByLaterAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/token-cost-prepopulated-session")
	commit := createCommit(t, db, repo.ID, "prepopulated-session-sha")
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:    repo.ID,
		CommitID:  commit.ID,
		GitRef:    "prepopulated-session-sha",
		Agent:     "codex",
		SessionID: "reused-session",
	})
	require.NoError(t, err)

	first, err := db.ClaimJob("first-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, first.ID)
	// Use a fixed prior-attempt time so session-history uniqueness does not
	// depend on the host clock's resolution between two immediate claims.
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET started_at = ? WHERE id = ?`,
		"2000-01-01T00:00:00.000000000Z", first.ID,
	)
	require.NoError(t, err)
	require.NoError(t, db.MarkJobAgentInvoked(first.ID, "first-worker", "codex review"))
	retried, err := db.RetryJob(first.ID, "first-worker", 3, 0)
	require.NoError(t, err)
	require.True(t, retried)

	second, err := db.ClaimJob("second-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, second.ID)
	require.NoError(t, db.MarkJobAgentInvoked(second.ID, "second-worker", "codex review"))
	require.NoError(t, db.SaveJobSessionID(second.ID, "second-worker", "reused-session"))
	require.NoError(t, completeReviewFixture(db,
		second.ID, "codex", "prompt", "No issues found.",
	))

	candidates, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

func TestTokenCostCandidateRejectsSessionResumedFromImportedJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/token-cost-cross-machine-resume")
	commit := createCommit(t, db, repo.ID, "cross-machine-resume-sha")

	imported, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "imported-session-source",
		Agent:    "codex",
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now', '-2 minutes'),
		    finished_at = datetime('now', '-1 minute'),
		    session_id = 'cross-machine-session', agent_invoked = 1,
		    source_machine_id = 'remote-machine'
		WHERE id = ?`, imported.ID)
	require.NoError(t, err)

	resumed, err := db.EnqueueJob(EnqueueOpts{
		RepoID:    repo.ID,
		CommitID:  commit.ID,
		GitRef:    "cross-machine-resume-sha",
		Agent:     "codex",
		SessionID: "cross-machine-session",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("resumed-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, resumed.ID, claimed.ID)
	require.NoError(t, db.MarkJobAgentInvoked(
		resumed.ID, "resumed-worker", "codex review",
	))
	require.NoError(t, completeReviewFixture(db,
		resumed.ID, "codex", "prompt", "No issues found.",
	))

	var sessionResumed int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT session_resumed FROM review_jobs WHERE id = ?`, resumed.ID,
	).Scan(&sessionResumed))
	assert.Equal(t, 1, sessionResumed)

	candidates, err := db.ListTokenCostCandidates(0, 100, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

func TestSessionResumedMigrationMarksLegacyReusedSessions(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "legacy-sessions.db")
	db, err := Open(dbPath)
	require.NoError(t, err)
	repo := createRepo(t, db, "/tmp/token-cost-legacy-session")
	commit := createCommit(t, db, repo.ID, "legacy-session-sha")
	first, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "first", Agent: "codex",
	})
	require.NoError(t, err)
	second, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "second", Agent: "codex",
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now', '-2 minutes'),
		    finished_at = datetime('now', '-1 minute'), session_id = 'reused-session',
		    source_machine_id = CASE WHEN id = ? THEN 'remote-machine' ELSE source_machine_id END
		WHERE id IN (?, ?)`, first.ID, first.ID, second.ID)
	require.NoError(t, err)
	forgetSchemaVersion(t, db)
	require.NoError(t, db.Close())

	rawDB, err := openRawDB(dbPath)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `ALTER TABLE review_jobs DROP COLUMN session_resumed`)
	require.NoError(t, err)
	// Include unstarted attempts, unique sessions, and unset session IDs.
	// Duplicate detection must consider all attempts, not only the rows in
	// the partial index for started sessions.
	_, err = rawDB.ExecContext(t.Context(), `INSERT INTO review_jobs
		(repo_id, git_ref, agent, session_id, started_at)
		VALUES (?, 'unstarted-reuse', 'test', 'reused-session', NULL),
		       (?, 'unstarted-a', 'test', 'unstarted-session', NULL),
		       (?, 'unstarted-b', 'test', 'unstarted-session', NULL),
		       (?, 'unique-session', 'test', 'unique-session', NULL),
		       (?, 'empty-session-a', 'test', '', NULL),
		       (?, 'empty-session-b', 'test', '', NULL),
		       (?, 'null-session-a', 'test', NULL, NULL),
		       (?, 'null-session-b', 'test', NULL, NULL)`,
		repo.ID, repo.ID, repo.ID, repo.ID, repo.ID, repo.ID, repo.ID, repo.ID)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	db, err = Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	rows, err := db.QueryContext(t.Context(), `
		SELECT session_resumed FROM review_jobs ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var markers []int
	for rows.Next() {
		var marker int
		require.NoError(t, rows.Scan(&marker))
		markers = append(markers, marker)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int{1, 1, 1, 1, 1, 0, 0, 0, 0, 0}, markers)
}

func BenchmarkSessionResumedMigration(b *testing.B) {
	for _, jobs := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("jobs=%d", jobs), func(b *testing.B) {
			db, err := Open(filepath.Join(b.TempDir(), "reviews.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, db.Close()) })
			repo, err := db.GetOrCreateRepo(b.TempDir())
			require.NoError(b, err)
			_, err = db.ExecContext(b.Context(), `
				WITH RECURSIVE sequence(n) AS (
					SELECT 1 UNION ALL SELECT n + 1 FROM sequence WHERE n < ?
				)
				INSERT INTO review_jobs
					(repo_id, git_ref, agent, status, session_id, started_at, uuid)
				SELECT ?, 'abc123', 'test', 'done', printf('session-%d', n),
				       '2026-01-01 00:00:00',
				       printf('00000000-0000-4000-8000-%012d', n)
				FROM sequence`, jobs, repo.ID)
			require.NoError(b, err)
			for b.Loop() {
				b.StopTimer()
				_, err := db.ExecContext(b.Context(), `ALTER TABLE review_jobs DROP COLUMN session_resumed`)
				require.NoError(b, err)
				b.StartTimer()
				require.NoError(b, db.migrate())
			}
		})
	}
}

func TestAutoDesignJobCapturesTokenUsageBeforeReopen(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/token-cost-auto-design")
	commit := createCommit(t, db, repo.ID, "auto-design-sha")
	jobID, err := db.EnqueueAutoDesignJob(EnqueueOpts{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     "auto-design-sha",
		Agent:      "codex",
		JobType:    JobTypeReview,
		ReviewType: "design",
	})
	require.NoError(t, err)
	require.NotZero(t, jobID)

	claimed, err := db.ClaimJob("auto-design-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, jobID, claimed.ID)
	require.NoError(t, db.MarkJobAgentInvoked(
		jobID, "auto-design-worker", "codex review",
	))
	require.NoError(t, db.SaveJobSessionID(
		jobID, "auto-design-worker", "auto-design-session",
	))
	require.NoError(t, completeReviewFixture(db,
		jobID, "codex", "prompt", "No issues found.",
	))

	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:             jobID,
		SessionID:         "auto-design-session",
		TokenUsageJSON:    `{"total_output_tokens":32}`,
		ExpectedStartedAt: claimed.StartedAtRaw,
	})
	require.NoError(t, err)
	assert.True(t, updated)
}

// A local rerun of an imported job keeps the remote ownership, so background
// reconciliation skips it, but the live worker's attempt-scoped capture must
// still store the usage it observed.
func TestLocallyRerunImportedJobCapturesTokenUsage(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-imported-rerun", 1)
	job := jobs[0]
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now'),
		    finished_at = datetime('now'), source_machine_id = ?,
		    synced_at = datetime('now')
		WHERE id = ?`, testUUID("remote-machine"), job.ID)
	require.NoError(t, err)

	require.NoError(t, db.ReenqueueJob(job.ID, ReenqueueOpts{}))
	rerun, err := db.ClaimJob("local-worker")
	require.NoError(t, err)
	require.NotNil(t, rerun)
	require.Equal(t, job.ID, rerun.ID)
	require.NoError(t, db.MarkJobAgentInvoked(
		job.ID, "local-worker", "codex review",
	))
	require.NoError(t, db.SaveJobSessionID(
		job.ID, "local-worker", "local-rerun-session",
	))
	require.NoError(t, completeReviewFixture(db,
		job.ID, "codex", "prompt", "No issues found.",
	))

	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:             job.ID,
		SessionID:         "local-rerun-session",
		TokenUsageJSON:    `{"total_output_tokens":64,"has_cost":true,"cost_usd":0.02}`,
		ExpectedStartedAt: rerun.StartedAtRaw,
	})
	require.NoError(t, err)
	assert.True(t, updated)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.TokenUsage, `"cost_usd":0.02`)
}

func TestBackfillJobTokenUsageIfCurrentRejectsReenqueuedJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-attempt-race", 1)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = '2026-08-20T16:00:00.123456789Z',
		    finished_at = '2026-08-20T16:00:01Z', agent_invoked = 1
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	candidates, err := db.ListTokenUsageLogCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, candidates, 1)

	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET started_at = '2026-08-20T16:00:00.987654321Z',
		    finished_at = '2026-08-20T16:00:02Z'
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:              jobs[0].ID,
		SessionID:          "prior-session",
		ExpectedTokenUsage: candidates[0].TokenUsage,
		TokenUsageJSON:     `{"total_output_tokens":32,"thread_id":"prior-session"}`,
		ExpectedStartedAt:  candidates[0].StartedAtRaw,
	})
	require.NoError(t, err)
	assert.False(t, updated)

	job, err := db.GetJobByID(jobs[0].ID)
	require.NoError(t, err)
	assert.Empty(t, job.SessionID)
	assert.Empty(t, job.TokenUsage)
}

func TestBackfillJobTokenUsageIfCurrentRejectsNewSessionReuse(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-reuse-race", 2)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now'), finished_at = datetime('now'),
		    session_id = 'shared-session', agent_invoked = 1,
		    token_usage = '{"total_output_tokens":10}'
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	candidate, err := db.GetTokenCostCandidate(jobs[0].ID)
	require.NoError(t, err)
	require.NotNil(t, candidate)

	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'running', started_at = datetime('now'),
		    session_id = 'shared-session', agent_invoked = 1
		WHERE id = ?`, jobs[1].ID)
	require.NoError(t, err)

	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:                jobs[0].ID,
		SessionID:            candidate.SessionID,
		ExpectedTokenUsage:   candidate.TokenUsage,
		TokenUsageJSON:       `{"total_output_tokens":10,"has_cost":true,"cost_usd":0.25}`,
		RequireUniqueSession: true,
	})
	require.NoError(t, err)
	assert.False(t, updated)

	job, err := db.GetJobByID(jobs[0].ID)
	require.NoError(t, err)
	assert.Equal(t, `{"total_output_tokens":10}`, job.TokenUsage)
}

func TestBackfillJobTokenUsageIfCurrentRejectsStaleUsage(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	_, jobs := seedJobs(t, db, "/tmp/token-cost-stale-race", 1)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'done', started_at = datetime('now'), finished_at = datetime('now'),
		    session_id = 'stale-session', agent_invoked = 1,
		    token_usage = '{"total_output_tokens":10}'
		WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	candidate, err := db.GetTokenCostCandidate(jobs[0].ID)
	require.NoError(t, err)
	require.NotNil(t, candidate)

	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET token_usage = '{"total_output_tokens":20}' WHERE id = ?`,
		jobs[0].ID,
	)
	require.NoError(t, err)
	updated, err := db.BackfillJobTokenUsageIfCurrent(TokenUsageWrite{
		JobID:                jobs[0].ID,
		SessionID:            candidate.SessionID,
		ExpectedTokenUsage:   candidate.TokenUsage,
		TokenUsageJSON:       `{"total_output_tokens":10,"has_cost":true,"cost_usd":0.25}`,
		RequireUniqueSession: true,
	})
	require.NoError(t, err)
	assert.False(t, updated)
}

func TestTokenCostLookupsGateOnlyTheirOwnUnpricedAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	_, jobs := seedJobs(t, db, filepath.Join(t.TempDir(), "repo"), 3)
	now := time.Now()
	startedAt := formatSQLiteTimestamp(now.Add(-time.Hour))
	for i, job := range jobs {
		_, err := db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = ?, finished_at = ?, session_id = ?,
			    agent_invoked = 1, token_usage = '', source_machine_id = ?
			WHERE id = ?`,
			startedAt, startedAt, fmt.Sprintf("session-%d", i), machineID, job.ID)
		require.NoError(t, err)
	}
	unpriced, priced, rerun := jobs[0], jobs[1], jobs[2]
	for i, job := range jobs {
		require.NoError(t, db.SaveTokenCostLookup(t.Context(), TokenCostLookup{
			JobID: job.ID, StartedAt: startedAt, SessionID: fmt.Sprintf("session-%d", i),
			Misses: 4, NextCheckAt: now.Add(time.Hour),
		}))
	}

	// A lookup scheduled for later keeps its attempt out of the due scan.
	due, err := db.ListDueTokenCostCandidates(t.Context(), 0, 10, now.Add(-24*time.Hour), now)
	require.NoError(t, err)
	assert.Empty(t, due)

	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET token_usage = '{"has_cost":true,"cost_usd":0.1}' WHERE id = ?`,
		priced.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET started_at = ?, session_id = 'session-new' WHERE id = ?`,
		formatSQLiteTimestamp(now), rerun.ID)
	require.NoError(t, err)

	// The rerun's new attempt has no lookup state yet, so it is due.
	due, err = db.ListDueTokenCostCandidates(t.Context(), 0, 10, now.Add(-24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, due, 1)
	assert.Equal(t, rerun.ID, due[0].JobID)
	assert.Equal(t, 0, due[0].LookupMisses)

	require.NoError(t, db.PruneTokenCostLookups(t.Context(), now.Add(-24*time.Hour)))
	var remaining []int64
	rows, err := db.QueryContext(t.Context(), `SELECT job_id FROM token_cost_lookups ORDER BY job_id`)
	require.NoError(t, err)
	for rows.Next() {
		var jobID int64
		require.NoError(t, rows.Scan(&jobID))
		remaining = append(remaining, jobID)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []int64{unpriced.ID}, remaining)

	// Once the attempt leaves the scan window, its state goes too.
	require.NoError(t, db.PruneTokenCostLookups(t.Context(), now))
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM token_cost_lookups`).Scan(&count))
	assert.Equal(t, 0, count)
}

func TestBackfillCostListener(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo, jobs := seedJobs(t, db, "/tmp/cost-listener", 1)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE repos SET root_path = ? WHERE id = ?`, "/tmp/cost-moved", repo.ID)
	require.NoError(t, err)
	var events []*ReviewJob
	db.SetCostChangedListener(func(job *ReviewJob) { events = append(events, job) })
	counts := `{"total_output_tokens":10}`
	price := `{"total_output_tokens":10,"has_cost":true,"cost_usd":0.25}`
	write := TokenUsageWrite{JobID: jobs[0].ID, TokenUsageJSON: counts}
	updated, err := db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	require.True(t, updated)
	assert.Empty(t, events)
	write.ExpectedTokenUsage = counts
	write.TokenUsageJSON = price
	updated, err = db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	require.True(t, updated)
	require.Len(t, events, 1)
	assert.Equal(t, "/tmp/cost-moved", events[0].RepoPath)
	updated, err = db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	assert.False(t, updated)
	write.ExpectedTokenUsage = price
	updated, err = db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Len(t, events, 1)
}
