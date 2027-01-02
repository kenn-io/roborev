package data

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/pkg/client/generated"
)

func SyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Manage PostgreSQL sync",
		Long:  "Commands for managing synchronization with a PostgreSQL database.",
	}

	cmd.AddCommand(SyncStatusCmd())
	cmd.AddCommand(syncNowCmd())
	cmd.AddCommand(syncRecoverCmd())

	return cmd
}

func SyncStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show sync status",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := lifecycle.EnsureDaemon(); err != nil {
				return err
			}
			ep := lifecycle.GetDaemonEndpoint()
			status, err := ep.APIClient(0).GetSyncStatus(cmd.Context())
			if err != nil {
				return session.DaemonRequestError("fetch sync status", err)
			}
			out := cmd.OutOrStdout()
			if !status.Enabled {
				fmt.Fprintln(out, "Sync: disabled")
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Enable in ~/.roborev/config.toml:")
				fmt.Fprintln(out, "  [sync]")
				fmt.Fprintln(out, "  enabled = true")
				fmt.Fprintln(out, "  postgres_url = \"postgres://...\"")
				return nil
			}
			fmt.Fprintln(out, "Sync: enabled")
			fmt.Fprintf(out, "Interval: %s\n", status.Interval)
			if status.MachineName != "" {
				fmt.Fprintf(out, "Machine name: %s\n", status.MachineName)
			}
			for _, warning := range status.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", warning)
			}
			if status.MachineID != nil {
				fmt.Fprintf(out, "Machine ID: %s\n", *status.MachineID)
			}
			fmt.Fprintln(out)
			if status.PendingIncomplete {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: some pending jobs, reviews, or comments may be missing from the counts")
			}
			formatCount := func(count int64) string {
				if count >= status.PendingLimit {
					return fmt.Sprintf(">=%d", count)
				}
				return fmt.Sprintf("%d", count)
			}
			fmt.Fprintf(out, "Pending push: %s jobs, %s reviews, %s comments\n",
				formatCount(status.PendingPush.Jobs), formatCount(status.PendingPush.Reviews), formatCount(status.PendingPush.Comments))
			fmt.Fprintln(out)

			if status.Connected {
				fmt.Fprintln(out, "PostgreSQL: connected")
			} else {
				fmt.Fprintln(out, "PostgreSQL: disconnected")
			}
			if status.Message != "" {
				fmt.Fprintln(out, status.Message)
			}

			return nil
		},
	}
}

func syncNowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "now",
		Short: "Trigger immediate sync",
		Long:  "Triggers an immediate sync cycle. Requires the daemon to be running with sync enabled.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSyncNow(cmd, false)
		},
	}
}

func syncRecoverCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "recover",
		Short: "Recover local history from PostgreSQL after restoring a backup",
		Long: `Pulls all history (including reviews authored by this machine) from PostgreSQL so server records overwrite stale backup rows before pushing remaining local-only changes.

While recovery runs, automatic/shutdown uploads and the local job queue are held in SQLite until recovery finishes.

Warning: recovery pulls every repository present in PostgreSQL, which restores repositories that were deliberately deleted locally.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSyncNow(cmd, true)
		},
	}
}

func runSyncNow(cmd *cobra.Command, recover bool) error {
	if recover && lifecycle.ServerAddr == "" {
		lifecycle.PendingStartSyncRecoveryHold = true
		defer func() { lifecycle.PendingStartSyncRecoveryHold = false }()
	}
	// Check daemon is running
	if err := lifecycle.EnsureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	ep := lifecycle.GetDaemonEndpoint()
	addr := ep.BaseURL()
	// Use longer timeout since sync operations can take up to 5 minutes
	client := ep.HTTPClient(6 * time.Minute)

	query := &generated.SyncNowQuery{Stream: new("1")}
	if recover {
		query.Recover = new("1")
	}
	// Use streaming endpoint to show progress
	resp, err := session.NewDaemonAPI(addr, client).SyncNowRaw(cmd.Context(), &generated.SyncNowRequestOptions{Query: query})
	if err != nil {
		return fmt.Errorf("failed to trigger sync: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		if recover {
			return fmt.Errorf("sync is not enabled on daemon")
		}
		fmt.Println("Sync not enabled on daemon")
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("sync failed: %s", string(body))
	}

	// Read streaming progress
	scanner := bufio.NewScanner(resp.Body)
	completed := false
	completionMessage := "Sync completed"
	if recover {
		completionMessage = "Recovery completed"
	}
	progressLineOpen := false
	var finalPushed, finalPulled struct {
		Jobs      int `json:"jobs"`
		Reviews   int `json:"reviews"`
		Responses int `json:"responses"`
	}

	// Helper to safely get int from map
	getInt := func(m map[string]any, key string) int {
		if v, ok := m[key].(float64); ok {
			return int(v)
		}
		return 0
	}
	getString := func(m map[string]any, key string) string {
		if v, ok := m[key].(string); ok {
			return v
		}
		return ""
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		switch getString(msg, "type") {
		case "progress":
			phase := getString(msg, "phase")
			switch phase {
			case "push":
				batch := getInt(msg, "batch")
				totalJobs := getInt(msg, "total_jobs")
				totalRevs := getInt(msg, "total_revs")
				totalResps := getInt(msg, "total_resps")
				fmt.Printf("\rPushing: batch %d (total: %d jobs, %d reviews, %d comments)     ",
					batch, totalJobs, totalRevs, totalResps)
				progressLineOpen = true
			case "pull":
				totalJobs := getInt(msg, "total_jobs")
				totalRevs := getInt(msg, "total_revs")
				totalResps := getInt(msg, "total_resps")
				fmt.Printf("\rPulled: %d jobs, %d reviews, %d comments     \n",
					totalJobs, totalRevs, totalResps)
				progressLineOpen = false
			}
		case "error":
			fmt.Println()
			return fmt.Errorf("sync failed: %s", getString(msg, "error"))
		case "complete":
			completed = true
			if message := getString(msg, "message"); message != "" && (!recover || message != "Sync completed") {
				completionMessage = message
			}
			if progressLineOpen {
				fmt.Println()
			}
			if pushed, ok := msg["pushed"].(map[string]any); ok {
				finalPushed.Jobs = getInt(pushed, "jobs")
				finalPushed.Reviews = getInt(pushed, "reviews")
				finalPushed.Responses = getInt(pushed, "responses")
			}
			if pulled, ok := msg["pulled"].(map[string]any); ok {
				finalPulled.Jobs = getInt(pulled, "jobs")
				finalPulled.Reviews = getInt(pulled, "reviews")
				finalPulled.Responses = getInt(pulled, "responses")
			}
		}
	}

	if !completed {
		if progressLineOpen {
			fmt.Println()
		}
		retryCmd := "roborev sync now"
		if recover {
			retryCmd = "roborev sync recover"
		}
		msg := fmt.Sprintf("sync ended before the daemon reported completion; retry '%s', or run 'roborev sync status' to check the connection and pending pushes", retryCmd)
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("%s: %w", msg, err)
		}
		return fmt.Errorf("%s", msg)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading sync progress: %w", err)
	}

	fmt.Println(completionMessage)
	fmt.Printf("Pushed: %d jobs, %d reviews, %d comments\n",
		finalPushed.Jobs, finalPushed.Reviews, finalPushed.Responses)
	fmt.Printf("Pulled: %d jobs, %d reviews, %d comments\n",
		finalPulled.Jobs, finalPulled.Reviews, finalPulled.Responses)

	return nil
}
