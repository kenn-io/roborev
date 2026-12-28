package jobtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

// WriteClaudeUsageLog writes a claude-code job log holding one finished CLI
// run per session. Every run reports 100 input, 10 output, 1000 cache-read
// and 500 cache-creation tokens at $0.25, on a result event whose top-level
// usage object undercounts the way the CLI's does.
func WriteClaudeUsageLog(t *testing.T, job *storage.ReviewJob, sessionIDs ...string) {
	t.Helper()
	var lines []string
	for _, sessionID := range sessionIDs {
		lines = append(lines,
			fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q}`, sessionID),
			fmt.Sprintf(`{"type":"result","session_id":%q,"total_cost_usd":0.25,`+
				`"usage":{"input_tokens":1,"output_tokens":1},`+
				`"modelUsage":{"model-a":{"inputTokens":100,"outputTokens":10,`+
				`"cacheReadInputTokens":1000,"cacheCreationInputTokens":500,"costUSD":0.25}}}`, sessionID),
		)
	}
	logPath := joblog.JobLogPath(job.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	// Filesystem write timestamps can lag the nanosecond-precision job start.
	require.NotNil(t, job.StartedAt)
	logTime := job.StartedAt.Add(time.Second).Truncate(time.Second)
	require.NoError(t, os.Chtimes(logPath, logTime, logTime))
}

func StoredUsage(t *testing.T, db *storage.DB, jobID int64) (*storage.ReviewJob, *tokens.Usage) {
	t.Helper()
	job, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(job.TokenUsage)
	require.NotNil(t, usage, "job %d has no token usage", jobID)
	return job, usage
}
