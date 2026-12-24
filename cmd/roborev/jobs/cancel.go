package jobs

import (
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
)

func CancelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cancel <job-id>",
		Short: "Cancel a queued or running review job",
		Long: `Cancel a review job by ID.

Only jobs that are still queued or running can be canceled; jobs that have
already finished (done, failed, canceled, etc.) cannot.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || jobID <= 0 {
				return cli.WithHint(cli.InvalidValue(fmt.Errorf("invalid job_id: %s", args[0])), "use a positive job ID from 'roborev list'")
			}

			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			ep := lifecycle.GetDaemonEndpoint()
			if err := session.CancelJob(ep.BaseURL(), jobID); err != nil {
				return err
			}

			fmt.Printf("Job %d canceled\n", jobID)
			return nil
		},
	}

	return cmd
}
