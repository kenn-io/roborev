package service

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/hooks"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	if clitest.RunHelperProcess(groupRootCmd) {
		return
	}
	os.Exit(testenv.RunIsolatedMain(m))
}

// groupRootCmd is the root command with only the commands of this package.
func groupRootCmd() *cobra.Command {
	return clitest.NewRoot(DaemonCmd(), StatusCmd(), PauseCmd(), UnpauseCmd(), UpdateCmd(), UICmd(), hooks.PostCommitCmd())
}
