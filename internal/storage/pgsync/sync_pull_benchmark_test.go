package pgsync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func BenchmarkPulledRows(b *testing.B) {
	template, err := getTemplatePath()
	require.NoError(b, err)
	data, err := os.ReadFile(template)
	require.NoError(b, err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	jobs := make([]PulledJob, 1000)
	reviews := make([]PulledReview, len(jobs))
	responses := make([]PulledResponse, len(jobs))
	owner := uuid.New()
	for i := range jobs {
		jobs[i] = PulledJob{
			UUID: uuid.New(), RepoIdentity: "https://example.com/repo.git",
			CommitSHA: fmt.Sprintf("%040x", i), CommitTimestamp: now,
			GitRef: "main", Agent: "test", JobType: storage.JobTypeReview, Status: "done",
			EnqueuedAt: now, UpdatedAt: now, SourceMachineID: owner,
		}
		reviews[i] = PulledReview{
			UUID: uuid.New(), JobUUID: jobs[i].UUID, Agent: "test",
			JobEnqueuedAt: now, JobSourceMachineID: owner,
			StructuredOutput: testutil.ReviewFixtureJSON("pulled finding"),
			CreatedAt:        now, UpdatedAt: now, UpdatedByMachineID: owner,
		}
		responses[i] = PulledResponse{
			UUID: uuid.New(), JobUUID: jobs[i].UUID, Responder: "user", Response: "fixed",
			CreatedAt: now, SourceMachineID: owner,
		}
	}
	dir := b.TempDir()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		path := filepath.Join(dir, fmt.Sprintf("%d.db", n))
		require.NoError(b, os.WriteFile(path, data, 0o600))
		db, err := storage.Open(path)
		require.NoError(b, err)
		worker := NewSyncWorker(db, testSyncConfig())
		session, err := newPullSession(b.Context(), db)
		require.NoError(b, err)
		b.StartTimer()
		for _, j := range jobs {
			_, err := worker.pullJob(b.Context(), session, j)
			require.NoError(b, err)
		}
		require.NoError(b, session.commit(b.Context()))
		for _, r := range reviews {
			_, err := worker.pullReview(b.Context(), session, r)
			require.NoError(b, err)
		}
		require.NoError(b, session.commit(b.Context()))
		for _, r := range responses {
			_, err := worker.pullResponse(b.Context(), session, r)
			require.NoError(b, err)
		}
		require.NoError(b, session.commit(b.Context()))
		b.StopTimer()
		session.close()
		require.NoError(b, db.Close())
		require.NoError(b, os.Remove(path))
		b.StartTimer()
	}
}
