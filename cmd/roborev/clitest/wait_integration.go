//go:build integration

package clitest

import (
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
