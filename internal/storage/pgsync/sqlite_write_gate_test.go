package pgsync

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestUserWritesQueueBehindPullTransaction(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"enqueue", "post-commit", "close"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newSyncTestHelper(t)
				job := h.createCompletedJob("existing")
				_, err := h.db.ExecContext(t.Context(), `
					CREATE TABLE write_order (id INTEGER PRIMARY KEY, writer TEXT);
					CREATE TRIGGER job_write_order AFTER INSERT ON review_jobs BEGIN
						INSERT INTO write_order (writer) VALUES (NEW.git_ref);
					END;
					CREATE TRIGGER close_write_order AFTER UPDATE ON reviews BEGIN
						INSERT INTO write_order (writer) VALUES ('user');
					END;
				`)
				require.NoError(t, err)

				conn, err := h.db.Conn(t.Context())
				require.NoError(t, err)
				defer conn.Close()
				var gate *storage.WriteGate
				require.NoError(t, conn.Raw(func(raw any) error {
					gate = raw.(*storage.WriteGateConn).Gate
					return nil
				}))
				require.NoError(t, conn.Close())
				require.NoError(t, gate.Acquire(t.Context()))

				userDone := make(chan error, 1)
				go func() {
					userDone <- func() error {
						opts := storage.EnqueueOpts{RepoID: h.repo.ID, GitRef: "user", Agent: "test"}
						switch kind {
						case "enqueue":
							_, err := h.db.EnqueueJob(opts)
							return err
						case "post-commit":
							_, _, err := h.db.EnqueuePostCommitJob(t.Context(), opts)
							return err
						default: // close
							return h.db.MarkReviewClosedByJobID(job.ID, true)
						}
					}()
				}()
				synctest.Wait()
				var committed int
				require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT count(*) FROM write_order`).Scan(&committed))
				assert.Equal(t, 0, committed, "user write must wait for admission")
				pullDone := make(chan error, 1)
				go func() {
					pullDone <- UpsertPulledJob(h.db, PulledJob{
						UUID: storagetest.TestUUID("queued-pull"), GitRef: "pull", Agent: "test",
						JobType: storage.JobTypeReview, Status: string(storage.JobStatusDone),
						EnqueuedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
						SourceMachineID: storagetest.TestUUID("peer"),
					}, h.repo.ID, nil)
				}()
				synctest.Wait()
				gate.Queue.Release(1)
				require.NoError(t, <-userDone)
				require.NoError(t, <-pullDone)

				var order string
				require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT group_concat(writer, ',') FROM (SELECT writer FROM write_order ORDER BY id)`).Scan(&order))
				assert.Equal(t, "user,pull", order)
			})
		})
	}
}
