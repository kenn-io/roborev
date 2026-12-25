package review

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
)

func TestFilterFixCandidatesRequiresFailedActionableReviews(t *testing.T) {
	failed := "F"
	failedSpaced := " f "
	passed := "P"
	empty := ""
	commitID := int64(42)

	jobs := []storage.ReviewJob{
		{ID: 10, JobType: storage.JobTypeReview, Verdict: &failed},
		{ID: 11, JobType: storage.JobTypeRange, Verdict: &failed},
		{ID: 12, JobType: storage.JobTypeDirty, Verdict: &failed},
		{ID: 13, JobType: storage.JobTypeCompact, Verdict: &failed},
		{ID: 14, JobType: storage.JobTypeSynthesis, Verdict: &failed},
		{ID: 15, JobType: "", CommitID: &commitID, Verdict: &failedSpaced},
		{ID: 16, JobType: storage.JobTypeTask, GitRef: "refactor", OutputPrefix: analyze.BuildOutputPrefix("refactor", []string{"main.go"})},
		{ID: 20, JobType: storage.JobTypeReview, Verdict: &passed},
		{ID: 21, JobType: storage.JobTypeReview, Verdict: nil},
		{ID: 22, JobType: storage.JobTypeReview, Verdict: &empty},
		{ID: 23, JobType: storage.JobTypeFix, Verdict: &failed},
		{ID: 24, JobType: storage.JobTypeTask, GitRef: "run:lint", Verdict: &failed},
		{ID: 25, JobType: storage.JobTypeInsights, Verdict: &failed},
		{ID: 26, JobType: storage.JobTypeClassify, Verdict: &failed},
		{ID: 27, JobType: storage.JobTypeTask, GitRef: "refactor"},
		{ID: 28, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCI, Verdict: &failed},
		{ID: 29, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCIBranch, Verdict: &failed},
	}

	filtered := FilterFixCandidates(jobs)
	gotIDs := make([]int64, 0, len(filtered))
	for _, job := range filtered {
		gotIDs = append(gotIDs, job.ID)
	}

	assert.Equal(t, []int64{10, 11, 12, 13, 14, 15, 16, 29}, gotIDs)
}

func TestGoalReviewIsNotCodeFixCandidate(t *testing.T) {
	failed := "F"
	assert.False(t, IsFixCandidate(storage.ReviewJob{JobType: storage.JobTypeGoalReview, Verdict: &failed}))
}
