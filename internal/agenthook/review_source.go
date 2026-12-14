package agenthook

import (
	"context"

	"go.kenn.io/roborev/internal/storage"
)

// ReviewSource supplies the tracked repository and review metadata needed by
// the Agent Hook state machine.
type ReviewSource interface {
	ResolveTrackedRepo(
		ctx context.Context, path, branch string,
	) (TrackedRepoResolution, bool)
	ListOpenFailedReviewJobs(
		ctx context.Context, repoRoot, branch string,
	) ([]storage.ReviewJob, bool)
	// ListJobsForCommits lists active jobs and previously observed jobs for
	// the commits or range refs on the branch.
	ListJobsForCommits(
		ctx context.Context, repoRoot, branch string, shas []string, observed []int64,
	) ([]storage.ReviewJob, bool)
}
