package daemon

import (
	"context"
	"errors"
	"log"

	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

// splitReviewReason is the skip reason of a CI panel member replaced by
// reviews of parts of its diff.
const splitReviewReason = "split into smaller reviews: the agent could not read the whole change"

// failPromptTooLarge ends an attempt whose agent could not read its whole
// prompt; retrying the same prompt cannot help. A CI panel member is replaced
// by two members that each review part of its diff, split by file from
// splitSource, so the whole change is still reviewed and the panel's synthesis
// combines the parts. A review that cannot be split fails over to a different
// backup agent or fails with errorMsg, which carries the too-large code the CI
// poller reports.
func (wp *WorkerPool) failPromptTooLarge(
	ctx context.Context, workerID string, job *storage.ReviewJob,
	agentName, errorMsg, splitSource string,
) {
	parts, splittable := prompt.SplitDiffPrompt(splitSource)
	splittable = splittable && ciPollerJob(job) && job.PanelRole == storage.PanelRoleMember
	wp.runAttemptTransition(workerID, job, func() {
		if splittable {
			// The split records the attempt's outcome, which must land even
			// when the attempt's context is done.
			split, jobs, err := wp.db.SplitPanelMemberJob(
				context.WithoutCancel(ctx), job, workerID, parts[:], splitReviewReason,
			)
			if err != nil && !errors.Is(err, storage.ErrPanelRunCanceled) {
				log.Printf("[%s] Job %d: split review: %v", workerID, job.ID, err)
			}
			if split {
				log.Printf("[%s] Job %d %s split into jobs %d and %d: %s",
					workerID, job.ID, job.RepoName, jobs[0].ID, jobs[1].ID, errorMsg)
				wp.invalidateBudgetSpend()
				wp.broadcaster.Broadcast(events.EventForJob("review.completed", job, job.ID))
				wp.wake()
				return
			}
			if err == nil {
				return // another transition already ended the attempt
			}
		}
		wp.failoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
	})
}

// isSplitMember reports whether a panel member was replaced by reviews of
// parts of its diff.
func isSplitMember(status, skipReason string) bool {
	return status == string(storage.JobStatusSkipped) && skipReason == splitReviewReason
}

// configuredPanelMembers returns one member per configured panel slot. The
// parts that replaced a split member share its slot and come after it, so they
// are dropped and the split member stands for the whole slot again.
func configuredPanelMembers(members []storage.ReviewJob) []storage.ReviewJob {
	type slot struct {
		name  string
		index int
	}
	split := make(map[slot]int64)
	for _, m := range members {
		if isSplitMember(string(m.Status), m.SkipReason) {
			key := slot{m.PanelMemberName, m.PanelMemberIndex}
			if first, ok := split[key]; !ok || m.ID < first {
				split[key] = m.ID
			}
		}
	}
	if len(split) == 0 {
		return members
	}
	kept := make([]storage.ReviewJob, 0, len(members))
	for _, m := range members {
		if first, ok := split[slot{m.PanelMemberName, m.PanelMemberIndex}]; ok && m.ID > first {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}
