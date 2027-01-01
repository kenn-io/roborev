package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPulledWritesWaitForWriter(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"job", "review"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createPendingJob("pull-contention")
			storagetest.SetStatus(t, h.db, job.ID, storage.JobStatusDone)
			require.NoError(t, MarkJobSynced(h.db, job.ID))
			now := time.Now().UTC()
			enqueuedAt := storedJobEnqueuedAt(t, h.db, job.ID)
			owner := storedJobSourceMachineID(t, h.db, job.ID)
			pull := func() error {
				return UpsertPulledJob(h.db, PulledJob{
					UUID: *job.UUID, GitRef: "updated-ref", Agent: "test",
					JobType: storage.JobTypeReview, Status: string(storage.JobStatusDone),
					EnqueuedAt: enqueuedAt, SourceMachineID: owner, UpdatedAt: now,
				}, h.repo.ID, nil)
			}
			if kind == "review" {
				pull = func() error {
					return UpsertPulledReview(h.db, PulledReview{
						UUID: storagetest.TestUUID("contended-review"), JobUUID: *job.UUID, Agent: "test",
						JobEnqueuedAt: enqueuedAt, JobSourceMachineID: owner,
						StructuredOutput:   testutil.ReviewFixtureJSON("pulled finding"),
						UpdatedByMachineID: storagetest.TestUUID("peer"), CreatedAt: now, UpdatedAt: now,
					})
				}
			}

			writer, err := h.db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = writer.Rollback() }()
			_, err = writer.ExecContext(t.Context(), `INSERT INTO sync_state (key, value) VALUES ('writer-lock', 'held')`)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- pull() }()
			// Wall-clock wait: hold a real SQLite writer while the pull starts.
			var pullErr error
			finished := false
			select {
			case pullErr = <-done:
				finished = true
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: holds a real SQLite writer while the pull waits for its lock
			}
			require.NoError(t, writer.Commit())
			if !finished {
				pullErr = <-done
			}
			require.NoError(t, pullErr)
			if kind == "job" {
				stored, err := h.db.GetJobByID(job.ID)
				require.NoError(t, err)
				assert.Equal(t, "updated-ref", stored.GitRef)
			} else {
				stored, err := h.db.GetReviewByJobID(job.ID)
				require.NoError(t, err)
				assert.Equal(t, storagetest.TestUUID("contended-review"), *stored.UUID)
			}
		})
	}
}
