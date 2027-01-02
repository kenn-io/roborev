package data

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

var syncInputIsTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func SyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Manage PostgreSQL sync",
		Long:  "Commands for managing synchronization with a PostgreSQL database.",
	}

	cmd.AddCommand(SyncStatusCmd())
	cmd.AddCommand(syncNowCmd())
	cmd.AddCommand(syncPushAllCmd())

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
			// Check daemon is running
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			ep := lifecycle.GetDaemonEndpoint()
			addr := ep.BaseURL()
			// Use longer timeout since sync operations can take up to 5 minutes
			client := ep.HTTPClient(6 * time.Minute)

			// Use streaming endpoint to show progress
			resp, err := session.NewDaemonAPI(addr, client).SyncNowRaw(cmd.Context(), &generated.SyncNowRequestOptions{Query: &generated.SyncNowQuery{Stream: new("1")}})
			if err != nil {
				return fmt.Errorf("failed to trigger sync: %w", err)
			}
			defer resp.Body.Close()
			return consumeSyncStream(cmd.OutOrStdout(), resp, "roborev sync now")
		},
	}
}

func syncPushAllCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "push-all",
		Short: "Upload cached history from other machines",
		Long:  "Runs an ordinary sync first so this machine's own edits reach PostgreSQL, then inserts missing cached history from other machines without modifying existing server rows. Previews how many rows from how many other machines would be sent and asks for confirmation on a terminal; pass --yes for non-interactive scripts and agents.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			ep := lifecycle.GetDaemonEndpoint()
			return runSyncPushAll(cmd, ep.APIClient(45*time.Second), session.NewDaemonAPI(ep.BaseURL(), ep.HTTPClient(6*time.Minute)), yes)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm uploading cached history from other machines without prompting (required for non-interactive runs)")
	return cmd
}

func runSyncPushAll(
	cmd *cobra.Command,
	previewClient *client.Client,
	streamClient *client.Client,
	yes bool,
) error {
	preview, err := previewClient.GetSyncPushAllPreview(cmd.Context())
	if err != nil {
		return session.DaemonRequestError("preview cross-machine sync push", err)
	}
	out := cmd.OutOrStdout()
	if !preview.Enabled {
		fmt.Fprintln(out, "Sync not enabled on daemon")
		return nil
	}
	if preview.TotalRows == 0 {
		fmt.Fprintln(out, "No cached history from other machines to push.")
		return nil
	}

	machineLabel := "other machines"
	if preview.OtherMachines == 1 {
		machineLabel = "other machine"
	}
	parts := []string{
		fmt.Sprintf("%d jobs", preview.Jobs),
		fmt.Sprintf("%d reviews", preview.Reviews),
		fmt.Sprintf("%d comments", preview.Comments),
	}
	if preview.ExperimentDefinitions > 0 || preview.ExperimentAssignments > 0 {
		parts = append(parts,
			fmt.Sprintf("%d experiment definitions", preview.ExperimentDefinitions),
			fmt.Sprintf("%d experiment assignments", preview.ExperimentAssignments),
		)
	}
	fmt.Fprintf(out, "Cached history from %d %s ready to push: %d rows (%s).\n",
		preview.OtherMachines, machineLabel, preview.TotalRows, strings.Join(parts, ", "))

	var targetID string
	if preview.TargetDatabaseID != nil {
		targetID = *preview.TargetDatabaseID
	}
	targetSuffix := ""
	if targetID != "" {
		shortTarget := targetID
		if len(shortTarget) > 8 {
			shortTarget = shortTarget[:8]
		}
		targetSuffix = fmt.Sprintf(" (server %s)", shortTarget)
	}

	if !yes {
		if !syncInputIsTerminal(cmd.InOrStdin()) {
			return fmt.Errorf("refusing to upload %d cached rows from %d %s without confirmation on a terminal; re-run with --yes",
				preview.TotalRows, preview.OtherMachines, machineLabel)
		}
		fmt.Fprintf(out, "Upload cached history from %d %s to the configured PostgreSQL server%s? [y/N]: ",
			preview.OtherMachines, machineLabel, targetSuffix)
		line, readErr := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return fmt.Errorf("read confirmation: %w", readErr)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(out, "Canceled.")
			return nil
		}
	}

	query := &generated.SyncPushAllQuery{Stream: new("1")}
	if targetID != "" {
		query.TargetDatabaseID = new(targetID)
	}
	resp, err := streamClient.SyncPushAllRaw(cmd.Context(), &generated.SyncPushAllRequestOptions{
		Query: query,
	})
	if err != nil {
		return fmt.Errorf("failed to trigger cross-machine sync push: %w", err)
	}
	defer resp.Body.Close()
	return consumeSyncStream(out, resp, "roborev sync push-all")
}

func consumeSyncStream(out io.Writer, resp *http.Response, retryCmd string) error {
	if resp.StatusCode == http.StatusNotFound {
		fmt.Fprintln(out, "Sync not enabled on daemon")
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
				fmt.Fprintf(out, "\rPushing: batch %d (total: %d jobs, %d reviews, %d comments)     ",
					batch, totalJobs, totalRevs, totalResps)
				progressLineOpen = true
			case "pull":
				totalJobs := getInt(msg, "total_jobs")
				totalRevs := getInt(msg, "total_revs")
				totalResps := getInt(msg, "total_resps")
				fmt.Fprintf(out, "\rPulled: %d jobs, %d reviews, %d comments     \n",
					totalJobs, totalRevs, totalResps)
				progressLineOpen = false
			}
		case "error":
			fmt.Fprintln(out)
			return fmt.Errorf("sync failed: %s", getString(msg, "error"))
		case "complete":
			completed = true
			if message := getString(msg, "message"); message != "" {
				completionMessage = message
			}
			if progressLineOpen {
				fmt.Fprintln(out)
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
			fmt.Fprintln(out)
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

	fmt.Fprintln(out, completionMessage)
	fmt.Fprintf(out, "Pushed: %d jobs, %d reviews, %d comments\n",
		finalPushed.Jobs, finalPushed.Reviews, finalPushed.Responses)
	fmt.Fprintf(out, "Pulled: %d jobs, %d reviews, %d comments\n",
		finalPulled.Jobs, finalPulled.Reviews, finalPulled.Responses)

	return nil
}
