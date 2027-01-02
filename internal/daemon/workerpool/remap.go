package workerpool

import (
	"log"
	"maps"
	"slices"
	"time"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

// pendingRemap says where to move a review whose commit was rebased while it
// ran. It lives only in memory: after a restart the interrupted review runs
// again on the old commit.
type pendingRemap struct {
	repoID        int64
	oldSHA        string
	legacyPatchID string
	target        daemonapi.RemapMapping
	timestamp     time.Time
}

// RemapReviews moves the finished and queued reviews of m.OldSHA to m.NewSHA
// and remembers m for the running ones. It returns how many it moved.
func (wp *WorkerPool) RemapReviews(repoID int64, m daemonapi.RemapMapping, timestamp time.Time) (int, error) {
	return wp.RemapReviewsWithLegacyPatchID(repoID, m, "", timestamp)
}

// RemapReviewsWithLegacyPatchID behaves like RemapReviews while also matching
// a verified legacy --stable patch-id and upgrading stored rows to m.PatchID.
func (wp *WorkerPool) RemapReviewsWithLegacyPatchID(repoID int64, m daemonapi.RemapMapping, legacyPatchID string, timestamp time.Time) (int, error) {
	wp.remapMu.Lock()
	defer wp.remapMu.Unlock()
	for id, p := range wp.pendingRemaps {
		// A second rebase during the same review.
		if p.repoID == repoID && p.target.NewSHA == m.OldSHA {
			p.target, p.timestamp = m, timestamp
			if p.legacyPatchID == "" {
				p.legacyPatchID = legacyPatchID
			}
			wp.pendingRemaps[id] = p
		}
	}
	// Another branch with the same commit can be rebased too. The first move
	// wins, also for a review that ended but that its worker has not moved yet.
	waiting := slices.Collect(maps.Keys(wp.pendingRemaps))
	n, running, err := wp.db.RemapJobWithLegacyPatchID(repoID, m.OldSHA, m.NewSHA, m.PatchID, legacyPatchID, m.Author, m.Subject, timestamp, waiting...)
	if err != nil {
		return 0, err
	}
	for _, id := range running {
		wp.pendingRemaps[id] = pendingRemap{repoID: repoID, oldSHA: m.OldSHA, legacyPatchID: legacyPatchID, target: m, timestamp: timestamp}
	}
	return n, nil
}

// applyPendingRemap moves job, whose attempt has ended, to the commit that
// replaced its own while it ran.
func (wp *WorkerPool) applyPendingRemap(job *storage.ReviewJob) {
	wp.remapMu.Lock()
	defer wp.remapMu.Unlock()
	p, ok := wp.pendingRemaps[job.ID]
	if !ok {
		return
	}
	m := p.target
	n, running, err := wp.db.RemapEndedJobWithLegacyPatchID(job.ID, p.repoID, p.oldSHA, m.NewSHA, m.PatchID, p.legacyPatchID, m.Author, m.Subject, p.timestamp)
	if err != nil {
		log.Printf("Move review of job %d to rebased commit %s: %v", job.ID, m.NewSHA, err)
	}
	// Another worker can already be retrying the job; it moves it then.
	if len(running) == 0 {
		delete(wp.pendingRemaps, job.ID)
	}
	if n > 0 {
		wp.Broadcaster.Broadcast(daemonapi.Event{Type: "review.remapped", TS: time.Now(), Repo: job.RepoPath})
	}
}
