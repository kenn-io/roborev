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
	// ListJobsForCommits lists, in any status and in one read, the jobs that
	// review one of shas and every range-shaped job of the repository and
	// branch. Callers narrow the ranges to the commits they care about.
	ListJobsForCommits(
		ctx context.Context, repoRoot, branch string, shas []string,
	) ([]storage.ReviewJob, bool)
}
