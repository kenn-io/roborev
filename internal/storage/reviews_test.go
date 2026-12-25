package storage

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAddCommentToJobAllStates verifies that comments can be added to jobs
// in any state: queued, running, done, failed, and canceled.
func TestAddCommentToJobAllStates(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-repo")
	commit := createCommit(t, db, repo.ID, "abc123")

	testCases := []struct {
		name   string
		status JobStatus
	}{
		{"queued job", JobStatusQueued},
		{"running job", JobStatusRunning},
		{"completed job", JobStatusDone},
		{"failed job", JobStatusFailed},
		{"canceled job", JobStatusCanceled},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			job := enqueueJob(t, db, repo.ID, commit.ID, "abc123")
			setJobStatus(t, db, job.ID, tc.status)

			// Verify job is in expected state
			updatedJob, err := db.GetJobByID(job.ID)
			require.NoError(t, err, "Failed to verify job status: %v")

			assert.Equal(t, updatedJob.Status, tc.status)

			// Add a comment to the job
			comment := "Test comment for " + tc.name
			resp, err := db.AddCommentToJob(job.ID, "test-user", comment)
			require.NoError(t, err, "AddCommentToJob failed for %s: %v", tc.name)

			// Verify the comment was added
			assert.NotNil(t, resp)
			verifyComment(t, *resp, "test-user", comment)
			assert.False(t, resp.JobID == nil || *resp.JobID != job.ID)

			// Verify we can retrieve the comment
			comments, err := db.GetCommentsForJob(job.ID)
			require.NoError(t, err, "GetCommentsForJob failed: %v")

			assert.Len(t, comments, 1)
			verifyComment(t, comments[0], "test-user", comment)
		})
	}
}

// TestAddCommentToJobNonExistent verifies that adding a comment to a
// non-existent job returns an appropriate error.
func TestAddCommentToJobNonExistent(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	// Try to add a comment to a job that doesn't exist
	_, err := db.AddCommentToJob(99999, "test-user", "This should fail")
	require.Error(t, err)
	assert.Equal(t, err, sql.ErrNoRows)
}

// TestAddCommentToJobMultipleComments verifies that multiple comments
// can be added to the same job.
func TestAddCommentToJobMultipleComments(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "abc123")
	setJobStatus(t, db, job.ID, JobStatusRunning)

	// Add multiple comments from different users
	comments := []struct {
		user    string
		message string
	}{
		{"alice", "First comment while job is running"},
		{"bob", "Second comment from another user"},
		{"alice", "Third comment from alice again"},
	}

	for _, c := range comments {
		_, err := db.AddCommentToJob(job.ID, c.user, c.message)
		require.NoError(t, err, "AddCommentToJob failed for %s: %v", c.user)

	}

	// Verify all comments were added
	retrieved, err := db.GetCommentsForJob(job.ID)
	require.NoError(t, err, "GetCommentsForJob failed: %v")

	assert.Len(t, comments, len(retrieved))

	// Verify comments are in order
	for i, c := range comments {
		verifyComment(t, retrieved[i], c.user, c.message)
	}
}

func TestReviewUUIDGuards(t *testing.T) {
	t.Parallel()

	t.Run("matching UUID allows comment and close", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/review-uuid-match", "review-uuid-match")
		claimJob(t, env.db, "worker-1")
		require.NoError(t, completeReviewFixture(env.db, env.job.ID, "test", "prompt", "finding"))
		review, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err)
		require.NotNil(t, review.UUID)

		response, err := env.db.AddCommentToJobWithSourceIfReviewUUID(
			env.job.ID, *review.UUID, "reviewer", "assessment", ResponseSourceLocal,
		)
		require.NoError(t, err)
		assert.Equal(t, "assessment", response.Response)
		require.NoError(t, env.db.MarkReviewClosedByJobIDIfReviewUUID(env.job.ID, *review.UUID, true))

		updated, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err)
		assert.True(t, updated.Closed)
		comments, err := env.db.GetCommentsForJob(env.job.ID)
		require.NoError(t, err)
		assert.Len(t, comments, 1)
	})

	t.Run("replaced UUID rejects stale comment and close", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/review-uuid-replaced", "review-uuid-replaced")
		claimJob(t, env.db, "worker-1")
		require.NoError(t, completeReviewFixture(env.db, env.job.ID, "test", "prompt", "finding"))
		review, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err)
		require.NotNil(t, review.UUID)
		replacedUUID := uuid.New()
		_, err = env.db.ExecContext(t.Context(), `UPDATE reviews SET uuid = ?, closed = 0 WHERE job_id = ?`, replacedUUID, env.job.ID)
		require.NoError(t, err)

		_, err = env.db.AddCommentToJobWithSourceIfReviewUUID(
			env.job.ID, *review.UUID, "reviewer", "stale assessment", ResponseSourceLocal,
		)
		require.ErrorIs(t, err, ErrReviewChanged)
		err = env.db.MarkReviewClosedByJobIDIfReviewUUID(env.job.ID, *review.UUID, true)
		require.ErrorIs(t, err, ErrReviewChanged)

		updated, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err)
		assert.Equal(t, replacedUUID, *updated.UUID)
		assert.False(t, updated.Closed)
		comments, err := env.db.GetCommentsForJob(env.job.ID)
		require.NoError(t, err)
		assert.Empty(t, comments)
	})

	t.Run("missing review returns no rows", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/review-uuid-missing", "review-uuid-missing")
		expectedUUID := uuid.New()
		for _, tc := range []struct {
			name  string
			jobID int64
		}{
			{name: "job without review", jobID: env.job.ID},
			{name: "missing job", jobID: 99999},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := env.db.AddCommentToJobWithSourceIfReviewUUID(
					tc.jobID, expectedUUID, "reviewer", "assessment", ResponseSourceLocal,
				)
				require.ErrorIs(t, err, sql.ErrNoRows)
				err = env.db.MarkReviewClosedByJobIDIfReviewUUID(tc.jobID, expectedUUID, true)
				require.ErrorIs(t, err, sql.ErrNoRows)
			})
		}
	})
}

func TestGetAllCommentsForJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	_, commit, job := createJobChain(t, db, "/tmp/test-repo", "abc1234")
	machineID, _ := db.GetMachineID()

	// Insert with explicit timestamps to avoid flaky ordering
	t1 := "2026-03-15T10:00:00Z"
	t2 := "2026-03-15T11:00:00Z"
	t3 := "2026-03-15T12:00:00Z"

	_, err := db.ExecContext(t.Context(),
		`INSERT INTO responses (job_id, responder, response, uuid, source_machine_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		job.ID, "alice", "Job-based comment", uuid.New(), machineID, t1,
	)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(),
		`INSERT INTO responses (commit_id, responder, response, uuid, source_machine_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		commit.ID, "bob", "Legacy commit comment", uuid.New(), machineID, t2,
	)
	require.NoError(t, err)

	t.Run("merges job and legacy commit comments", func(t *testing.T) {
		all, err := db.GetAllCommentsForJob(job.ID, commit.ID, "")
		require.NoError(t, err)
		require.Len(t, all, 2)
		assert.Equal(t, "alice", all[0].Responder)
		assert.Equal(t, "bob", all[1].Responder)
	})

	t.Run("skips legacy fallback when commitID is zero and no gitRef", func(t *testing.T) {
		all, err := db.GetAllCommentsForJob(job.ID, 0, "")
		require.NoError(t, err)
		require.Len(t, all, 1)
		assert.Equal(t, "alice", all[0].Responder)
	})

	t.Run("falls back to SHA when commitID is zero", func(t *testing.T) {
		all, err := db.GetAllCommentsForJob(job.ID, 0, "abc1234")
		require.NoError(t, err)
		require.Len(t, all, 2)
		assert.Equal(t, "alice", all[0].Responder)
		assert.Equal(t, "bob", all[1].Responder)
	})

	t.Run("dirty job skips base commit legacy comments", func(t *testing.T) {
		diff := "diff --git a/file.go b/file.go\n+dirty\n"
		dirtyJob, err := db.EnqueueJob(EnqueueOpts{
			RepoID:      job.RepoID,
			CommitID:    commit.ID,
			GitRef:      "dirty",
			Agent:       "test",
			JobType:     JobTypeDirty,
			DiffContent: diff,
		})
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO responses (job_id, responder, response, uuid, source_machine_id, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			dirtyJob.ID, "dana", "Dirty job comment", uuid.New(), machineID, t3,
		)
		require.NoError(t, err)

		commitID, fallbackSHA := dirtyJob.LegacyCommentLookupTarget()
		all, err := db.GetAllCommentsForJob(dirtyJob.ID, commitID, fallbackSHA)
		require.NoError(t, err)
		require.Len(t, all, 1)
		assert.Equal(t, "dana", all[0].Responder)
	})

	t.Run("deduplicates overlapping comments", func(t *testing.T) {
		// Insert a response linked to both job_id AND commit_id to
		// exercise the dedup branch — it appears in both queries.
		_, err := db.ExecContext(t.Context(),
			`INSERT INTO responses (job_id, commit_id, responder, response, uuid, source_machine_id, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			job.ID, commit.ID, "charlie", "Dual-linked comment",
			uuid.New(), machineID, t3,
		)
		require.NoError(t, err)

		all, err := db.GetAllCommentsForJob(job.ID, commit.ID, "")
		require.NoError(t, err)
		// alice (job), bob (commit), charlie (both) — charlie should
		// appear only once despite matching both queries.
		require.Len(t, all, 3)
		assert.Equal(t, "alice", all[0].Responder)
		assert.Equal(t, "bob", all[1].Responder)
		assert.Equal(t, "charlie", all[2].Responder)
	})

	t.Run("returns error on legacy lookup failure", func(t *testing.T) {
		// Use a hex string that looks like a SHA but doesn't exist in the
		// commits table to trigger a legacy lookup error.
		all, err := db.GetAllCommentsForJob(job.ID, 0, "deadbeefdeadbeef")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "legacy comment lookup")
		// Job-based comments should still be returned (alice + charlie
		// which was dual-linked in the dedup subtest above).
		require.Len(t, all, 2)
		assert.Equal(t, "alice", all[0].Responder)
		assert.Equal(t, "charlie", all[1].Responder)
	})
}

func TestGetJobsWithReviewsByIDs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-repo")

	// Job 1: with review
	job1 := createCompletedJobWithOptions(t, db, EnqueueOpts{RepoID: repo.ID, GitRef: "abc123"}, "output1")

	// Job 3: with review
	// Note: We create job3 before job2 so that the queue is empty when we claim/complete job3.
	// If job2 were created first, ClaimJob would pick it up instead.
	job3 := createCompletedJobWithOptions(t, db, EnqueueOpts{RepoID: repo.ID, GitRef: "ghi789"}, "output3")

	// Job 2: no review (still queued)
	job2 := enqueueJob(t, db, repo.ID, 0, "def456")

	// Job 4: does not exist
	nonExistentJobID := int64(9999)

	t.Run("fetch multiple jobs", func(t *testing.T) {
		jobIDs := []int64{job1.ID, job2.ID, job3.ID, nonExistentJobID}
		results, err := db.GetJobsWithReviewsByIDs(jobIDs)
		require.NoError(t, err, "GetJobsWithReviewsByIDs failed: %v")

		assert.Len(t, results, 3)

		// Check job 1 (with review)
		res1, ok := results[job1.ID]
		assert.True(t, ok)
		assert.Equal(t, job1.ID, res1.Job.ID)
		assert.NotNil(t, res1.Review, "Expected review for job 1, but got nil")
		if res1.Review != nil {
			assert.Contains(t, res1.Review.Output, "output1")
		}

		// Check job 2 (no review)
		res2, ok := results[job2.ID]
		assert.True(t, ok)
		assert.Equal(t, job2.ID, res2.Job.ID)
		assert.Nil(t, res2.Review)

		// Check job 3 (with review)
		res3, ok := results[job3.ID]
		assert.True(t, ok)
		assert.NotNil(t, res3.Review, "Expected review for job 3, but got nil")
		if res3.Review != nil {
			assert.Contains(t, res3.Review.Output, "output3")
		}

		// Check non-existent job
		_, ok = results[nonExistentJobID]
		assert.False(t, ok)
	})

	t.Run("empty id list", func(t *testing.T) {
		results, err := db.GetJobsWithReviewsByIDs([]int64{})
		require.NoError(t, err, "GetJobsWithReviewsByIDs with empty slice failed: %v")

		assert.Empty(t, results)
	})

	t.Run("only non-existent ids", func(t *testing.T) {
		results, err := db.GetJobsWithReviewsByIDs([]int64{999, 998, 997})
		require.NoError(t, err, "GetJobsWithReviewsByIDs with non-existent IDs failed: %v")

		assert.Empty(t, results)
	})
}

// TestReviewLoadersHydrateJob verifies every single-review loader carries the
// job's columns and stored verdict through hydration, for a fully populated
// passing job and a failing job with the optional columns left empty.
func TestReviewLoadersHydrateJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/review-loaders")

	type want struct {
		model, branch, backupAgent, backupModel, minSeverity, verdict string
		verdictBool                                                   int
	}
	cases := []struct {
		name   string
		opts   EnqueueOpts
		output string
		want   want
	}{
		{
			name: "populated pass",
			opts: EnqueueOpts{
				GitRef: "loaders-pass", Agent: "codex", Model: "o3", Reasoning: "thorough", Branch: "feature/x",
				BackupAgent: "claude-code", BackupModel: "opus", MinSeverity: "high",
			},
			output: "No issues found.\n\n## Verdict: PASS",
			want: want{
				model: "o3", branch: "feature/x", backupAgent: "claude-code", backupModel: "opus",
				minSeverity: "high", verdict: "P", verdictBool: 1,
			},
		},
		{
			name:   "empty fail",
			opts:   EnqueueOpts{GitRef: "loaders-fail", Agent: "codex"},
			output: "- High — Bug found",
			want:   want{verdict: "F"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.RepoID = repo.ID
			opts.CommitID = createCommit(t, db, repo.ID, opts.GitRef).ID
			job := createCompletedJobWithOptions(t, db, opts, tc.output)

			loaders := map[string]func() (*Review, error){
				"GetReviewByJobID": func() (*Review, error) { return db.GetReviewByJobID(job.ID) },
				"GetReviewByCommitSHA": func() (*Review, error) {
					return db.GetReviewByCommitSHA(opts.GitRef)
				},
				"GetJobsWithReviewsByIDs": func() (*Review, error) {
					results, err := db.GetJobsWithReviewsByIDs([]int64{job.ID})
					if err != nil {
						return nil, err
					}
					result := results[job.ID]
					if result.Review != nil {
						result.Review.Job = &result.Job
					}
					return result.Review, nil
				},
			}
			for name, load := range loaders {
				t.Run(name, func(t *testing.T) {
					assert := assert.New(t)
					review, err := load()
					require.NoError(t, err)
					require.NotNil(t, review)
					require.NotNil(t, review.Job)
					require.NotNil(t, review.VerdictBool)
					require.NotNil(t, review.Job.Verdict)
					assert.Equal(tc.want.model, review.Job.Model)
					assert.Equal(tc.want.branch, review.Job.Branch)
					assert.Equal(tc.want.backupAgent, review.Job.BackupAgent)
					assert.Equal(tc.want.backupModel, review.Job.BackupModel)
					assert.Equal(tc.want.minSeverity, review.Job.MinSeverity)
					assert.Equal(tc.want.verdict, *review.Job.Verdict)
					assert.Equal(tc.want.verdictBool, *review.VerdictBool)
				})
			}
		})
	}
}

// TestGetReviewByJobIDMissingVerdictDoesNotParseMarkdown verifies a legacy
// review without a stored verdict stays unrated instead of parsing its text.
func TestGetReviewByJobIDMissingVerdictDoesNotParseMarkdown(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/verdict-read-test")
	commit := createCommit(t, db, repo.ID, "vread123")

	job := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "vread123",
		Agent:    "codex",
	}, "No issues found.")

	// Simulate a legacy row by setting verdict_bool to NULL.
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = NULL WHERE job_id = ?`, job.ID)
	require.NoError(t, err)

	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Nil(t, review.VerdictBool)
	require.NotNil(t, review.Job)
	assert.Nil(t, review.Job.Verdict)
}

func TestReviewLoadersUseStoredStructuredVerdict(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/structured-verdict-read-test")
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		GitRef:      "structured-verdict-ref",
		Agent:       "test",
		ReviewType:  "custom-review",
		MinSeverity: "high",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.CompleteJobResult(
		job.ID,
		"test",

		ReviewCompletion{
			Output: "## Summary\n\nHigh: no actionable findings.\n\n" +
				"No findings at or above the configured severity threshold.\n",
			Verdict: VerdictPass,
			StructuredOutput: jsontext.Value(`{
	  "schema_version":1,
	  "summary":"High: no actionable findings.",
  "findings":[
    {"severity":"low","problem":"Name is vague.","fix":"Rename it.","location":null}
  ]
}`),
		}))
	loaders := []struct {
		name string
		load func(*testing.T) *Review
	}{
		{
			name: "by job ID",
			load: func(t *testing.T) *Review {
				review, err := db.GetReviewByJobID(job.ID)
				require.NoError(t, err)
				return review
			},
		},
		{
			name: "all for ref",
			load: func(t *testing.T) *Review {
				reviews, err := db.GetAllReviewsForGitRef(t.Context(), job.GitRef, []int64{repo.ID})
				require.NoError(t, err)
				require.Len(t, reviews, 1)
				return &reviews[0]
			},
		},
	}
	for _, tc := range loaders {
		t.Run(tc.name, func(t *testing.T) {
			review := tc.load(t)
			assert := assert.New(t)
			assert.Equal(VerdictPass, review.Verdict())
			assert.NotNil(review.VerdictBool)
			assert.NotEmpty(review.StructuredOutput)
		})
	}
}

// createCompletedJobWithOptions helper creates a job, claims it, and completes it.
func createCompletedJobWithOptions(t *testing.T, db *DB, opts EnqueueOpts, output string) *ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(opts)
	require.NoError(t, err, "EnqueueJob failed: %v")

	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err, "ClaimJob failed: %v")

	assert.NotNil(t, claimed)
	assert.Equal(t, claimed.ID, job.ID)

	agent := opts.Agent
	if agent == "" {
		agent = "test-agent"
	}

	require.NoError(t, completeReviewFixture(db, job.ID, agent, "prompt", output), "CompleteJob failed")

	// Refresh job to get updated status/fields
	updatedJob, err := db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID failed: %v")

	assert.Equal(t, JobStatusDone, updatedJob.Status)
	return updatedJob
}

func TestGetRecentRangeReviewCandidates(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/range-context-repo")
	otherRepo := createRepo(t, db, "/tmp/other-range-context-repo")

	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..older", Agent: "test", JobType: JobTypeRange,
	}, "older")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..newer", Agent: "test", JobType: JobTypeSynthesis, PanelRole: PanelRoleSynthesis,
	}, "newer")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..member", Agent: "test", JobType: JobTypeRange, PanelRole: PanelRoleMember,
	}, "member")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "commit", Agent: "test", JobType: JobTypeReview,
	}, "commit")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..task", Agent: "test", JobType: JobTypeTask,
	}, "task")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: otherRepo.ID, GitRef: "base..other", Agent: "test", JobType: JobTypeRange,
	}, "other")

	candidates, err := db.GetRecentRangeReviewCandidates(t.Context(), repo.ID)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, "base..newer", candidates[0].GitRef)
	assert.Equal(t, "base..older", candidates[1].GitRef)
	assert.Equal(t, []RangeReviewCandidate{
		{JobID: candidates[0].JobID, GitRef: "base..newer"},
		{JobID: candidates[1].JobID, GitRef: "base..older"},
	}, candidates)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = db.GetRecentRangeReviewCandidates(ctx, repo.ID)
	require.ErrorIs(t, err, context.Canceled)
}

// TestGetReviewByCommitSHAIgnoresNonReviewJobs verifies that a newer non-review
// job sharing the same git_ref (e.g. a fix job, which inherits the parent's ref)
// does not shadow an existing completed review. The lookup must still resolve the
// canonical SHA-review row, not return ErrNoRows.
func TestGetReviewByCommitSHAIgnoresNonReviewJobs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/shadow-test")
	commit := createCommit(t, db, repo.ID, "shadow123")

	reviewJob := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "shadow123",
		Agent:    "codex",
	}, "No issues found.")

	// A newer fix job inherits the parent's git_ref. Without scoping the
	// lookup to review-producing job types, this shadows the real review.
	fixJob, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		GitRef:      "shadow123",
		Agent:       "codex",
		JobType:     JobTypeFix,
		ParentJobID: reviewJob.ID,
	})
	require.NoError(t, err)
	assert.Greater(fixJob.ID, reviewJob.ID, "fix job is newer")

	review, err := db.GetReviewByCommitSHA("shadow123")
	require.NoError(t, err, "fix job must not shadow the review")
	require.NotNil(t, review.Job)
	assert.Equal(reviewJob.ID, review.JobID, "resolves the canonical review job")
	assert.Contains(review.Output, "No issues found.")
}

func TestRefLookupIgnoresAutomaticDesignReviews(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, t.TempDir())
	ids := []int64{repo.ID}
	const ref = "abc123"
	opts := EnqueueOpts{RepoID: repo.ID, GitRef: ref, Agent: "test", JobType: JobTypeReview}
	code := createCompletedJobWithOptions(t, db, opts, "Findings: missing validation")
	opts.Source = JobSourceAutoDesign
	opts.ReviewType = "design"
	design, err := db.EnqueueJob(opts)
	require.NoError(t, err)

	checkLookup := func(t *testing.T) {
		t.Helper()
		review, err := db.ReviewByRef(t.Context(), ref, ids)
		require.NoError(t, err)
		assert.Equal(t, code.ID, review.JobID)
		jobs, err := db.ListJobs("", "", 1, 0, WithRepoIDs(ids), WithHistoryCheckout(repo.ID), WithGitRef(ref))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, code.ID, jobs[0].ID)
	}
	t.Run("queued", checkLookup)
	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, design.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, design.ID, opts.Agent, "prompt", "No issues found."))
	t.Run("done", checkLookup)

	history, err := db.GetAllReviewsForGitRef(t.Context(), ref, ids)
	require.NoError(t, err)
	assert.Len(t, history, 2)
}

func TestRefLookupRangeFallbackIgnoresAutomaticDesignReviews(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, t.TempDir())
	ids := []int64{repo.ID}
	const tip = "def456"
	rangeOpts := EnqueueOpts{RepoID: repo.ID, GitRef: "abc123.." + tip, Agent: "test", JobType: JobTypeRange}
	code := createCompletedJobWithOptions(t, db, rangeOpts, "Findings: missing validation")
	rangeOpts.Source, rangeOpts.ReviewType = JobSourceAutoDesign, "design"
	createCompletedJobWithOptions(t, db, rangeOpts, "No issues found.")
	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: tip, Agent: "test", JobType: JobTypeReview,
		Source: JobSourceAutoDesign, ReviewType: "design",
	}, "No issues found.")

	review, err := db.LookupReviewByRef(t.Context(), tip, ids, true)
	require.NoError(t, err)
	assert.Equal(t, code.ID, review.JobID)
	jobs, err := db.ListJobs("", "", 0, 0, WithRepoIDs(ids), WithHistoryCheckout(repo.ID), WithGitRef(tip), WithRangeFallback())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, code.ID, jobs[0].ID)
}

func TestGetAllReviewsForGitRefExcludesPanelMembers(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/panel-previous-attempts")
	runUUID := uuid.New()

	member := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:       repo.ID,
		GitRef:       "panel-ref",
		Agent:        "codex",
		JobType:      JobTypeReview,
		PanelRunUUID: &runUUID,
		PanelRole:    PanelRoleMember,
	}, "member output")
	synth := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:       repo.ID,
		GitRef:       "panel-ref",
		Agent:        "codex",
		JobType:      JobTypeSynthesis,
		PanelRunUUID: &runUUID,
		PanelRole:    PanelRoleSynthesis,
	}, "synthesis output")

	createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID: repo.ID, GitRef: "panel-ref", Agent: "test", JobType: JobTypeTask,
	}, "task output")

	reviews, err := db.GetAllReviewsForGitRef(t.Context(), "panel-ref", []int64{repo.ID})
	require.NoError(t, err)

	require.Len(t, reviews, 1, "panel member reviews must not feed sibling prompts")
	assert.Equal(t, synth.ID, reviews[0].JobID)
	assert.NotEqual(t, member.ID, reviews[0].JobID)
}

func TestFindCompatibleReusableSessionCandidatesExcludesPanelAndNonReviewJobs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	repo := createRepo(t, db, "/tmp/session-candidates")
	branch := "feature/session"
	runUUID := uuid.New()

	normalCommit := createCommit(t, db, repo.ID, "session-normal")
	normal := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:     repo.ID,
		CommitID:   normalCommit.ID,
		GitRef:     "session-normal",
		Branch:     branch,
		Agent:      "codex",
		ReviewType: "default",
		JobType:    JobTypeReview,
	}, "normal output")
	setJobSession(t, db, normal.ID, "session-normal")

	member := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:       repo.ID,
		GitRef:       "session-member",
		Branch:       branch,
		Agent:        "codex",
		ReviewType:   "default",
		JobType:      JobTypeReview,
		PanelRunUUID: &runUUID,
		PanelRole:    PanelRoleMember,
	}, "member output")
	setJobSession(t, db, member.ID, "session-member")

	synth := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:       repo.ID,
		GitRef:       "session-synthesis",
		Branch:       branch,
		Agent:        "codex",
		ReviewType:   "default",
		JobType:      JobTypeSynthesis,
		PanelRunUUID: &runUUID,
		PanelRole:    PanelRoleSynthesis,
	}, "synthesis output")
	setJobSession(t, db, synth.ID, "session-synthesis")

	fix := createCompletedJobWithOptions(t, db, EnqueueOpts{
		RepoID:      repo.ID,
		GitRef:      "session-fix",
		Branch:      branch,
		Agent:       "codex",
		ReviewType:  "default",
		JobType:     JobTypeFix,
		ParentJobID: normal.ID,
	}, "fix output")
	setJobSession(t, db, fix.ID, "session-fix")

	candidates, err := db.FindCompatibleReusableSessionCandidates(ReusableSessionQuery{
		RepoID: repo.ID, Branch: branch, Agent: "codex", Reasoning: "thorough",
		ReviewType: "default", SourceMachineID: machineID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(normal.ID, candidates[0].ID)
	assert.Equal("session-normal", candidates[0].SessionID)
	assert.NotEqual(member.ID, candidates[0].ID)
	assert.NotEqual(synth.ID, candidates[0].ID)
	assert.NotEqual(fix.ID, candidates[0].ID)
}

func TestFindCompatibleReusableSessionCandidatesIncludesRangeAndDirtyReviewJobs(t *testing.T) {
	t.Parallel()
	const branch = "feature/session"
	cases := []struct {
		name       string
		repoPath   string
		withCommit bool
		opts       EnqueueOpts
		output     string
		sessionID  string
		wantGitRef string
	}{
		{
			name:     "range",
			repoPath: "/tmp/session-range-candidates",
			opts: EnqueueOpts{
				GitRef:     "base..head",
				Branch:     branch,
				Agent:      "codex",
				ReviewType: "default",
				JobType:    JobTypeRange,
			},
			output:     "range output",
			sessionID:  "session-range",
			wantGitRef: "base..head",
		},
		{
			name:       "dirty",
			repoPath:   "/tmp/session-dirty-candidates",
			withCommit: true,
			opts: EnqueueOpts{
				GitRef:     "dirty",
				Branch:     branch,
				Agent:      "codex",
				ReviewType: "default",
				JobType:    JobTypeDirty,
				DiffContent: "diff --git a/file.go b/file.go\n" +
					"--- a/file.go\n" +
					"+++ b/file.go\n" +
					"@@ -1 +1 @@\n" +
					"-old\n" +
					"+new\n",
			},
			output:     "dirty output",
			sessionID:  "session-dirty",
			wantGitRef: "dirty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			db := openTestDB(t)
			machineID, err := db.GetMachineID()
			require.NoError(t, err)

			repo := createRepo(t, db, tc.repoPath)
			opts := tc.opts
			opts.RepoID = repo.ID
			if tc.withCommit {
				commit := createCommit(t, db, repo.ID, "dirty-base-sha")
				opts.CommitID = commit.ID
			}
			job := createCompletedJobWithOptions(t, db, opts, tc.output)
			setJobSession(t, db, job.ID, tc.sessionID)

			candidates, err := db.FindCompatibleReusableSessionCandidates(ReusableSessionQuery{
				RepoID: repo.ID, Branch: branch, Agent: "codex", Reasoning: "thorough",
				ReviewType: "default", SourceMachineID: machineID, Limit: 10,
			})
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			assert.Equal(job.ID, candidates[0].ID)
			assert.Equal(tc.sessionID, candidates[0].SessionID)
			assert.Equal(tc.wantGitRef, candidates[0].GitRef)
		})
	}
}

func TestFindCompatibleReusableSessionCandidatesMatchesBranchSourceAndCLI(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "compatible-session-source")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	enqueueCompleted := func(source, sessionID, sessionCLI string) ReviewJob {
		job, enqueueErr := db.EnqueueJob(EnqueueOpts{
			RepoID: repo.ID, GitRef: "abc123", Branch: "feature/session",
			Agent: "test", Source: source,
		})
		require.NoError(t, enqueueErr)
		claimed, claimErr := db.ClaimJob("session-worker")
		require.NoError(t, claimErr)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, completeReviewFixture(db, job.ID, "test", "prompt", "No issues found."))
		_, updateErr := db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = ?, session_cli = ? WHERE id = ?`, sessionID, sessionCLI, job.ID)
		require.NoError(t, updateErr)
		return *job
	}

	local := enqueueCompleted("", "local-session", "agy")
	query := ReusableSessionQuery{
		RepoID: repo.ID, Branch: "feature/session", Source: JobSourceCI,
		Agent: "test", Reasoning: "thorough", SourceMachineID: machineID,
		SessionCLI: "agy",
	}
	candidates, err := db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	assert.Empty(t, candidates)

	enqueueCompleted(JobSourceCI, "ci-gemini-session", "gemini")
	candidates, err = db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	assert.Empty(t, candidates)

	ci := enqueueCompleted(JobSourceCI, "ci-agy-session", "agy")
	candidates, err = db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, ci.ID, candidates[0].ID)
	assert.NotEqual(t, local.ID, candidates[0].ID)
	assert.Equal(t, "ci-agy-session", candidates[0].SessionID)
	assert.Equal(t, "agy", candidates[0].SessionCLI)
}

func TestFindCompatibleReusableSessionCandidatesMatchesCIPRNumber(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "compatible-session-ci-pr")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	const prNumber = 42
	created, members, _, err := db.CreateCIPanelRun(
		"owner/repo", prNumber, "abc123",
		[]EnqueueOpts{{
			RepoID: repo.ID, GitRef: "abc123", Branch: "feature/session",
			Agent: "test", PanelName: "ci", PanelMemberName: "reviewer",
		}},
		EnqueueOpts{RepoID: repo.ID, GitRef: "abc123", Branch: "feature/session", Agent: "test"},
	)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, members, 1)

	claimed, err := db.ClaimJob("session-worker")
	require.NoError(t, err)
	require.Equal(t, members[0].ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, claimed.ID, "test", "prompt", "No issues found."))
	setJobSession(t, db, claimed.ID, "ci-session")

	query := ReusableSessionQuery{
		RepoID: repo.ID, Branch: "feature/session", Source: JobSourceCI,
		Agent: "test", Reasoning: "thorough", PanelName: "ci",
		PanelMemberName: "reviewer", SourceMachineID: machineID,
		CIPRNumber: prNumber,
	}
	candidates, err := db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, claimed.ID, candidates[0].ID)

	query.CIPRNumber = prNumber + 1
	candidates, err = db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

func setJobSession(t *testing.T, db *DB, jobID int64, sessionID string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = ? WHERE id = ?`, sessionID, jobID)
	require.NoError(t, err)
}

// verifyComment helper checks if a comment matches expected values.
func verifyComment(t *testing.T, actual Response, expectedUser, expectedMsg string) {
	t.Helper()
	assert.Equal(t, expectedUser, actual.Responder)
	assert.Equal(t, expectedMsg, actual.Response)
}
