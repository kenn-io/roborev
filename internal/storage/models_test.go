package storage_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

// Explicit job types decide each predicate; jobs without one (old sync
// data) fall back to heuristics on the commit, diff, and git ref.
func TestJobKindPredicates(t *testing.T) {
	t.Parallel()
	commit := new(int64(1))
	diff := new("diff")
	tests := []struct {
		name                string
		job                 storage.ReviewJob
		task, dirty, review bool
	}{
		{name: "explicit: single commit review", job: storage.ReviewJob{JobType: storage.JobTypeReview, CommitID: commit, GitRef: "abc123"}, review: true},
		{name: "explicit: review without commit", job: storage.ReviewJob{JobType: storage.JobTypeReview, GitRef: "abc123"}, review: true},
		{name: "explicit: dirty", job: storage.ReviewJob{JobType: storage.JobTypeDirty, GitRef: "dirty"}, dirty: true, review: true},
		{name: "explicit: dirty with diff content", job: storage.ReviewJob{JobType: storage.JobTypeDirty, GitRef: "dirty", DiffContent: diff}, dirty: true, review: true},
		{name: "explicit: range", job: storage.ReviewJob{JobType: storage.JobTypeRange, GitRef: "abc123..def456"}, review: true},
		{name: "explicit: task with label", job: storage.ReviewJob{JobType: storage.JobTypeTask, GitRef: "run:lint"}, task: true},
		{name: "explicit: task analyze", job: storage.ReviewJob{JobType: storage.JobTypeTask, GitRef: "analyze"}, task: true},
		{name: "explicit: task run", job: storage.ReviewJob{JobType: storage.JobTypeTask, GitRef: "run"}, task: true},
		{name: "explicit: insights", job: storage.ReviewJob{JobType: storage.JobTypeInsights, GitRef: "insights"}, task: true},
		{name: "explicit: compact", job: storage.ReviewJob{JobType: storage.JobTypeCompact, GitRef: "compact"}},
		{name: "explicit: fix", job: storage.ReviewJob{JobType: storage.JobTypeFix, GitRef: "abc123"}},
		{name: "inferred: single commit review", job: storage.ReviewJob{CommitID: commit, GitRef: "abc123"}, review: true},
		{name: "inferred: dirty ref", job: storage.ReviewJob{GitRef: "dirty"}, dirty: true, review: true},
		{name: "inferred: dirty with diff content", job: storage.ReviewJob{GitRef: "dirty", DiffContent: diff}, dirty: true, review: true},
		{name: "inferred: diff content on other ref", job: storage.ReviewJob{GitRef: "some-ref", DiffContent: diff}, dirty: true, review: true},
		{name: "inferred: range", job: storage.ReviewJob{GitRef: "abc123..def456"}, review: true},
		{name: "inferred: triple-dot range", job: storage.ReviewJob{GitRef: "main...feature"}, review: true},
		{name: "inferred: task with label", job: storage.ReviewJob{GitRef: "run:lint"}, task: true},
		{name: "inferred: task analyze", job: storage.ReviewJob{GitRef: "analyze"}, task: true},
		{name: "inferred: task run", job: storage.ReviewJob{GitRef: "run"}, task: true},
		{name: "inferred: empty git ref", job: storage.ReviewJob{GitRef: ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.task, tt.job.IsTaskJob(), "IsTaskJob")
			assert.Equal(t, tt.dirty, tt.job.IsDirtyJob(), "IsDirtyJob")
			assert.Equal(t, tt.review, tt.job.IsReviewJob(), "IsReviewJob")
		})
	}
}

func TestUsesStoredPrompt(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	tests := []struct {
		name string
		job  storage.ReviewJob
		want bool
	}{
		{name: "task", job: storage.ReviewJob{JobType: storage.JobTypeTask}, want: true},
		{name: "insights", job: storage.ReviewJob{JobType: storage.JobTypeInsights}, want: true},
		{name: "compact", job: storage.ReviewJob{JobType: storage.JobTypeCompact}, want: true},
		{name: "review", job: storage.ReviewJob{JobType: storage.JobTypeReview}, want: false},
		{name: "range", job: storage.ReviewJob{JobType: storage.JobTypeRange}, want: false},
		{name: "dirty", job: storage.ReviewJob{JobType: storage.JobTypeDirty}, want: false},
		{name: "empty", job: storage.ReviewJob{JobType: ""}, want: false},
		{name: "security", job: storage.ReviewJob{JobType: "security"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(tt.want, tt.job.UsesStoredPrompt())
		})
	}
}

func TestLegacyCommentLookupTarget(t *testing.T) {
	t.Parallel()
	commitID := int64(42)
	diff := "diff"

	tests := []struct {
		name         string
		job          storage.ReviewJob
		wantCommitID int64
		wantFallback string
	}{
		{
			name:         "single commit uses commit id",
			job:          storage.ReviewJob{JobType: storage.JobTypeReview, CommitID: &commitID, GitRef: "abc1234"},
			wantCommitID: commitID,
		},
		{
			name:         "legacy commit job uses commit id",
			job:          storage.ReviewJob{CommitID: &commitID, GitRef: "abc1234"},
			wantCommitID: commitID,
		},
		{
			name:         "sha fallback when no commit id",
			job:          storage.ReviewJob{JobType: storage.JobTypeReview, GitRef: "abc1234"},
			wantFallback: "abc1234",
		},
		{
			name:         "panel on a commit",
			job:          storage.ReviewJob{JobType: storage.JobTypeSynthesis, CommitID: &commitID, GitRef: "abc1234"},
			wantCommitID: commitID,
		},
		{
			name:         "panel with only a SHA",
			job:          storage.ReviewJob{JobType: storage.JobTypeSynthesis, GitRef: "abc1234"},
			wantFallback: "abc1234",
		},
		{
			name: "range panel",
			job:  storage.ReviewJob{JobType: storage.JobTypeSynthesis, CommitID: &commitID, GitRef: "abc1234..def5678"},
		},
		{
			name: "dirty panel",
			job:  storage.ReviewJob{JobType: storage.JobTypeSynthesis, CommitID: &commitID, GitRef: "dirty"},
		},
		{
			name: "dirty skips commit id",
			job:  storage.ReviewJob{JobType: storage.JobTypeDirty, CommitID: &commitID, GitRef: "dirty"},
		},
		{
			name: "dirty inferred by diff skips commit id",
			job:  storage.ReviewJob{CommitID: &commitID, GitRef: "abc1234", DiffContent: &diff},
		},
		{
			name: "range skips commit id",
			job:  storage.ReviewJob{JobType: storage.JobTypeRange, CommitID: &commitID, GitRef: "abc1234..def5678"},
		},
		{
			name: "task skips commit id",
			job:  storage.ReviewJob{JobType: storage.JobTypeTask, CommitID: &commitID, GitRef: "run"},
		},
		{
			name: "fix skips commit id",
			job:  storage.ReviewJob{JobType: storage.JobTypeFix, CommitID: &commitID, GitRef: "abc1234"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCommitID, gotFallback := tt.job.LegacyCommentLookupTarget()
			assert.Equal(t, tt.wantCommitID, gotCommitID)
			assert.Equal(t, tt.wantFallback, gotFallback)
		})
	}
}

func TestIsCIReview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		job  storage.ReviewJob
		want bool
	}{
		{"source ci with base branch", storage.ReviewJob{Source: storage.JobSourceCI, CIBaseBranch: "main"}, true},
		{"source ci without base branch", storage.ReviewJob{Source: storage.JobSourceCI}, true},
		{"base branch without source", storage.ReviewJob{CIBaseBranch: "main"}, true},
		{"local job", storage.ReviewJob{Branch: "feature"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.job.IsCIReview())
		})
	}
}

func TestIsReadableReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		job  storage.ReviewJob
		want bool
	}{
		{name: "review", job: storage.ReviewJob{JobType: storage.JobTypeReview}, want: true},
		{name: "compact", job: storage.ReviewJob{JobType: storage.JobTypeCompact}, want: true},
		{name: "synthesis", job: storage.ReviewJob{JobType: storage.JobTypeSynthesis}, want: true},
		{name: "legacy commit", job: storage.ReviewJob{CommitID: new(int64(1))}, want: true},
		{name: "fix", job: storage.ReviewJob{JobType: storage.JobTypeFix}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.job.IsReadableReview())
		})
	}
}
