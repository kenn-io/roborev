// Package agenttest holds fixtures that the agent tests share.
package agenttest

import (
	"runtime"
	"testing"
)

// SkipIfWindows skips the test on Windows with a message.
// Use for tests that rely on Unix shell scripts.
func SkipIfWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping test that requires Unix shell scripts")
	}
}
