package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
)

// LatestCompletedGoalReview returns the most recently enqueued completed review
// of a checkout. Candidate-gate and goal-evidence jobs do not establish the
// automatic watcher baseline for a checkout.
func (db *DB) LatestCompletedGoalReview(checkout string) (*ReviewJob, error) {
	normalized, err := normalizeRepoPath(checkout)
	if err != nil {
		return nil, err
	}
	var id int64
	err = db.QueryRow(`
		SELECT j.id FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		WHERE j.job_type = ? AND j.status = 'done'
		  AND COALESCE(j.source, '') NOT IN ('goal_gate', 'goal_evidence')
		  AND COALESCE(NULLIF(j.worktree_path, ''), r.root_path) IN (?, ?)
		ORDER BY `+sqliteNormalizedTimestampExpr("j.enqueued_at")+` DESC, j.id DESC
		LIMIT 1`, JobTypeGoalReview, normalized, filepath.FromSlash(normalized)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return db.GetJobByID(id)
}
