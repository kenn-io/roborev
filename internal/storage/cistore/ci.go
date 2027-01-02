package cistore

import (
	"database/sql"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// RecordCIReview records that a PR was reviewed at a given HEAD SHA
func RecordCIReview(db *storage.DB, githubRepo string, prNumber int, headSHA string, jobID int64) error {
	_, err := db.Exec(`INSERT INTO ci_pr_reviews (github_repo, pr_number, head_sha, job_id) VALUES (?, ?, ?, ?)`,
		githubRepo, prNumber, headSHA, jobID)
	return err
}

// CancelJobWithError cancels a queued or running job and sets an error
// message explaining why it was canceled. Returns sql.ErrNoRows if the
// job is already terminal.
func CancelJobWithError(db *storage.DB, jobID int64, errMsg string) error {
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET status = 'canceled', error = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND status IN ('queued', 'running')
	`, config.RedactURLCredentials(errMsg), storage.PreciseTimestampAt(finished), now, jobID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}
