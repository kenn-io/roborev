package daemon

import (
	"context"
	"io"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
)

func goalReviewTestRunner(run func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error)) workerpool.GoalReviewRunner {
	return func(ctx context.Context, _ agent.Agent, _ string, snapshot goalreview.Snapshot, prepared prompt.SnapshotResult, _ io.Writer) ([]goalreview.Finding, error) {
		return run(ctx, snapshot, prepared)
	}
}
