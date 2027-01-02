package joblog

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemoveJobLogsInvariantConcurrentWriters exercises the concurrency
// invariant across open/write/truncate/metadata/close operations racing with
// cascade deletion: once RemoveJobLogs returns and all active writers finish
// closing, no .log, .agent, or .append file may exist on disk for any deleted
// job ID.
func TestRemoveJobLogsInvariantConcurrentWriters(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())

	const jobCount = 24
	jobIDs := make([]int64, jobCount)
	for i := range jobCount {
		jobIDs[i] = int64(9000 + i)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})

	// Launch concurrent writers/metadata creators that race with deletion:
	// some open before deletion, some during, and some after.
	for _, id := range jobIDs {
		wg.Add(2)
		go func(jobID int64) {
			defer wg.Done()
			<-start
			w := NewAgentJobLogWriter(jobID, "test")
			_, _ = w.Write([]byte("streaming agent output\n"))
			_ = RecordJobLogAgent(jobID, "test")
			_ = MarkJobLogForAppend(jobID)
			_ = w.Close()
		}(id)
		go func(jobID int64) {
			defer wg.Done()
			<-start
			_ = TruncateJobLog(jobID)
			w := NewAppendingJobLogWriter(jobID)
			_, _ = w.Write([]byte("late append output\n"))
			_ = w.Close()
		}(id)
	}

	// Delete concurrently with the writers.
	var deleteErr error
	wg.Go(func() {
		<-start
		deleteErr = RemoveJobLogs(jobIDs)
	})

	close(start)
	wg.Wait()
	require.NoError(t, deleteErr)

	dir := JobLogDir()
	for _, id := range jobIDs {
		for _, ext := range []string{"log", "agent", "append"} {
			assert.NoFileExists(t, filepath.Join(dir, fmt.Sprintf("%d.%s", id, ext)),
				"deleted job %d must leave no .%s file behind", id, ext)
		}
	}
}
