package launch

import (
	"io"
	"sync"
)

// SyncWriter wraps an io.Writer with mutex protection for concurrent writes.
// This is needed because io.MultiWriter sends both stdout and stderr to the
// same output concurrently, which could race if the underlying writer isn't
// thread-safe.
type SyncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// NewSyncWriter creates a thread-safe wrapper around an io.Writer.
// Returns nil if w is nil.
func NewSyncWriter(w io.Writer) *SyncWriter {
	if w == nil {
		return nil
	}
	return &SyncWriter{w: w}
}

func (sw *SyncWriter) Write(p []byte) (n int, err error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}
