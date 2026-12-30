package workerpool

import (
	"log"
	"time"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

// pendingRemap says where to move a review whose commit was rebased while it
// ran. It lives only in memory: after a restart the interrupted review runs
// again on the old commit.
type pendingRemap struct {
	repoID    int64
	oldSHA    string
	target    daemonapi.RemapMapping
	timestamp time.Time
}

// RemapReviews moves the finished and queued reviews of m.OldSHA to m.NewSHA
// and remembers m for the running ones. It returns how many it moved.
func (wp *WorkerPool) RemapReviews(repoID int64, m daemonapi.RemapMapping, timestamp time.Time) (int, error) {
	wp.remapMu.Lock()
	defer wp.remapMu.Unlock()
	moved := 0
	for id, p := range wp.pendingRemaps {
		if p.repoID != repoID {
			continue
		}
		if p.target.NewSHA == m.OldSHA {
			// A second rebase during the same review.
			p.target, p.timestamp = m, timestamp
			wp.pendingRemaps[id] = p
		}
		if p.oldSHA == m.OldSHA {
			// Another branch with the same commit was rebased too. The first
			// move wins, also for a review that ended but has not moved yet.
			n, err := wp.movePending(id, p)
			if err != nil {
				return moved, err
			}
			moved += n
		}
	}
	n, running, err := wp.db.RemapJob(repoID, m.OldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, timestamp)
	if err != nil {
		return moved, err
	}
	for _, id := range running {
		if _, ok := wp.pendingRemaps[id]; ok {
			continue
		}
		wp.pendingRemaps[id] = pendingRemap{repoID: repoID, oldSHA: m.OldSHA, target: m, timestamp: timestamp}
	}
	return moved + n, nil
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
	n, err := wp.movePending(job.ID, p)
	if err != nil {
		log.Printf("Move review of job %d to rebased commit %s: %v", job.ID, p.target.NewSHA, err)
		delete(wp.pendingRemaps, job.ID)
	}
	if n > 0 {
		wp.Broadcaster.Broadcast(daemonapi.Event{Type: "review.remapped", TS: time.Now(), Repo: job.RepoPath})
	}
}

// movePending moves one job if it has ended, and then forgets the move. A job
// that runs, or that another worker already retries, moves later. The caller
// holds remapMu.
func (wp *WorkerPool) movePending(jobID int64, p pendingRemap) (int, error) {
	m := p.target
	n, running, err := wp.db.RemapEndedJob(jobID, p.repoID, p.oldSHA, m.NewSHA, m.PatchID, m.Author, m.Subject, p.timestamp)
	if err != nil {
		return 0, err
	}
	if len(running) == 0 {
		delete(wp.pendingRemaps, jobID)
	}
	return n, nil
}
