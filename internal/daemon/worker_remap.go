package daemon

import (
	"log"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// pendingRemap says where to move a review whose commit was rebased while it
// ran. It lives only in memory: after a restart the interrupted review runs
// again on the old commit.
type pendingRemap struct {
	repoID    int64
	oldSHA    string
	target    RemapMapping
	timestamp time.Time
}

// remapReviews moves the finished and queued reviews of m.OldSHA to m.NewSHA
// and remembers m for the running ones. It returns how many it moved.
func (wp *WorkerPool) remapReviews(repoID int64, m RemapMapping, timestamp time.Time) (int, error) {
	wp.remapMu.Lock()
	defer wp.remapMu.Unlock()
	for id, p := range wp.pendingRemaps {
		// A second rebase during the same review.
		if p.repoID == repoID && p.target.NewSHA == m.OldSHA {
			p.target, p.timestamp = m, timestamp
			wp.pendingRemaps[id] = p
		}
	}
	n, running, err := wp.db.RemapJob(repoID, m.OldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, timestamp)
	if err != nil {
		return 0, err
	}
	for _, id := range running {
		// Another branch with the same commit can be rebased too. The first
		// move wins, as it does for finished reviews.
		if _, ok := wp.pendingRemaps[id]; ok {
			continue
		}
		wp.pendingRemaps[id] = pendingRemap{repoID: repoID, oldSHA: m.OldSHA, target: m, timestamp: timestamp}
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
	n, running, err := wp.db.RemapEndedJob(job.ID, p.repoID, p.oldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, p.timestamp)
	if err != nil {
		log.Printf("Move review of job %d to rebased commit %s: %v", job.ID, m.NewSHA, err)
	}
	// Another worker can already be retrying the job; it moves it then.
	if len(running) == 0 {
		delete(wp.pendingRemaps, job.ID)
	}
	if n > 0 {
		wp.broadcaster.Broadcast(Event{Type: "review.remapped", TS: time.Now(), Repo: job.RepoPath})
	}
}
