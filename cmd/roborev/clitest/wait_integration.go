//go:build integration

package clitest

import (
	"bytes"
	"sync"
	"testing"
	"time"
)

func WaitFor(t *testing.T, timeout time.Duration, check func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return true
		}
		time.Sleep(50 * time.Millisecond) //nolint:kennlint // sleeptest: daemon startup shows only through its files and HTTP endpoint
	}
	return false
}

// SyncBuffer is a goroutine-safe bytes.Buffer for capturing subprocess
// output: the exec stdout-copy goroutine writes while assertion message
// arguments read, and those arguments are evaluated even on success.
type SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
