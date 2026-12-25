package storage

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIncompletePanelOutput(t *testing.T) {
	t.Parallel()
	const summary = "## Summary\n\nNo issues found.\n\n**Reviewers:**"
	assert.Equal(t, "## Summary\n\n**Reviewers:** A\n\n"+summary, IncompletePanelOutput(summary+" A\n\n"+summary+"\nNo issues found.\n"))
	const onlySummary = "## Summary\n\nNo issues found.\n"
	assert.Equal(t, onlySummary, IncompletePanelOutput(onlySummary))
	assert.Equal(t, onlySummary, IncompletePanelOutput(onlySummary+"\nNo issues found.\n"))
}

func TestReviewFindingCounts(t *testing.T) {
	t.Parallel()
	structured := `{"schema_version":2,"summary":"review","verdict":"fail","findings":[{"severity":"critical","problem":"p","fix":"f","location":null},{"severity":"high","problem":"p","fix":"f","location":null},{"severity":"medium","problem":"p","fix":"f","location":null},{"severity":"low","problem":"p","fix":"f","location":null}]}`
	structuredV1 := `{"schema_version":1,"summary":"review","findings":[{"severity":"low","problem":"p","fix":"f","location":null}]}`

	tests := []struct {
		name       string
		structured *string
		want       *FindingCounts
	}{
		{name: "structured v2", structured: &structured, want: &FindingCounts{Critical: 1, High: 1, Medium: 1, Low: 1}},
		{name: "structured v1", structured: &structuredV1, want: &FindingCounts{Low: 1}},
		{name: "valid empty structured output", structured: new(`{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`), want: &FindingCounts{}},
		{name: "missing structured output"},
		{name: "empty structured output", structured: new("")},
		{name: "unable to review", structured: new(`{"schema_version":2,"summary":"unavailable","verdict":"unable_to_review","findings":[]}`)},
		{name: "malformed structured output", structured: new(`{"schema_version":2`)},
		{name: "historical Markdown", structured: new(`{"schema_version":0,"legacy":{"markdown":"Historical review.","recorded_verdict":true}}`)},
		{name: "non-object structured output", structured: new(`[]`)},
		{name: "trailing structured output", structured: new(structured + ` {}`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ReviewFindingCounts(tt.structured))
		})
	}
}

func TestJobFindingCountsEligibility(t *testing.T) {
	t.Parallel()
	commitID := int64(1)
	tests := []struct {
		name string
		job  ReviewJob
		want bool
	}{
		{name: "review done", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusDone}, want: true},
		{name: "range done", job: ReviewJob{JobType: JobTypeRange, Status: JobStatusDone}, want: true},
		{name: "dirty done", job: ReviewJob{JobType: JobTypeDirty, Status: JobStatusDone}, want: true},
		{name: "compact applied", job: ReviewJob{JobType: JobTypeCompact, Status: JobStatusApplied}, want: true},
		{name: "synthesis rebased", job: ReviewJob{JobType: JobTypeSynthesis, Status: JobStatusRebased}, want: true},
		{name: "legacy review", job: ReviewJob{CommitID: &commitID, Status: JobStatusDone}, want: true},
		{name: "task", job: ReviewJob{JobType: JobTypeTask, Status: JobStatusDone}, want: false},
		{name: "insights", job: ReviewJob{JobType: JobTypeInsights, Status: JobStatusDone}, want: false},
		{name: "fix", job: ReviewJob{JobType: JobTypeFix, Status: JobStatusDone}, want: false},
		{name: "classify", job: ReviewJob{JobType: JobTypeClassify, Status: JobStatusDone}, want: false},
		{name: "queued review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusQueued}, want: false},
		{name: "running review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusRunning}, want: false},
		{name: "failed review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusFailed}, want: false},
		{name: "canceled review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusCanceled}, want: false},
		{name: "applied review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusApplied}, want: true},
		{name: "rebased review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusRebased}, want: true},
		{name: "skipped review", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusSkipped}, want: false},
		{name: "review error", job: ReviewJob{JobType: JobTypeReview, Status: JobStatusDone, Error: "error"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.job.HasFindingCountsOutput())
		})
	}
}

func TestListJobsFindingCounts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/finding-counts")
	commit := createCommit(t, db, repo.ID, "finding-counts-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	require.NotNil(t, claimJob(t, db, "finding-counts-worker"))
	require.NoError(t, completeReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))
	structured := `{"schema_version":2,"summary":"review","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":"f","location":null},{"severity":"medium","problem":"p","fix":"f","location":null}]}`
	_, err := db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ? WHERE job_id = ?", structured, job.ID)
	require.NoError(t, err)
	require.NoError(t, setJobContent(t.Context(), db, job.ID, jobContentDiff, "large legacy diff payload"))

	defaultJobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, defaultJobs, 1)
	assert.Nil(t, defaultJobs[0].FindingCounts)
	assert.Nil(t, defaultJobs[0].DiffContent)

	jobs, err := db.ListJobs("", "", 0, 0, WithFindingCounts())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, &FindingCounts{High: 1, Medium: 1}, jobs[0].FindingCounts)
	assert.Nil(t, jobs[0].DiffContent)

	defaultReview, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Nil(t, defaultReview.Job.DiffContent)
	countedReview, err := db.GetReviewByJobIDWithFindingCounts(job.ID)
	require.NoError(t, err)
	assert.Nil(t, countedReview.Job.DiffContent)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = NULL, output = ? WHERE job_id = ?", "- High — old finding", job.ID)
	require.NoError(t, err)
	jobs, err = db.ListJobs("", "", 0, 0, WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ?, output = ? WHERE job_id = ?", "", "- High — empty structured output", job.ID)
	require.NoError(t, err)
	jobs, err = db.ListJobs("", "", 0, 0, WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = ? WHERE job_id = ?", "{", job.ID)
	require.NoError(t, err)
	jobs, err = db.ListJobs("", "", 0, 0, WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)

	var structuredOutput sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT structured_output FROM reviews WHERE job_id = ?", job.ID).Scan(&structuredOutput))
	assert.True(t, structuredOutput.Valid)

	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET job_type = '', commit_id = NULL, git_ref = '' WHERE id = ?", job.ID)
	require.NoError(t, err)
	require.NoError(t, setJobContent(t.Context(), db, job.ID, jobContentDiff, "diff --git a/file.go b/file.go"))
	_, err = db.ExecContext(t.Context(), "UPDATE reviews SET structured_output = NULL, output = ?, verdict_bool = NULL WHERE job_id = ?", "- Medium — legacy diff-only finding", job.ID)
	require.NoError(t, err)
	jobs, err = db.ListJobs("", "", 0, 0, WithFindingCounts())
	require.NoError(t, err)
	assert.Nil(t, jobs[0].FindingCounts)
	require.NotNil(t, jobs[0].DiffContent)
	assert.Equal(t, "diff --git a/file.go b/file.go", *jobs[0].DiffContent)
	_, err = db.GetReviewByJobIDWithFindingCounts(job.ID)
	require.ErrorContains(t, err, "requires JSON migration")
}

func TestListJobsFindingCountsOmitsTypedDiffContent(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/finding-counts-typed-diff")
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		GitRef:      "dirty",
		Agent:       "codex",
		DiffContent: "large typed diff payload",
		JobType:     JobTypeDirty,
	})
	require.NoError(t, err)

	jobs, err := db.ListJobs("", "", 0, 0, WithoutPrompt(), WithFindingCounts())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, job.ID, jobs[0].ID)
	assert.Nil(t, jobs[0].DiffContent)
}

func TestIncompletePanel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, verdict string
		counts              *FindingCounts
		want                bool
	}{
		{"empty", JobTypeSynthesis, "F", &FindingCounts{}, true},
		{"low finding", JobTypeSynthesis, "F", &FindingCounts{Low: 1}, false},
		{"unknown", JobTypeSynthesis, "F", nil, false},
		{"pass", JobTypeSynthesis, "P", &FindingCounts{}, false},
		{"standalone", JobTypeReview, "F", &FindingCounts{}, false},
	} {
		job := ReviewJob{JobType: tc.kind, Verdict: &tc.verdict, FindingCounts: tc.counts}
		assert.Equal(t, tc.want, job.IncompletePanel(), tc.name)
	}
}
