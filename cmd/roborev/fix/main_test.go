package fix

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

import (
	"testing"
	"time"

	"go.kenn.io/roborev/cmd/roborev/clitest"
)

// setupFastPolling also shortens the wait before a fix commit's review is queued.
func setupFastPolling(t *testing.T) {
	t.Helper()
	clitest.SetupFastPolling(t)

	origEnqueueProbe := enqueueIfNeededProbeDelay
	enqueueIfNeededProbeDelay = 1 * time.Millisecond
	t.Cleanup(func() {
		enqueueIfNeededProbeDelay = origEnqueueProbe
	})
}
