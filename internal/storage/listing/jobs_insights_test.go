package listing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListJobsFailedReviewsInWindow(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/synthetic/repo")
	other := storagetest.CreateRepo(t, db, "/synthetic/other")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")
	since := time.Date(2026, time.January, 1, 12, 0, 0, 500_000_000, time.UTC)
	asOf := since.Add(2 * time.Hour)
	cases := []struct {
		name, jobType string
		ref           string
		commitID      any
		verdict       any
		panelRole     string
		branch        string
		finished      string
		errText       string
		legacyDiff    bool
		repoID        int64
		want          bool
	}{
		{name: "review", jobType: storage.JobTypeReview, want: true},
		{name: "range", jobType: storage.JobTypeRange, want: true},
		{name: "dirty", jobType: storage.JobTypeDirty, want: true},
		{name: "synthesis", jobType: storage.JobTypeSynthesis, panelRole: storage.PanelRoleSynthesis, want: true},
		{name: "legacy commit", commitID: commit.ID, want: true},
		{name: "legacy dirty", ref: "dirty", want: true},
		{name: "legacy range", ref: "base..head", want: true},
		{name: "legacy diff", ref: "custom", legacyDiff: true, want: true},
		{name: "legacy task", ref: "task"},
		{name: "goal", jobType: storage.JobTypeGoalReview},
		{name: "compact", jobType: storage.JobTypeCompact},
		{name: "task", jobType: storage.JobTypeTask},
		{name: "insights", jobType: storage.JobTypeInsights},
		{name: "null verdict", jobType: storage.JobTypeReview},
		{name: "passing", jobType: storage.JobTypeReview, verdict: 1},
		{name: "with error", jobType: storage.JobTypeReview, errText: "boom"},
		{name: "panel member", jobType: storage.JobTypeReview, panelRole: storage.PanelRoleMember},
		{name: "other branch", jobType: storage.JobTypeReview, branch: "feature"},
		{name: "other repo", jobType: storage.JobTypeReview, repoID: other.ID},
		{name: "before window", jobType: storage.JobTypeReview, finished: since.Add(-time.Millisecond).Format(time.RFC3339Nano)},
		{name: "at window start", jobType: storage.JobTypeReview, finished: since.Format(time.RFC3339Nano), want: true},
		{name: "at window end", jobType: storage.JobTypeReview, finished: asOf.Format(time.RFC3339Nano), want: true},
		{name: "after window end", jobType: storage.JobTypeReview, finished: asOf.Add(time.Millisecond).Format(time.RFC3339Nano)},
		{name: "offset at window", jobType: storage.JobTypeReview, finished: "2026-01-01T07:00:00.500-05:00", want: true},
	}
	var wantIDs []int64
	for i, tc := range cases {
		if tc.repoID == 0 {
			tc.repoID = repo.ID
		}
		if tc.branch == "" {
			tc.branch = "main"
		}
		if tc.ref == "" {
			tc.ref = "abc123"
		}
		if tc.finished == "" {
			tc.finished = since.Add(time.Hour).Format(time.RFC3339Nano)
		}
		if tc.verdict == nil && tc.name != "null verdict" {
			tc.verdict = 0
		}
		_, err := db.ExecContext(t.Context(), `INSERT INTO review_jobs
			(id, repo_id, commit_id, git_ref, branch, agent, status, job_type, panel_role, error, finished_at, enqueued_at)
			VALUES (?, ?, ?, ?, ?, 'test', 'done', ?, ?, ?, ?, ?)`,
			i+1, tc.repoID, tc.commitID, tc.ref, tc.branch, tc.jobType, tc.panelRole, tc.errText, tc.finished,
			since.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
		require.NoError(t, err)
		if tc.legacyDiff {
			_, err = db.ExecContext(t.Context(), `INSERT INTO job_content (job_id, diff_content) VALUES (?, 'diff')`, i+1)
			require.NoError(t, err)
		}
		_, err = db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, verdict_bool)
			VALUES (?, 'test', 'Synthetic review', ?)`, i+1, tc.verdict)
		require.NoError(t, err)
		if tc.want {
			wantIDs = append([]int64{int64(i + 1)}, wantIDs...)
		}
	}
	opts := []storage.ListJobsOption{storage.WithoutPrompt(), storage.WithBranch("main"), storage.WithExcludePanelRole(storage.PanelRoleMember), storage.WithFailedReviewsInWindow(since, asOf)}
	jobs, err := ListJobs(db, string(storage.JobStatusDone), repo.RootPath, 0, 0, opts...)
	require.NoError(t, err)
	var gotIDs []int64
	for _, job := range jobs {
		gotIDs = append(gotIDs, job.ID)
	}
	assert.Equal(t, wantIDs, gotIDs)
	limited, err := ListJobs(db, string(storage.JobStatusDone), repo.RootPath, 2, 0, opts...)
	require.NoError(t, err)
	require.Len(t, limited, 2)
	for i, job := range limited {
		assert.Equal(t, wantIDs[i], job.ID)
	}

	// Verify the production query seeks the completion window via idx_review_jobs_analytics.
	var listOpts storage.ListJobsOptions
	for _, opt := range opts {
		opt(&listOpts)
	}
	query, args, _, err := listJobsQuery(string(storage.JobStatusDone), repo.RootPath, 0, 0, listOpts)
	require.NoError(t, err)
	plan := storagetest.QueryPlan(t, db, query, args...)
	assert.Contains(t, plan, "SEARCH j USING INDEX idx_review_jobs_analytics (<expr>>? AND <expr><?)")
}
