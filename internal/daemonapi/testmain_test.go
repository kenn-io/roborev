package daemonapi

import (
	"os"
	"testing"

	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestMain(m *testing.M) {
	if testutil.RuntimeWriterMain(func() (string, error) {
		err := WriteRuntime(DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, "test", nil)
		return RuntimePath(), err
	}) {
		return
	}
	os.Exit(testenv.RunIsolatedMain(m))
}
