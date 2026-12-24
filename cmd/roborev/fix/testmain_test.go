package fix

import (
	"fmt"
	"os"
	"testing"

	kittelemetry "go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("ROBOREV_TEST_CODEX_FIX_GOAL"); mode != "" {
		if err := fakeCodexFixGoal(mode); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	kittelemetry.DisableProcess()
	os.Exit(testenv.RunIsolatedMain(m))
}
