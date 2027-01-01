package fix

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/storage"
)

func TestCoreActionCompactWait(t *testing.T) {
	setupFastPolling(t)
	for _, mode := range []string{"terminal", "quiet"} {
		t.Run(mode, func(t *testing.T) {
			clitest.ResetCLIUse(t)
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockDaemonHooks{}, nil)
			job := &storage.ReviewJob{ID: 1, GitRef: "abc123", Status: storage.JobStatusDone, JobType: storage.JobTypeCompact}
			output := "Consolidated findings"
			md.State.Jobs[1] = job
			md.State.Reviews["abc123"] = &storage.Review{ID: 1, JobID: 1, Output: output, Job: job}
			clitest.PatchServerAddr(t, md.Server.URL)
			ep := clitest.MustParseEndpoint(t, md.Server.URL)
			session.CLIUseEndpoint.Store(&ep)
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			session.CLIOutputIsTerminal = func(w io.Writer) bool { return w == nil || w == &out }
			_, err := waitForConsolidation(t.Context(), cmd, 1, compactOptions{quiet: mode == "quiet"})
			require.NoError(t, err)
			if mode == "quiet" {
				assert.Empty(t, out.String())
			} else {
				assert.Equal(t, output, out.String())
			}
			if mode == "terminal" {
				// The report can outlive the exit wait and crosses a test-server socket.
				require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
				assert.JSONEq(t, `{"event":"review_viewed","properties":{"surface":"cli"}}`, rec.TelemetryPosts()[0].Body)
			} else {
				clitest.DrainCLIReports()
				assert.Empty(t, rec.TelemetryPosts())
			}
		})
	}
}
