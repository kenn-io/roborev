//go:build linux || darwin

package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestDoctorEnqueueFailuresDuringScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "post-commit.log")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	now := time.Now()
	done := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		_, err = fmt.Fprintf(f, "{\"ts\":%q,\"outcome\":\"skip\",\"message\":\"rebase in progress\"}\n", now.Format(time.RFC3339Nano))
		// Blank lines beyond the FIFO's capacity go through only once the scan is
		// reading, so the next entry is newer than the scan's start.
		if err == nil {
			_, err = f.WriteString(strings.Repeat("\n", 1<<20))
		}
		if err == nil {
			_, err = fmt.Fprintf(f, "{\"ts\":%q,\"outcome\":\"ok\",\"message\":\"enqueued ref=abc branch=main\"}\n", time.Now().Format(time.RFC3339Nano))
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		done <- err
	}()
	got := findDoctorCheck(t, checkDoctorEnqueueFailures(&doctorEnv{now: now, postCommitLog: path}), "jobs.enqueue_failures")
	require.NoError(t, <-done)
	assert.Equal(t, doctorOK, got.Status)
	assert.Equal(t, "post-commit hook log recorded no failed enqueues in the last 7 days", got.Summary)
}
