package workerpool

import (
	"context"
	"errors"
	"log"

	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// failPromptTooLarge ends an attempt whose agent could not read its whole
// prompt; retrying the same prompt cannot help. A CI panel member, or a
// supplied panel member whose prompt roborev built, is replaced by two members
// that each review part of its diff, split by file from splitSource, so the
// whole change is still reviewed and the panel's synthesis combines the parts.
// A review that cannot be split fails over to a different backup agent or fails
// with errorMsg, which carries the too-large code the CI poller reports.
func (wp *WorkerPool) failPromptTooLarge(
	ctx context.Context, workerID string, job *storage.ReviewJob,
	agentName, errorMsg, splitSource string,
) {
	parts, splittable := prompt.SplitDiffPrompt(splitSource)
	splittable = splittable && job.PanelRole == storage.PanelRoleMember &&
		(ciPollerJob(job) || hasBuiltPanelPrompt(job))
	wp.runAttemptTransition(workerID, job, func() {
		if splittable {
			// The split records the attempt's outcome, which must land even
			// when the attempt's context is done.
			split, jobs, err := cistore.SplitPanelMemberJob(
				context.WithoutCancel(ctx), wp.db, job, workerID, parts[:], reviewplan.SplitReviewReason,
			)
			if err != nil && !errors.Is(err, cistore.ErrPanelRunCanceled) {
				log.Printf("[%s] Job %d: split review: %v", workerID, job.ID, err)
			}
			if split {
				log.Printf("[%s] Job %d %s split into jobs %d and %d: %s",
					workerID, job.ID, job.RepoName, jobs[0].ID, jobs[1].ID, errorMsg)
				wp.InvalidateBudgetSpend()
				wp.Broadcaster.Broadcast(events.EventForJob("review.completed", job, job.ID))
				wp.Wake()
				return
			}
			if err == nil {
				return // another transition already ended the attempt
			}
		}
		wp.FailoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
	})
}

// hasBuiltPanelPrompt reports whether roborev built a supplied member's prompt.
// A caller's own prompt may use diff blocks for anything, so it is never split.
func hasBuiltPanelPrompt(job *storage.ReviewJob) bool {
	if !events.HasSuppliedReviewSettings(job) {
		return false
	}
	snapshot, err := ReadSuppliedReviewSnapshot(job)
	return err == nil && snapshot.BuiltPrompt
}
