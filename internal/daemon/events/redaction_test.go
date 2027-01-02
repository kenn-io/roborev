package events

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
)

func TestEventSinksRedactURLCredentials(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	errLogPath := filepath.Join(dir, "errors.log")
	errLog, err := NewErrorLog(errLogPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = errLog.Close() })

	errLog.LogError("worker", "failed: sonnet@https://user:errlogpw@proxy.example.com/v1", 42)
	recentErrs := errLog.Recent()
	require.Len(t, recentErrs, 1)
	assert.NotContains(t, recentErrs[0].Message, "errlogpw")
	assert.Contains(t, recentErrs[0].Message, "https://REDACTED@proxy.example.com/v1")

	errLogBytes, err := os.ReadFile(errLogPath)
	require.NoError(t, err)
	assert.NotContains(t, string(errLogBytes), "errlogpw")

	actLogPath := filepath.Join(dir, "activity.log")
	actLog, err := NewActivityLog(actLogPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = actLog.Close() })

	actLog.Log("job.failed", "worker", "failed https://user:actmsgpw@proxy.example.com", map[string]string{
		"error": "model sonnet@https://user:actdetpw@proxy.example.com is not available",
	})
	recentAct := actLog.Recent()
	require.Len(t, recentAct, 1)
	assert.NotContains(t, recentAct[0].Message, "actmsgpw")
	assert.NotContains(t, recentAct[0].Details["error"], "actdetpw")
	assert.Contains(t, recentAct[0].Details["error"], "https://REDACTED@proxy.example.com")

	actLogBytes, err := os.ReadFile(actLogPath)
	require.NoError(t, err)
	assert.NotContains(t, string(actLogBytes), "actmsgpw")
	assert.NotContains(t, string(actLogBytes), "actdetpw")

	broadcaster := NewBroadcaster()
	subID, ch := broadcaster.Subscribe("")
	t.Cleanup(func() { broadcaster.Unsubscribe(subID) })

	broadcaster.Broadcast(daemonapi.Event{
		Type:  "review.failed",
		JobID: 42,
		Error: "agent: model sonnet@https://user:bcastpw@proxy.example.com is not available",
	})
	got := <-ch
	assert.NotContains(t, got.Error, "bcastpw")
	assert.Contains(t, got.Error, "https://REDACTED@proxy.example.com")
}
