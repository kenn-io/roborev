package storage

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveRunningJobTokenUsageRequiresCurrentWorkerAttempt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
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

func TestBackfillCostListener(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	_, jobs := seedJobs(t, db, "/tmp/cost-listener", 1)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	var events []int64
	db.SetUsageStoredListener(func(jobID int64) {
		_, err := db.GetJobMetadataContext(t.Context(), jobID)
		require.NoError(t, err)
		events = append(events, jobID)
	})
	price := `{"total_output_tokens":10,"has_cost":true,"cost_usd":0.25}`
	write := TokenUsageWrite{JobID: jobs[0].ID, TokenUsageJSON: price}
	updated, err := db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	require.True(t, updated)
	assert.Equal(t, []int64{jobs[0].ID}, events)
	updated, err = db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	assert.False(t, updated)
	write.ExpectedTokenUsage = price
	updated, err = db.BackfillJobTokenUsageIfCurrent(write)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Len(t, events, 1)
}
