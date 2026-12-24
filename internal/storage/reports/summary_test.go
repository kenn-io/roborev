package reports

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGetSummary_Empty(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-7 * 24 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 0, s.Overview.Total)
	assert.Equal(t, 0, s.Verdicts.Total)
	assert.Empty(t, s.Agents)
	assert.Empty(t, s.JobTypes)
	assert.Equal(t, 0, s.Failures.Total)
}

func TestGetSummary_OverviewAndVerdicts(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	// 2 pass, 1 fail, 1 still queued
	for _, output := range []string{"No issues found.", "No issues found.", "- High — Security issue"} {
		j := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
		storagetest.ClaimJob(t, db, "w1")
		require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "codex", "p", output))
	}
	_ = storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	skipped := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.SetJobStatus(t, db, skipped.ID, storage.JobStatusSkipped)

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Equal(t, 5, s.Overview.Total)
	assert.Equal(t, 3, s.Overview.Done)
	assert.Equal(t, 1, s.Overview.Queued)
	assert.Equal(t, 1, s.Overview.Skipped)

	assert.Equal(t, 3, s.Verdicts.Total)
	assert.Equal(t, 2, s.Verdicts.Passed)
	assert.Equal(t, 1, s.Verdicts.Failed)
	assert.InDelta(t, 0.667, s.Verdicts.PassRate, 0.01)
	assert.InDelta(t, 0.0, s.Verdicts.ResolutionRate, 0.01)
}

func TestGetSummary_ResolutionRate(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	// 3 failing reviews, close 2 of them (addressed)
	for i := range 3 {
		j := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
		storagetest.ClaimJob(t, db, "w1")
		require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "codex", "p", "- High — Bug"))
		if i < 2 {
			require.NoError(t, db.MarkReviewClosedByJobID(j.ID, true))
		}
	}

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Equal(t, 3, s.Verdicts.Failed)
	assert.Equal(t, 2, s.Verdicts.Addressed)
	assert.InDelta(t, 0.667, s.Verdicts.ResolutionRate, 0.01)
}

func TestGetSummary_AgentBreakdown(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	for _, agent := range []string{"codex", "codex", "claude-code"} {
		j, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: agent,
		})
		require.NoError(t, err)
		storagetest.ClaimJob(t, db, "w1")
		require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, agent, "p", "No issues found."))
	}

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Len(t, s.Agents, 2)
	assert.Equal(t, "codex", s.Agents[0].Agent)
	assert.Equal(t, 2, s.Agents[0].Total)
	assert.Equal(t, "claude-code", s.Agents[1].Agent)
	assert.Equal(t, 1, s.Agents[1].Total)
}

func TestGetSummary_JobTypes(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")

	_, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "analyze", Agent: "codex",
		Prompt: "analyze this", JobType: storage.JobTypeTask,
	})
	require.NoError(t, err)

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Len(t, s.JobTypes, 2)
	typeMap := make(map[string]int)
	for _, jt := range s.JobTypes {
		typeMap[jt.Type] = jt.Count
	}
	assert.Equal(t, 1, typeMap["review"])
	assert.Equal(t, 1, typeMap["task"])
}

func TestGetSummary_Failures(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	errors := []string{
		"quota exceeded: rate limit hit",
		"timeout: deadline exceeded",
		"exit status 1",
	}
	for _, errMsg := range errors {
		j := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
		storagetest.ClaimJob(t, db, "w1")
		_, err := db.FailJob(j.ID, "w1", errMsg)
		require.NoError(t, err)
	}

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Equal(t, 3, s.Failures.Total)
	assert.Equal(t, 1, s.Failures.Errors["quota"])
	assert.Equal(t, 1, s.Failures.Errors["timeout"])
	assert.Equal(t, 1, s.Failures.Errors["crash"])
}

func TestGetSummary_RepoFilter(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo1 := storagetest.CreateRepo(t, db, "/tmp/repo1")
	repo2 := storagetest.CreateRepo(t, db, "/tmp/repo2")
	c1 := storagetest.CreateCommit(t, db, repo1.ID, "aaa111")
	c2 := storagetest.CreateCommit(t, db, repo2.ID, "bbb222")

	storagetest.EnqueueJob(t, db, repo1.ID, c1.ID, "aaa111")
	storagetest.EnqueueJob(t, db, repo1.ID, c1.ID, "aaa111")
	storagetest.EnqueueJob(t, db, repo2.ID, c2.ID, "bbb222")

	// All repos
	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 3, s.Overview.Total)

	// Filtered to repo1
	s, err = GetSummary(db, SummaryOptions{
		RepoPath: repo1.RootPath,
		Since:    time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, s.Overview.Total)
}

func TestGetSummary_RepoFilterNormalizesWindowsSeparators(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, `C:\Users\dev\Projects\repo`)
	commit := storagetest.CreateCommit(t, db, repo.ID, "aaa111")
	storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "aaa111")

	s, err := GetSummary(db, SummaryOptions{
		RepoPath: `C:\Users\dev\Projects\repo`,
		Since:    time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, "C:/Users/dev/Projects/repo", s.RepoPath)
	assert.Equal(t, 1, s.Overview.Total)
}

func TestGetSummary_BranchFilter(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	for _, branch := range []string{"main", "main", "feature"} {
		_, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123",
			Agent: "codex", Branch: branch,
		})
		require.NoError(t, err)
	}

	s, err := GetSummary(db, SummaryOptions{
		Branch: "main",
		Since:  time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, s.Overview.Total)
}

func TestGetSummary_SinceFilter(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")

	// Since in the future — nothing
	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 0, s.Overview.Total)

	// Since in the past — finds it
	s, err = GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 1, s.Overview.Total)
}

func TestGetSummary_MixedTimestampBoundary(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/summary-boundary")
	since := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	for _, stamp := range []string{
		"2026-01-01 11:59:59", "2026-01-01T06:59:59-05:00",
		"2026-01-01 12:00:00", "2026-01-01T12:00:00Z", "2026-01-01T07:00:00-05:00",
	} {
		commit := storagetest.CreateCommit(t, db, repo.ID, stamp)
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, stamp)
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET enqueued_at = ?,
			status = 'done', agent_invoked = 1, started_at = ?, finished_at = ? WHERE id = ?`, stamp, stamp, stamp, job.ID)
		require.NoError(t, err)
	}
	otherRepo := storagetest.CreateRepo(t, db, "/tmp/another-summary-boundary")
	otherCommit := storagetest.CreateCommit(t, db, otherRepo.ID, "other")
	otherJob := storagetest.EnqueueJob(t, db, otherRepo.ID, otherCommit.ID, "other")
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET enqueued_at = ?,
		status = 'done', agent_invoked = 1, started_at = ?, finished_at = ? WHERE id = ?`,
		"2026-01-01 12:00:00", "2026-01-01 12:00:00", "2026-01-01 12:00:00", otherJob.ID)
	require.NoError(t, err)
	for _, scope := range []struct {
		path string
		want int
	}{
		{path: "", want: 4},
		{path: repo.RootPath, want: 3},
	} {
		summary, err := GetSummary(db, SummaryOptions{Since: since, RepoPath: scope.path})
		require.NoError(t, err)
		assert.Equal(t, scope.want, summary.Overview.Total)
		assert.Equal(t, scope.want, summary.Cost.JobsTotal)
	}
}

func TestGetSummary_VerdictExcludesNonReviewJobs(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	// Normal review (pass)
	j1 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j1.ID, "codex", "p", "No issues found."))

	// Normal review (fail)
	j2 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j2.ID, "codex", "p", "- High — Bug found"))

	// Task job (no meaningful verdict)
	j3, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "analyze", Agent: "codex",
		Prompt: "analyze this", JobType: storage.JobTypeTask,
	})
	require.NoError(t, err)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j3.ID, "codex", "", "some analysis output"))

	// Fix job (no meaningful verdict)
	j4, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123",
		Agent: "codex", JobType: storage.JobTypeFix, ParentJobID: j2.ID,
	})
	require.NoError(t, err)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j4.ID, "codex", "", "applied fix"))

	s, err := GetSummary(db, SummaryOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	assert.Equal(t, 4, s.Overview.Done)
	assert.Equal(t, 2, s.Verdicts.Total)
	assert.Equal(t, 1, s.Verdicts.Passed)
	assert.Equal(t, 1, s.Verdicts.Failed)
	assert.Equal(t, s.Verdicts.Passed+s.Verdicts.Failed, s.Verdicts.Total)

	require.Len(t, s.Agents, 1)
	assert.Equal(t, "codex", s.Agents[0].Agent)
	assert.Equal(t, 4, s.Agents[0].Total)
	assert.Equal(t, 1, s.Agents[0].Passed)
	assert.Equal(t, 1, s.Agents[0].Failed)
}

func TestGetSummary_RepoBreakdown(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo1 := storagetest.CreateRepo(t, db, "/tmp/repo1")
	repo2 := storagetest.CreateRepo(t, db, "/tmp/repo2")
	c1 := storagetest.CreateCommit(t, db, repo1.ID, "aaa111")
	c2 := storagetest.CreateCommit(t, db, repo2.ID, "bbb222")

	// repo1: 2 jobs (1 pass, 1 fail)
	j := storagetest.EnqueueJob(t, db, repo1.ID, c1.ID, "aaa111")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "codex", "p", "No issues found."))

	j = storagetest.EnqueueJob(t, db, repo1.ID, c1.ID, "aaa111")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "codex", "p", "- High — Bug"))

	// repo2: 1 job (pass)
	j = storagetest.EnqueueJob(t, db, repo2.ID, c2.ID, "bbb222")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "codex", "p", "No issues found."))

	// All repos query includes repo breakdown
	s, err := GetSummary(db, SummaryOptions{
		Since:    time.Now().Add(-1 * time.Hour),
		AllRepos: true,
	})
	require.NoError(t, err)

	require.Len(t, s.Repos, 2)
	// Sorted by total desc
	assert.Equal(t, repo1.RootPath, s.Repos[0].Path)
	assert.Equal(t, 2, s.Repos[0].Total)
	assert.Equal(t, 1, s.Repos[0].Passed)
	assert.Equal(t, 1, s.Repos[0].Failed)

	assert.Equal(t, repo2.RootPath, s.Repos[1].Path)
	assert.Equal(t, 1, s.Repos[1].Total)
	assert.Equal(t, 1, s.Repos[1].Passed)
	assert.Equal(t, 0, s.Repos[1].Failed)
}

func TestGetSummary_RepoBreakdownOmittedForSingleRepo(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")
	storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")

	s, err := GetSummary(db, SummaryOptions{
		RepoPath: repo.RootPath,
		Since:    time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)
	assert.Empty(t, s.Repos)
}

func TestBackfillVerdictBool(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")

	// Create reviews with verdict_bool set (normal path)
	j1 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j1.ID, "codex", "p", "No issues found."))

	j2 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j2.ID, "codex", "p", "- High — Bug"))

	j3 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "abc123")
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, j3.ID, "codex", "p", "I am unable to read the diff file because it is ignored by configured ignore patterns."))

	// Simulate legacy rows by nullifying verdict_bool
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = NULL`)
	require.NoError(t, err)
	// Older parsers recorded unreadable-diff output as a failed review.
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = 0 WHERE job_id = ?`, j3.ID)
	require.NoError(t, err)

	// Before backfill the summary sees only the bogus fail on the unreadable row
	s, err := GetSummary(db, SummaryOptions{Since: time.Now().Add(-1 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, 1, s.Verdicts.Total)
	assert.Equal(t, 1, s.Verdicts.Failed)

	// Backfill: two legacy rows gain a verdict, one unreadable row loses its bogus fail
	count, err := db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 3, count)

	// Verify summary now sees the verdicts
	s, err = GetSummary(db, SummaryOptions{Since: time.Now().Add(-1 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, 2, s.Verdicts.Total)
	assert.Equal(t, 1, s.Verdicts.Passed)
	assert.Equal(t, 1, s.Verdicts.Failed)

	var unknownVerdict sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT verdict_bool FROM reviews WHERE job_id = ?`, j3.ID,
	).Scan(&unknownVerdict))
	assert.False(t, unknownVerdict.Valid, "unknown verdict must remain NULL")

	// Running again is a no-op
	count, err = db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestPercentile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		values []float64
		p      float64
		want   float64
	}{
		{"empty", nil, 0.5, 0},
		{"single", []float64{42}, 0.5, 42},
		{"two_p50", []float64{10, 20}, 0.5, 15},
		{"three_p50", []float64{10, 20, 30}, 0.5, 20},
		{"five_p90", []float64{1, 2, 3, 4, 5}, 0.9, 4.6},
		{"unsorted", []float64{5, 1, 3, 2, 4}, 0.5, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := percentile(tt.values, tt.p)
			assert.InDelta(t, tt.want, got, 0.01)
		})
	}
}

func TestCategorizeError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  string
		want string
	}{
		{"quota exceeded", "quota"},
		{"rate limit hit (429)", "quota"},
		{"context deadline exceeded", "timeout"},
		{"process killed by signal", "crash"},
		{"exit status 1", "crash"},
		{"something unknown", "other"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, categorizeError(tt.err))
		})
	}
}

func TestGetSummary_PanelVerdict(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/test-repo")
	synth, members := storagetest.EnqueuePanelRun(t, db, repo.ID, "trio", 3)
	require.NoError(t, db.CancelJob(members[2].ID))
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, members[0].ID, "test", "p", "No issues found."))
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, members[1].ID, "test", "p", "- High — Bug"))
	require.NoError(t, db.MarkReviewClosedByJobID(members[1].ID, true))
	storagetest.SetStatus(t, db, synth.ID, storage.JobStatusRunning)
	require.NoError(t, testutil.CompleteReviewFixture(db, synth.ID, "test", "p", "- High — Required member canceled"))
	require.NoError(t, db.MarkReviewClosedByJobID(synth.ID, true))

	s, err := GetSummary(db, SummaryOptions{AllRepos: true, Since: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, OverviewStats{Total: 4, Done: 3, Canceled: 1}, s.Overview)
	assert.Equal(t, VerdictStats{Total: 1, Failed: 1, Addressed: 1, ResolutionRate: 1}, s.Verdicts)
	require.Len(t, s.Agents, 1)
	assert.Equal(t, 1, s.Agents[0].Passed)
	require.Len(t, s.Repos, 1)
	assert.Equal(t, 4, s.Repos[0].Total)
	assert.Equal(t, 0, s.Repos[0].Passed)
	assert.Equal(t, 1, s.Repos[0].Failed)
	assert.Equal(t, 1, s.Repos[0].Addressed)
}
