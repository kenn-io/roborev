package service

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
)

func PauseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pause",
		Short: "Pause queue processing",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setQueuePaused(cmd.Context(), true)
		},
	}
}

func UnpauseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unpause",
		Short: "Resume queue processing",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setQueuePaused(cmd.Context(), false)
		},
	}
}

func setQueuePaused(ctx context.Context, paused bool) error {
	// For a local daemon, carry the desired pause state into daemon startup so a
	// cold-started or restarted daemon comes up with the flag already applied,
	// before its workers can claim jobs. StartDaemon passes it to the new
	// daemon, which persists it before workers start. Service recovery sends a
	// pause to the old daemon before draining it. A healthy, current-version
	// daemon is left running and picks up the state from the POST below instead.
	if lifecycle.ServerAddr == "" {
		lifecycle.PendingStartPause = &paused
		defer func() { lifecycle.PendingStartPause = nil }()
	}
	if err := lifecycle.EnsureDaemon(); err != nil {
		return err
	}

	ep := lifecycle.GetDaemonEndpoint()
	api := ep.APIClient(0)
	update := api.UnpauseQueue
	if paused {
		update = api.PauseQueue
	}
	result, err := update(ctx)
	if err != nil {
		return session.DaemonRequestError("update queue pause state", err)
	}

	if result.QueuePaused {
		fmt.Println("Queue paused. Running jobs will continue; no new jobs will start.")
	} else {
		fmt.Println("Queue unpaused. Workers will start queued jobs again.")
	}
	return nil
}
