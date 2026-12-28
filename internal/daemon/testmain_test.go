package daemon

import (
	"os"
	"testing"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

// TestMain isolates the entire daemon test package from the production
// ~/.roborev directory. Without this, NewServer creates activity/error
// logs at DefaultActivityLogPath() → ~/.roborev/activity.log, polluting
// the production log with test events and confusing running TUIs.
func TestMain(m *testing.M) {
	if testutil.RuntimeWriterMain(func() (string, error) {
		err := daemonapi.WriteRuntime(daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, "test", nil)
		return daemonapi.RuntimePath(), err
	}) {
		return
	}

	removeStub := jobtest.InstallStubReviewAgent()
	code := testenv.RunIsolatedMain(m)
	removeStub()
	os.Exit(code)
}
