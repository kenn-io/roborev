package main

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

// ============================================================================
// Refine Command Tests
// ============================================================================

// ============================================================================
// Integration Tests for Refine Loop Business Logic
// ============================================================================

// ============================================================================
// Show Command Tests
// ============================================================================

// TestDaemonStopNotRunning verifies daemon stop reports when no daemon is running
func TestDaemonStopNotRunning(t *testing.T) {
	_ = clitest.SetupIsolatedDataDir(t)

	err := lifecycle.StopDaemon()
	assert.Equal(t, err, lifecycle.ErrDaemonNotRunning)
}
