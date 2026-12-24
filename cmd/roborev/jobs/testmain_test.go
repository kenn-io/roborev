package jobs

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	if clitest.RunHelperProcess(groupRootCmd) {
		return
	}
	os.Exit(testenv.RunIsolatedMain(m))
}

// groupRootCmd is the root command with only the commands of this package,
// under their current names ("job show") and their older ones ("show").
func groupRootCmd() *cobra.Command {
	job := &cobra.Command{Use: "job"}
	job.AddCommand(ListCmd(), ShowCmd(), WaitCmd(), SearchCmd(), CommentCmd(), CloseCmd(), CancelCmd(), StreamCmd(), LogCmd())
	return clitest.NewRoot(job, ListCmd(), ShowCmd(), WaitCmd(), SearchCmd(), CommentCmd(), CloseCmd(), CancelCmd(), StreamCmd(), LogCmd(), SnoozeCmd())
}
