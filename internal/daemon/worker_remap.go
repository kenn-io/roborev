package daemon

import (
	"log"
	"slices"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// pendingRemap is a rebased commit whose review was running, so the review
// moves to the new commit when it finishes. It lives only in memory: after a
// restart the interrupted review runs again on the old commit.
type pendingRemap struct {
	repoID    int64
	oldSHA    string
	target    RemapMapping
	timestamp time.Time
}

// remapReviews moves the finished and queued reviews of m.OldSHA to m.NewSHA
// and remembers m for the running ones. It returns how many it moved.
func (wp *WorkerPool) remapReviews(repoID int64, m RemapMapping, timestamp time.Time) (int, error) {
	// Remember m before reading job states, so a review that finishes in
	// between is moved either here or by its worker.
	wp.runningJobsMu.Lock()
	for i := range wp.pendingRemaps {
		// A second rebase during the same review.
		if p := &wp.pendingRemaps[i]; p.repoID == repoID && p.target.NewSHA == m.OldSHA {
			p.target, p.timestamp = m, timestamp
		}
	}
	pending := pendingRemap{repoID: repoID, oldSHA: m.OldSHA, target: m, timestamp: timestamp}
	wp.pendingRemaps = append(wp.pendingRemaps, pending)
	wp.runningJobsMu.Unlock()

	n, running, err := wp.db.RemapJob(repoID, m.OldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, timestamp)
	if err != nil || running == 0 {
		wp.dropPendingRemap(pending)
	}
	return n, err
}

func (wp *WorkerPool) dropPendingRemap(pending pendingRemap) {
	wp.runningJobsMu.Lock()
	defer wp.runningJobsMu.Unlock()
	if i := slices.Index(wp.pendingRemaps, pending); i >= 0 {
		wp.pendingRemaps = slices.Delete(wp.pendingRemaps, i, i+1)
	}
}

// applyPendingRemaps moves the review of an ended attempt to the commit that
// replaced job's commit while the attempt ran.
func (wp *WorkerPool) applyPendingRemaps(job *storage.ReviewJob) {
	wp.runningJobsMu.Lock()
	var matches []pendingRemap
	for _, p := range wp.pendingRemaps {
		if p.repoID == job.RepoID && p.oldSHA == job.GitRef {
			matches = append(matches, p)
		}
	}
	wp.runningJobsMu.Unlock()

	for _, p := range matches {
		m := p.target
		n, running, err := wp.db.RemapJob(p.repoID, p.oldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, p.timestamp)
		if err != nil {
			log.Printf("Move review of job %d to rebased commit %s: %v", job.ID, m.NewSHA, err)
		}
		// Other panel members can still be reviewing the same commit.
		if running == 0 {
			wp.dropPendingRemap(p)
		}
		if n > 0 {
			wp.broadcaster.Broadcast(Event{Type: "review.remapped", TS: time.Now(), Repo: job.RepoPath})
		}
	}
}
