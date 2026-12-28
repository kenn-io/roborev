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
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestProcessJobUsesRepoReviewContextCount(t *testing.T) {
	const parentReview = "parent review finding for context"
	tests := []struct {
		name         string
		repoConfig   string
		wantPrevious bool
	}{
		{"repo unset inherits global", "", true},
		{"repo zero disables context", "review_context_count = 0\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			require.Equal(t, 3, tc.Pool.CfgGetter.Config().ReviewContextCount)
			reviewer := &agent.FakeAgent{
				NameStr: "context-count-review",
				ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
					return string(testutil.ReviewFixtureJSON("No issues found.")), nil
				},
			}
			agent.RegisterForTest(t, reviewer)

			parent := tc.GitRepo.CommitFile("parent.txt", "parent\n", "parent")
			testutil.CreateCompletedReview(t, tc.DB, tc.Repo.ID, parent, "test", parentReview)
			if tt.repoConfig != "" {
				require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte(tt.repoConfig), 0o644))
			}
			head := tc.GitRepo.CommitFile("head.txt", "head\n", "head")
			job := tc.createJobWithAgent(t, head, reviewer.NameStr)
			claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

			review, err := tc.DB.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			if tt.wantPrevious {
				assert.Contains(t, review.Prompt, "## Previous Reviews")
				assert.Contains(t, review.Prompt, parentReview)
			} else {
				assert.NotContains(t, review.Prompt, "## Previous Reviews")
				assert.NotContains(t, review.Prompt, parentReview)
			}
		})
	}
}

func TestProcessDirtyJobStartsHistoryAtSavedCommit(t *testing.T) {
	const (
		savedReview = "review of the commit saved on the job"
		laterReview = "review of the commit made while the job waited"
	)
	tc := newWorkerTestContext(t, 1)
	reviewer := &agent.FakeAgent{
		NameStr: "dirty-history-review",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
	agent.RegisterForTest(t, reviewer)

	saved := tc.GitRepo.CommitFile("saved.txt", "saved\n", "saved")
	testutil.CreateCompletedReview(t, tc.DB, tc.Repo.ID, saved, "test", savedReview)
	later := tc.GitRepo.CommitFile("later.txt", "later\n", "later")
	testutil.CreateCompletedReview(t, tc.DB, tc.Repo.ID, later, "test", laterReview)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, saved, "Author", "Subject", time.Now())
	require.NoError(t, err)
	diff := "diff --git a/dirty.txt b/dirty.txt\n+dirty\n"
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: "dirty",
		DiffContent: diff, JobType: storage.JobTypeDirty, Agent: reviewer.NameStr,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Prompt, savedReview)
	assert.NotContains(t, review.Prompt, laterReview)
}
