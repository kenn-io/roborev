package listing

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListReposWithReviewCountsIncludesIdentity(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	identity := "https://github.com/test/renamed-repo.git"
	repo, err := db.GetOrCreateRepo(
		filepath.Join(t.TempDir(), "renamed-repo"),
		identity,
	)
	require.NoError(t, err)

	repos, _, err := ListReposWithReviewCounts(db)
	require.NoError(t, err)
	require.Len(t, repos, 1)

	assert.Equal(t, repo.RootPath, repos[0].RootPath)
	assert.Equal(t, identity, repos[0].Identity)
}

func TestGetRepoStats(t *testing.T) {
	t.Parallel()
	t.Run("empty repo", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-test")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		assert.Equal(t, 0, stats.TotalJobs)
		assert.Equal(t, stats.Repo.ID, repo.ID)
	})

	t.Run("stats with jobs", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-jobs-test")

		// Add some jobs
		commit1 := storagetest.CreateCommit(t, db, repo.ID, "stats-sha1")
		job1 := storagetest.EnqueueJob(t, db, repo.ID, commit1.ID, "stats-sha1")

		commit2 := storagetest.CreateCommit(t, db, repo.ID, "stats-sha2")
		job2 := storagetest.EnqueueJob(t, db, repo.ID, commit2.ID, "stats-sha2")

		commit3 := storagetest.CreateCommit(t, db, repo.ID, "stats-sha3")
		job3 := storagetest.EnqueueJob(t, db, repo.ID, commit3.ID, "stats-sha3")

		// Complete job1 with PASS verdict
		storagetest.CompleteTestJob(t, db, job1.ID, "**Verdict: PASS**\nLooks good!")

		// Complete job2 with FAIL verdict
		storagetest.CompleteTestJob(t, db, job2.ID, "**Verdict: FAIL**\nIssues found.")

		// Fail job3
		storagetest.ClaimJob(t, db, "worker-1")
		if _, err := db.FailJob(job3.ID, "", "agent error"); err != nil {
			require.NoError(t, err, "FailJob failed: %v")
		}

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		assert.Equal(t, 3, stats.TotalJobs)
		assert.Equal(t, 2, stats.CompletedJobs)
		assert.Equal(t, 1, stats.FailedJobs)
		assert.Equal(t, 1, stats.PassedReviews)
		assert.Equal(t, 1, stats.FailedReviews)
		// Both reviews should be open by default
		assert.Equal(t, 0, stats.ClosedReviews)
		assert.Equal(t, 2, stats.OpenReviews)
	})

	t.Run("unknown verdict is not counted as failed", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-unknown-verdict")
		commit := storagetest.CreateCommit(t, db, repo.ID, "stats-unknown-sha")
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
		storagetest.CompleteTestJob(t, db, job.ID, "I am unable to read the diff file because it is ignored by configured ignore patterns.")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, stats.PassedReviews)
		assert.Equal(t, 0, stats.FailedReviews)
		assert.Equal(t, 0, stats.OpenReviews)
	})

	t.Run("closed reviews counted", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-addressed-test")
		commit1 := storagetest.CreateCommit(t, db, repo.ID, "stats-sha1")
		job1 := storagetest.EnqueueJob(t, db, repo.ID, commit1.ID, "stats-sha1")

		// Complete job1
		storagetest.CompleteTestJob(t, db, job1.ID, "**Verdict: PASS**\nLooks good!")

		// Mark job1's review as closed
		review, err := db.GetReviewByJobID(job1.ID)
		require.NoError(t, err, "GetReviewByJobID failed: %v")

		require.NoError(t, db.MarkReviewClosed(review.ID, true), "MarkReviewClosed failed")

		// Create a second job that will be open
		commit2 := storagetest.CreateCommit(t, db, repo.ID, "stats-sha2")
		job2 := storagetest.EnqueueJob(t, db, repo.ID, commit2.ID, "stats-sha2")

		// Complete job2
		storagetest.CompleteTestJob(t, db, job2.ID, "**Verdict: PASS**\nAlso looks good!")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		assert.Equal(t, 1, stats.ClosedReviews)
		assert.Equal(t, 1, stats.OpenReviews)
	})

	t.Run("nonexistent repo", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		_, err := GetRepoStats(db, 99999)
		require.Error(t, err)
	})

	t.Run("prompt jobs excluded from verdict counts", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-prompt-test")

		// Create a regular job with PASS verdict
		commit := storagetest.CreateCommit(t, db, repo.ID, "stats-prompt-sha1")
		job1 := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "stats-prompt-sha1")
		storagetest.CompleteTestJob(t, db, job1.ID, "**Verdict: PASS**\nLooks good!")

		// Create a prompt job with output that contains verdict-like text
		promptJob := storagetest.MustEnqueuePromptJob(t, db, storage.EnqueueOpts{RepoID: repo.ID, Agent: "codex", Prompt: "Test prompt"})
		// This has FAIL verdict text but should NOT count toward failed reviews
		storagetest.CompleteTestJob(t, db, promptJob.ID, "**Verdict: FAIL**\nSome issues found")

		// Get stats - prompt job should be excluded from verdict counts
		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		// Total jobs should include both
		assert.Equal(t, 2, stats.TotalJobs)
		assert.Equal(t, 2, stats.CompletedJobs)

		// Verdict counts should only reflect the regular job
		assert.Equal(t, 1, stats.PassedReviews)
		assert.Equal(t, 0, stats.FailedReviews)
	})

	t.Run("stored verdict_bool overrides output parsing", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-stored-verdict-test")

		commit := storagetest.CreateCommit(t, db, repo.ID, "stats-stored-verdict-sha")
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "stats-stored-verdict-sha")
		storagetest.CompleteTestJob(t, db, job.ID, "**Verdict: PASS**\nLooks good!")

		_, err := db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = 0 WHERE job_id = ?`, job.ID)
		require.NoError(t, err, "force stored verdict_bool failed: %v")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		assert.Equal(t, 0, stats.PassedReviews)
		assert.Equal(t, 1, stats.FailedReviews)
	})

	t.Run("missing verdict does not parse Markdown", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-legacy-verdict-test")

		commit := storagetest.CreateCommit(t, db, repo.ID, "stats-legacy-verdict-sha")
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "stats-legacy-verdict-sha")
		storagetest.CompleteTestJob(t, db, job.ID, "**Verdict: PASS**\nLooks good!")

		_, err := db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = NULL WHERE job_id = ?`, job.ID)
		require.NoError(t, err, "clear stored verdict_bool failed: %v")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err, "GetRepoStats failed: %v")

		assert.Equal(t, 0, stats.PassedReviews)
		assert.Equal(t, 0, stats.FailedReviews)
	})

	t.Run("open failed compact review counted after source review closes", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "stats-compact-test")

		commit := storagetest.CreateCommit(t, db, repo.ID, "stats-compact-sha")
		source := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
		storagetest.CompleteTestJob(t, db, source.ID, "**Verdict: FAIL**\n1. Bug found.")
		require.NoError(t, db.MarkReviewClosedByJobID(source.ID, true))

		compact, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID:  repo.ID,
			Agent:   "test",
			GitRef:  "compact",
			JobType: storage.JobTypeCompact,
			Prompt:  "Consolidate findings",
		})
		require.NoError(t, err)
		storagetest.CompleteTestJob(t, db, compact.ID, "**Verdict: FAIL**\n1. Bug still open.")

		stats, err := GetRepoStats(db, repo.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, stats.TotalJobs)
		assert.Equal(t, 2, stats.CompletedJobs)
		assert.Equal(t, 0, stats.PassedReviews)
		assert.Equal(t, 2, stats.FailedReviews)
		assert.Equal(t, 1, stats.ClosedReviews)
		assert.Equal(t, 1, stats.OpenReviews)
	})
}

func TestDeleteRepo(t *testing.T) {
	t.Parallel()
	t.Run("delete empty repo", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "delete-empty")
		db.SetMaxOpenConns(1)
		_, err := db.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF`)
		require.NoError(t, err)
		_, err = db.SetAgentHookSnooze(
			repo.RootPath, repo.RootPath, "main", time.Now().Add(time.Hour),
		)
		require.NoError(t, err)
		other := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "other"))
		last := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		require.NoError(t, db.SetAnalysisScheduleLastRun(t.Context(), repo.ID, last))
		require.NoError(t, db.SetAnalysisScheduleLastRun(t.Context(), other.ID, last))
		require.NoError(t, db.SetAnalysisScheduleRetry(t.Context(), repo.ID, []storage.AnalysisScheduleEntry{{Type: "refactor"}}))
		entries := []storage.AnalysisScheduleEntry{{Type: "complexity"}}
		require.NoError(t, db.SetAnalysisScheduleRetry(t.Context(), other.ID, entries))

		err = db.DeleteRepo(repo.ID, false)
		require.NoError(t, err, "DeleteRepo failed: %v")

		// Verify deleted
		_, err = db.GetRepoByID(repo.ID)
		require.Error(t, err)
		var snoozeCount int
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM agent_hook_snoozes WHERE repo_id = ?`, repo.ID,
		).Scan(&snoozeCount))
		assert.Zero(t, snoozeCount)
		deletedLast, err := db.AnalysisScheduleLastRun(t.Context(), repo.ID)
		require.NoError(t, err)
		assert.True(t, deletedLast.IsZero())
		otherLast, err := db.AnalysisScheduleLastRun(t.Context(), other.ID)
		require.NoError(t, err)
		assert.Equal(t, last, otherLast)
		retry, err := db.AnalysisScheduleRetry(t.Context(), repo.ID)
		require.NoError(t, err)
		assert.Empty(t, retry)
		retry, err = db.AnalysisScheduleRetry(t.Context(), other.ID)
		require.NoError(t, err)
		assert.Equal(t, entries, retry)
	})

	t.Run("delete repo with jobs without cascade returns error", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "delete-with-jobs")
		commit := storagetest.CreateCommit(t, db, repo.ID, "delete-sha")
		storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "delete-sha")
		// Without cascade, delete should return ErrRepoHasJobs
		err := db.DeleteRepo(repo.ID, false)
		require.Error(t, err)
		require.ErrorIs(t, err, storage.ErrRepoHasJobs)

		// Verify repo still exists
		_, err = db.GetRepoByID(repo.ID)
		require.NoError(t, err)
	})

	t.Run("delete repo with cascade", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "delete-cascade")
		commit := storagetest.CreateCommit(t, db, repo.ID, "cascade-sha")
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "cascade-sha")
		storagetest.CompleteTestJob(t, db, job.ID, "output")

		// Add a comment
		db.AddCommentToJob(job.ID, "user", "comment")

		err := db.DeleteRepo(repo.ID, true)
		require.NoError(t, err, "DeleteRepo with cascade failed: %v")

		// Verify repo deleted
		_, err = db.GetRepoByID(repo.ID)
		require.Error(t, err)

		// Verify jobs deleted
		jobs, _ := ListJobs(db, "", "", 100, 0)
		for _, j := range jobs {
			assert.NotEqual(t, j.RepoID, repo.ID)
		}
	})

	t.Run("delete nonexistent repo", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		err := db.DeleteRepo(99999, false)
		require.Error(t, err)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}

func TestMergeRepos(t *testing.T) {
	t.Parallel()
	t.Run("shared commit preserves reviews and comments", func(t *testing.T) {
		db, target := storagetest.SetupDBAndRepo(t, "target")
		source := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "twin"))
		dst := storagetest.CreateCommit(t, db, target.ID, "shared")
		src := storagetest.CreateCommit(t, db, source.ID, "shared")
		for _, c := range []*storage.Commit{dst, src} {
			storagetest.EnqueueJob(t, db, c.RepoID, c.ID, c.SHA)
			job := storagetest.ClaimJob(t, db, "worker")
			require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", job.UUID.String()))
			_, err := db.AddCommentToJob(job.ID, "author", job.UUID.String())
			require.NoError(t, err)
		}
		_, err := db.AddComment(src.ID, "author", "legacy")
		require.NoError(t, err)

		moved, err := db.MergeRepos(source.ID, target.ID)
		require.NoError(t, err)
		assert := assert.New(t)
		assert.EqualValues(1, moved)
		jobs, err := ListJobs(db, "", target.RootPath, 10, 0)
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			assert.Equal(&dst.ID, job.CommitID)
			review, err := db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			assert.Contains(review.Output, job.UUID.String())
			comments, err := db.GetCommentsForJob(job.ID)
			require.NoError(t, err)
			require.Len(t, comments, 1)
			assert.Equal(job.UUID.String(), comments[0].Response)
		}
		comments, err := db.GetCommentsForCommit(dst.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal("legacy", comments[0].Response)
	})

	t.Run("merge repos moves jobs", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		source := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-source"))
		target := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-target"))

		// Create jobs in source
		commit1 := storagetest.CreateCommit(t, db, source.ID, "merge-sha1")
		storagetest.EnqueueJob(t, db, source.ID, commit1.ID, "merge-sha1")
		commit2 := storagetest.CreateCommit(t, db, source.ID, "merge-sha2")
		storagetest.EnqueueJob(t, db, source.ID, commit2.ID, "merge-sha2")

		// Create job in target
		commit3 := storagetest.CreateCommit(t, db, target.ID, "merge-sha3")
		storagetest.EnqueueJob(t, db, target.ID, commit3.ID, "merge-sha3")

		moved, err := db.MergeRepos(source.ID, target.ID)
		require.NoError(t, err, "MergeRepos failed: %v")

		assert.EqualValues(t, 2, moved)

		// Verify source is deleted
		_, err = db.GetRepoByID(source.ID)
		require.Error(t, err)

		// Verify all jobs now belong to target
		jobs, _ := ListJobs(db, "", target.RootPath, 100, 0)
		assert.Len(t, jobs, 3)
	})

	t.Run("merge same repo returns 0", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "merge-same")

		moved, err := db.MergeRepos(repo.ID, repo.ID)
		require.NoError(t, err, "MergeRepos failed: %v")

		assert.EqualValues(t, 0, moved)

		// Verify repo still exists
		_, err = db.GetRepoByID(repo.ID)
		require.NoError(t, err)
	})

	t.Run("merge empty source", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		source := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-empty-source"))
		target := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-empty-target"))

		moved, err := db.MergeRepos(source.ID, target.ID)
		require.NoError(t, err, "MergeRepos failed: %v")

		assert.EqualValues(t, 0, moved)

		// Source should be deleted even if empty
		_, err = db.GetRepoByID(source.ID)
		require.Error(t, err)
	})

	t.Run("merge moves commits to target", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		source := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-commits-source"))
		target := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-commits-target"))

		// Create commits in source
		commit1 := storagetest.CreateCommit(t, db, source.ID, "commit-sha-1")
		commit2 := storagetest.CreateCommit(t, db, source.ID, "commit-sha-2")
		storagetest.EnqueueJob(t, db, source.ID, commit1.ID, "commit-sha-1")
		storagetest.EnqueueJob(t, db, source.ID, commit2.ID, "commit-sha-2")

		// Verify commits belong to source before merge
		var sourceCommitCount int
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, source.ID).Scan(&sourceCommitCount)
		assert.Equal(t, 2, sourceCommitCount)

		_, err := db.MergeRepos(source.ID, target.ID)
		require.NoError(t, err, "MergeRepos failed: %v")

		// Verify commits now belong to target
		var targetCommitCount int
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, target.ID).Scan(&targetCommitCount)
		assert.Equal(t, 2, targetCommitCount)

		// Verify no commits remain with source ID (source is deleted)
		var orphanedCount int
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, source.ID).Scan(&orphanedCount)
		assert.Equal(t, 0, orphanedCount)
	})

	t.Run("merge preserves source snoozes and later conflict deadline", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		source := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-snooze-source"))
		target := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "merge-snooze-target"))
		sharedWorktree := filepath.Join(t.TempDir(), "shared-worktree")
		uniqueWorktree := filepath.Join(t.TempDir(), "source-worktree")
		now := time.Now().UTC()
		sourceUntil := now.Add(8 * time.Hour)
		_, err := db.SetAgentHookSnooze(
			source.RootPath, sharedWorktree, "main", sourceUntil,
		)
		require.NoError(t, err)
		_, err = db.SetAgentHookSnooze(
			source.RootPath, uniqueWorktree, "feature", now.Add(4*time.Hour),
		)
		require.NoError(t, err)
		_, err = db.SetAgentHookSnooze(
			target.RootPath, sharedWorktree, "main", now.Add(2*time.Hour),
		)
		require.NoError(t, err)
		require.NoError(t, db.SetAnalysisScheduleRetry(t.Context(), source.ID, []storage.AnalysisScheduleEntry{{Type: "refactor"}}))
		require.NoError(t, db.SetAnalysisScheduleRetry(t.Context(), target.ID, []storage.AnalysisScheduleEntry{{Type: "complexity"}}))
		last := now.Truncate(time.Second)
		require.NoError(t, db.SetAnalysisScheduleLastRun(t.Context(), source.ID, last))
		require.NoError(t, db.SetAnalysisScheduleLastRun(t.Context(), target.ID, last))

		_, err = db.MergeRepos(source.ID, target.ID)
		require.NoError(t, err)

		conflict, err := db.ActiveAgentHookSnooze(
			target.RootPath, sharedWorktree, "main", now,
		)
		require.NoError(t, err)
		require.NotNil(t, conflict)
		assert.Equal(t, sourceUntil, conflict.SnoozedUntil)
		unique, err := db.ActiveAgentHookSnooze(
			target.RootPath, uniqueWorktree, "feature", now,
		)
		require.NoError(t, err)
		require.NotNil(t, unique)
		var sourceCount int
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM agent_hook_snoozes WHERE repo_id = ?`, source.ID,
		).Scan(&sourceCount))
		assert.Zero(t, sourceCount)
		retry, err := db.AnalysisScheduleRetry(t.Context(), source.ID)
		require.NoError(t, err)
		assert.Empty(t, retry)
		retry, err = db.AnalysisScheduleRetry(t.Context(), target.ID)
		require.NoError(t, err)
		assert.Equal(t, []storage.AnalysisScheduleEntry{{Type: "complexity"}}, retry)
		sourceLast, err := db.AnalysisScheduleLastRun(t.Context(), source.ID)
		require.NoError(t, err)
		assert.True(t, sourceLast.IsZero())
		targetLast, err := db.AnalysisScheduleLastRun(t.Context(), target.ID)
		require.NoError(t, err)
		assert.Equal(t, last, targetLast)
	})
}

func TestVerdictSuppressionForPromptJobs(t *testing.T) {
	t.Parallel()
	t.Run("prompt jobs do not get verdict computed", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "verdict-prompt-test")

		// Create a prompt job and complete it with output containing verdict-like text
		promptJob := storagetest.MustEnqueuePromptJob(t, db, storage.EnqueueOpts{RepoID: repo.ID, Agent: "codex", Prompt: "Test prompt"})
		// Output that would normally be parsed as FAIL
		storagetest.CompleteTestJob(t, db, promptJob.ID, "Found issues:\n1. Problem A")

		// Fetch via ListJobs and check verdict is nil
		jobs, _ := ListJobs(db, "", repo.RootPath, 100, 0)
		var found *storage.ReviewJob
		for i := range jobs {
			if jobs[i].ID == promptJob.ID {
				found = &jobs[i]
				break
			}
		}

		assert.NotNil(t, found)

		assert.Nil(t, found.Verdict)
	})

	t.Run("regular jobs still get verdict computed", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "verdict-regular-test")
		commit := storagetest.CreateCommit(t, db, repo.ID, "verdict-sha")

		// Create a regular job and complete it
		job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "verdict-sha")
		storagetest.ClaimJob(t, db, "worker-1")
		// Output that should be parsed as PASS
		testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found in this commit.")

		// Fetch via ListJobs and check verdict is set
		jobs, _ := ListJobs(db, "", repo.RootPath, 100, 0)
		var found *storage.ReviewJob
		for i := range jobs {
			if jobs[i].ID == job.ID {
				found = &jobs[i]
				break
			}
		}

		assert.NotNil(t, found)
		if found != nil {
			assert.NotNil(t, found.Verdict)
			assert.Equal(t, "P", *found.Verdict)
		}
	})

	t.Run("branch named prompt with commit_id gets verdict", func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "verdict-branch-prompt")
		// Create a commit for a branch literally named "prompt"
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch-prompt-sha")

		// Enqueue with git_ref = "prompt" but WITH a commit_id (simulating review of branch "prompt")
		result, _ := db.ExecContext(t.Context(), `INSERT INTO review_jobs (repo_id, commit_id, git_ref, agent, reasoning, status) VALUES (?, ?, 'prompt', 'codex', 'thorough', 'queued')`,
			repo.ID, commit.ID)
		jobID, _ := result.LastInsertId()

		storagetest.ClaimJob(t, db, "worker-1")
		// Output that should be parsed as FAIL
		testutil.CompleteReviewFixture(db, jobID, "codex", "prompt", "**Verdict**: FAIL\n\n1. Bug found")

		// Fetch via ListJobs and check verdict IS computed (because commit_id is not NULL)
		jobs, _ := ListJobs(db, "", repo.RootPath, 100, 0)
		var found *storage.ReviewJob
		for i := range jobs {
			if jobs[i].ID == jobID {
				found = &jobs[i]
				break
			}
		}

		assert.NotNil(t, found)

		// This job has commit_id set, so it's NOT a prompt job - verdict should be computed
		if found != nil {
			assert.NotNil(t, found.Verdict)
			assert.Equal(t, "F", *found.Verdict)
		}
	})
}

func TestReviewHistorySeparatesCheckoutState(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	ctx := t.Context()
	var clones []int64
	for _, remote := range []string{"https://example.com/org/widgets.git", "git@example.com:org/widgets", "ssh://git@EXAMPLE.com:22/org/widgets.git"} {
		r, err := db.GetOrCreateRepo(t.TempDir(), remote, "remote")
		require.NoError(t, err)
		clones = append(clones, r.ID)
	}
	for _, other := range []string{"alice@example.com:org/widgets", "https://example.com/org/Widgets.git", "https://example.com:8443/org/widgets"} {
		_, err := db.GetOrCreateRepo(t.TempDir(), other, "remote")
		require.NoError(t, err)
	}
	for _, id := range clones {
		ids, err := db.HistoryRepoIDs(ctx, storage.Repo{ID: id})
		require.NoError(t, err)
		assert.ElementsMatch(t, clones, ids)
	}
	dirty, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: clones[0], Agent: "test", JobType: storage.JobTypeDirty, GitRef: "dirty", DiffContent: "example diff"})
	require.NoError(t, err)
	compact, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: clones[0], Agent: "test", JobType: storage.JobTypeCompact, Prompt: "verify findings"})
	require.NoError(t, err)
	for _, id := range clones {
		jobs, err := ListJobs(db, "", "", 0, 0, storage.WithRepoIDs(clones), storage.WithHistoryCheckout(id))
		require.NoError(t, err)
		want := []int64{compact.ID}
		if id == dirty.RepoID {
			want = append(want, dirty.ID)
		}
		var got []int64
		for _, job := range jobs {
			got = append(got, job.ID)
		}
		assert.ElementsMatch(t, want, got)
	}
}
