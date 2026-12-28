package lifecycle

import (
	"os"
	"testing"

	kittelemetry "go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	kittelemetry.DisableProcess()
	os.Exit(testenv.RunIsolatedMain(m))
}
