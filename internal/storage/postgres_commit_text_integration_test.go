//go:build postgres

package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegration_SyncCommitWithInvalidUTF8(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	for _, batch := range []bool{true, false} {
		name := "alone"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			env := newIntegrationEnv(t)
			a := env.setupNode("source", "test-repo", "1h")
			b := env.setupNode("peer", "test-repo", "1h")
			if batch {
				createCompletedReview(t, a.DB, a.Repo.ID, "valid-sha", "Author", "Subject", "prompt", "review")
			}
			author, subject := "Ren\xe9\x00", "caf\xe9\x00 fix"
			job, _ := createCompletedReview(t, a.DB, a.Repo.ID, "latin1-sha", author, subject, "prompt", "review")
			_, err := a.DB.AddCommentToJob(job.ID, "reviewer", "comment")
			require.NoError(t, err)
			_, err = a.Worker.SyncNow()
			require.NoError(t, err)
			_, err = b.Worker.SyncNow()
			require.NoError(t, err)
			var peerID int64
			require.NoError(t, b.DB.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, job.UUID).Scan(&peerID))
			_, err = b.DB.GetReviewByJobID(peerID)
			require.NoError(t, err)
			comments, err := b.DB.GetCommentsForJob(peerID)
			require.NoError(t, err)
			require.Len(t, comments, 1)
			assert.Equal(t, "comment", comments[0].Response)
			if batch {
				var count int
				require.NoError(t, b.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM review_jobs`).Scan(&count))
				assert.Equal(t, 2, count)
			}
			var peerAuthor, peerSubject, localAuthor, localSubject string
			query := `SELECT c.author, c.subject FROM review_jobs j JOIN commits c ON c.id = j.commit_id WHERE j.id = ?`
			require.NoError(t, b.DB.QueryRowContext(t.Context(), query, peerID).Scan(&peerAuthor, &peerSubject))
			assert.Equal(t, "Ren��", peerAuthor)
			assert.Equal(t, "caf�� fix", peerSubject)
			require.NoError(t, a.DB.QueryRowContext(t.Context(), query, job.ID).Scan(&localAuthor, &localSubject))
			assert.Equal(t, []byte(author), []byte(localAuthor))
			assert.Equal(t, []byte(subject), []byte(localSubject))
			machineID, err := a.DB.GetMachineID()
			require.NoError(t, err)
			pending, err := a.DB.GetJobsToSync(machineID, 10)
			require.NoError(t, err)
			assert.Empty(t, pending)
		})
	}
}
