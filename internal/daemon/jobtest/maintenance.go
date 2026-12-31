package jobtest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/storage"
)

func WriteCodexUsageLog(
	t *testing.T, job *storage.ReviewJob, threadID string, input, cached, output int64,
) {
	t.Helper()
	logPath := joblog.JobLogPath(job.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte(
		`{"type":"thread.started","thread_id":"`+threadID+`"}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":`+
			fmt.Sprintf("%d", input)+`,"cached_input_tokens":`+
			fmt.Sprintf("%d", cached)+`,"output_tokens":`+
			fmt.Sprintf("%d", output)+`}}`+"\n",
	), 0o600))
	// Filesystem write timestamps can lag the nanosecond-precision job start,
	// so give the current-attempt log an explicit, whole-second timestamp.
	require.NotNil(t, job.StartedAt)
	logTime := job.StartedAt.Add(time.Second).Truncate(time.Second)
	require.NoError(t, os.Chtimes(logPath, logTime, logTime))
}
