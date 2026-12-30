package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestMovingAReviewKeepsItsCommentsSyncable(t *testing.T) {
	t.Parallel()
	for name, imported := range map[string]bool{"made here": false, "made on another computer": true} {
		t.Run(name, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("old-sha")
			if imported {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`,
					storagetest.TestUUID("other-computer"), job.ID)
				require.NoError(t, err)
			}
			require.NoError(t, MarkJobSynced(h.db, job.ID))

			moved, _, err := h.db.RemapJob(h.repo.ID, "old-sha", "new-sha", "", "author", "subject", time.Now())
			require.NoError(t, err)
			require.Equal(t, 1, moved)

			jobs, err := GetJobsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			if !imported {
				require.Len(t, jobs, 1, "the new commit must be sent")
				assert.Equal(t, "new-sha", jobs[0].GitRef)
				require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{NewJobSyncMark(jobs[0])}))
			} else {
				assert.Empty(t, jobs, "only its own computer sends it")
			}
			_, err = h.db.AddCommentToJob(job.ID, "alice", "synthetic comment")
			require.NoError(t, err)
			comments, err := GetCommentsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			assert.Len(t, comments, 1)
		})
	}
}
