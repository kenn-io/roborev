package data

import (
	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
)

func BackfillVerdictsCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "backfill-verdicts",
		Short:  "Backfill verdict_bool for legacy reviews",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := lifecycle.EnsureDaemon(); err != nil {
				return err
			}
			ep := lifecycle.GetDaemonEndpoint()
			result, err := ep.APIClient(0).BackfillVerdicts(cmd.Context())
			if err != nil {
				return session.DaemonRequestError("backfill", err)
			}
			if result.Count == 0 {
				cmd.Println("No reviews need backfilling.")
			} else {
				cmd.Printf("Backfilled verdict_bool for %d reviews.\n", result.Count)
			}
			return nil
		},
	}
}
