package workerpool

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestReviewFileCoverageForCommittedInputs(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := tc.GitRepo.CommitFiles(map[string]string{
		"included.txt": "included",
		"excluded.txt": "excluded",
	}, "coverage input")
	job := tc.createJob(t, sha)
	coverage := coverageFromCensus(reviewPathCensusForJob(t.Context(), tc.TmpDir, job, []string{"excluded.txt"}))
	require.NotNil(t, coverage)
	assert.Equal(t, 1, *coverage.Reviewed)
	assert.Equal(t, 1, *coverage.Excluded)
	legacyJob := *job
	legacyJob.JobType = ""
	assert.Nil(t, coverageFromCensus(reviewPathCensusForJob(t.Context(), tc.TmpDir, &legacyJob, nil)))
	dirtyJob := *job
	dirtyJob.JobType = storage.JobTypeDirty
	assert.Nil(t, coverageFromCensus(reviewPathCensusForJob(t.Context(), tc.TmpDir, &dirtyJob, nil)))

	mainBranch := tc.GitRepo.Run("branch", "--show-current")
	tc.GitRepo.Run("checkout", "-b", "coverage-side")
	tc.GitRepo.CommitFile("side.txt", "side", "side")
	tc.GitRepo.Run("checkout", mainBranch)
	tc.GitRepo.CommitFile("main.txt", "main", "main")
	tc.GitRepo.Run("merge", "--no-ff", "coverage-side", "-m", "merge")
	mergeJob := tc.createJob(t, tc.GitRepo.HeadSHA())
	mergeCoverage := coverageFromCensus(reviewPathCensusForJob(t.Context(), tc.TmpDir, mergeJob, nil))
	require.NotNil(t, mergeCoverage)
	assert.Equal(t, 0, *mergeCoverage.Reviewed)
	assert.Equal(t, 0, *mergeCoverage.Excluded)

	invalidJob := tc.createJob(t, "missing-ref")
	assert.Nil(t, coverageFromCensus(reviewPathCensusForJob(t.Context(), tc.TmpDir, invalidJob, nil)))
}

func TestProcessJobStoresCoverageWithoutChangingPrompt(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	// Empty output is not a review and fails the job, so the fixture must
	// return a real (clean) review for a row to be stored.
	baseline := &agent.FakeAgent{
		NameStr: "clean-review",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
	agent.RegisterForTest(t, baseline)

	sha := tc.GitRepo.CommitFile("coverage.go", "package coverage\n", "coverage review")
	job := tc.createJobWithAgent(t, sha, baseline.NameStr)
	_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET min_severity = ? WHERE id = ?`, "medium", job.ID)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	excludes := config.ResolveExcludePatterns(t.Context(), tc.TmpDir, cfg, job.ReviewType)
	minSeverity := "medium"
	builder := prompt.NewBuilderWithConfig(tc.DB, cfg).
		WithContext(t.Context()).
		ForRepo(tc.TmpDir, tc.Repo.ID).
		WithKataClient(kata.NewCLIClient(tc.TmpDir)).WithStructuredOutput(true)
	independent, err := builder.BuildWithSnapshotTarget(
		sha, cfg.ReviewContextCount, "test", job.ReviewType, minSeverity, excludes, prompt.SnapshotTarget{},
	)
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, review.FileCoverage)
	assert.Equal(t, 1, *review.FileCoverage.Reviewed)
	assert.Equal(t, 0, *review.FileCoverage.Excluded)
	require.NotNil(t, review.VerdictBool)
	assert.Equal(t, 1, *review.VerdictBool)
	assert.Equal(t, "medium", review.Job.MinSeverity)
	assert.Equal(t, independent.Prompt, review.Prompt)

	prebuilt, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: *job.CommitID, GitRef: sha, Agent: "test",
		Prompt: "stored prompt", PromptPrebuilt: true, JobType: storage.JobTypeRange,
	})
	require.NoError(t, err)
	prebuiltClaimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, prebuiltClaimed)
	prebuiltReview, err := tc.DB.GetReviewByJobID(prebuilt.ID)
	require.NoError(t, err)
	assert.Nil(t, prebuiltReview.FileCoverage)
}

func TestReviewFileCoverageForUnsupportedCompletionStaysUnknown(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	// The jobs name a real commit, so the worker could measure coverage for
	// them; it must not, because their prompts are not that commit's diff.
	sha := tc.GitRepo.CommitFile("coverage.go", "package coverage\n", "coverage input")
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: sha, Agent: "test", Prompt: "task prompt", JobType: storage.JobTypeTask,
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Nil(t, review.FileCoverage)

	fix, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, Agent: "test", GitRef: "fix", JobType: storage.JobTypeFix,
	})
	require.NoError(t, err)
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running' WHERE id = ?`, fix.ID)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteFixJob(fix.ID, "test", "fix output", ""))
	fixReview, err := tc.DB.GetReviewByJobID(fix.ID)
	require.NoError(t, err)
	assert.Nil(t, fixReview.FileCoverage)
}

// An agent shown an empty diff answers that it found no issues, which reads as
// a passing review. A committed review with nothing left to read after
// exclusions is skipped with a reason, without running the agent. It is not a
// failure either: there was nothing to do.
func TestProcessJobSkipsWhenNothingIsReviewable(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	var calls int
	reviewer := &agent.FakeAgent{
		NameStr: "counting-review",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			calls++
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
	agent.RegisterForTest(t, reviewer)
	tc.GitRepo.CommitFile(".roborev.toml", "exclude_patterns = [\"*.md\"]\n", "exclude docs")

	tests := []struct {
		name     string
		commit   func() string
		wantSkip string // empty: the review runs and completes
	}{
		{
			name: "only excluded files",
			commit: func() string {
				return tc.GitRepo.CommitFiles(map[string]string{
					"README.md":    "docs\n",
					"docs/note.md": "more docs\n",
				}, "docs only")
			},
			wantSkip: "all 2 changed files are excluded",
		},
		{
			name: "empty commit",
			commit: func() string {
				tc.GitRepo.Run("commit", "--allow-empty", "-m", "empty")
				return tc.GitRepo.HeadSHA()
			},
			wantSkip: "the diff is empty",
		},
		{
			name: "dependency metadata only",
			commit: func() string {
				return tc.GitRepo.CommitFile("go.sum", "example.com/m v1.0.0 h1:abc=\n", "deps")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := calls
			job := tc.createAndClaimJobWithAgent(t, tt.commit(), jobtest.TestWorkerID, reviewer.NameStr)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

			stored, err := tc.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			if tt.wantSkip == "" {
				assert.Equal(t, storage.JobStatusDone, stored.Status)
				assert.Equal(t, before+1, calls)
				return
			}
			assert.Equal(t, storage.JobStatusSkipped, stored.Status)
			assert.Contains(t, stored.SkipReason, "nothing to review in")
			assert.Contains(t, stored.SkipReason, tt.wantSkip)
			assert.Empty(t, stored.Error)
			assert.Equal(t, before, calls, "the agent must not run")
		})
	}
}

// A review with nothing to review needs no agent, so it is skipped even while
// its agent is in quota cooldown. A review with changes still waits on the
// agent and fails for the cooldown as before.
func TestProcessJobSkipsDuringAgentCooldown(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	reviewer := &agent.FakeAgent{
		NameStr: "cooling-review",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
	agent.RegisterForTest(t, reviewer)
	tc.Pool.cooldownAgent(reviewer.NameStr, time.Now().Add(time.Hour))

	empty := tc.createAndClaimJobWithAgent(t, tc.GitRepo.CommitFile(".cache/build.txt", "cached\n", "only excluded"), jobtest.TestWorkerID, reviewer.NameStr)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, empty)
	tc.assertJobStatus(t, empty.ID, storage.JobStatusSkipped)

	code := tc.createAndClaimJobWithAgent(t, tc.GitRepo.CommitFile("main.go", "package main\n", "code"), jobtest.TestWorkerID, reviewer.NameStr)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, code)
	stored, err := tc.DB.GetJobByID(code.ID)
	require.NoError(t, err)
	assert.NotEqual(t, storage.JobStatusSkipped, stored.Status)
	assert.NotEqual(t, storage.JobStatusDone, stored.Status)
}

// A stale worktree path that now names a plain directory inside the main
// checkout must not narrow the cooldown census to that directory, which would
// hide the commit's changes and skip a review that has real code.
func TestProcessJobCooldownCensusIgnoresStaleWorktree(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	reviewer := &agent.FakeAgent{
		NameStr: "cooling-stale-review",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
	agent.RegisterForTest(t, reviewer)
	tc.Pool.cooldownAgent(reviewer.NameStr, time.Now().Add(time.Hour))
	stale := filepath.Join(tc.TmpDir, "stale-worktree")
	require.NoError(t, os.MkdirAll(stale, 0o755))

	job := tc.createJobWithAgent(t, tc.GitRepo.CommitFile("main.go", "package main\n", "code"), reviewer.NameStr)
	_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET worktree_path = ? WHERE id = ?`, stale, job.ID)
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	stored, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.NotEqual(t, storage.JobStatusSkipped, stored.Status, "the commit changes main.go")
}
