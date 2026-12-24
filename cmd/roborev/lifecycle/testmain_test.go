package lifecycle_test

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	if clitest.RunHelperProcess(func() *cobra.Command { return clitest.NewRoot() }) {
		return
	}
	os.Exit(testenv.RunIsolatedMain(m))
}
