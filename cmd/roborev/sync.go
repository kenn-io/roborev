package main

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/pkg/client/generated"
)

func syncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Manage PostgreSQL sync",
		Long:  "Commands for managing synchronization with a PostgreSQL database.",
	}

	cmd.AddCommand(syncStatusCmd())
	cmd.AddCommand(syncNowCmd())

	return cmd
}

func syncStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show sync status",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := ensureDaemon(); err != nil {
				return err
			}
			ep := getDaemonEndpoint()
			status, err := ep.APIClient(0).GetSyncStatus(cmd.Context())
			if err != nil {
				return daemonRequestError("fetch sync status", err)
			}
			if !status.Enabled {
				cmd.Println("Sync: disabled")
				if status.DormantPending != nil && *status.DormantPending > 0 {
					cmd.Printf("Dormant pending: %d\n", *status.DormantPending)
				}
				cmd.Println()
				cmd.Println("Enable in ~/.roborev/config.toml:")
				cmd.Println("  [sync]")
				cmd.Println("  enabled = true")
				cmd.Println("  postgres_url = \"postgres://...\"")
				return nil
			}
			cmd.Println("Sync: enabled")
			cmd.Printf("Interval: %s\n", status.Interval)
			if status.MachineName != "" {
				cmd.Printf("Machine name: %s\n", status.MachineName)
			}
			for _, warning := range status.Warnings {
				cmd.Printf("Warning: %s\n", warning)
			}
			if status.MachineID != nil {
				cmd.Printf("Machine ID: %s\n", *status.MachineID)
			}
			cmd.Println()
			if status.PendingIncomplete {
				cmd.Println("Warning: some pending jobs, reviews, or comments may be missing from the counts")
			}
			formatCount := func(count int64) string {
				if count >= status.PendingLimit {
					return fmt.Sprintf(">=%d", count)
				}
				return fmt.Sprintf("%d", count)
			}
			if status.DormantPending != nil && *status.DormantPending > 0 {
				cmd.Printf("Dormant pending: %d\n\n", *status.DormantPending)
			}
			if len(status.Targets) > 0 {
				for i, target := range status.Targets {
					if i > 0 {
						cmd.Println()
					}
					cmd.Printf("Target %s\n", target.Name)
					if target.PendingIncomplete {
						cmd.Println("  Warning: pending counts may be incomplete")
					}
					counts := target.PendingPush
					cmd.Printf("  Pending push: %s jobs, %s reviews, %s comments\n",
						formatCount(counts.Jobs), formatCount(counts.Reviews), formatCount(counts.Comments))
					state := "disconnected"
					if target.Paused {
						state = "paused"
					} else if target.Connected {
						state = "connected"
					}
					cmd.Printf("  PostgreSQL: %s\n", state)
					if target.Message != "" && target.Message != state {
						cmd.Printf("  %s\n", target.Message)
					}
				}
				return nil
			}
			cmd.Printf("Pending push: %s jobs, %s reviews, %s comments\n",
				formatCount(status.PendingPush.Jobs), formatCount(status.PendingPush.Reviews), formatCount(status.PendingPush.Comments))
			cmd.Println()

			if status.Connected {
				cmd.Println("PostgreSQL: connected")
			} else {
				cmd.Println("PostgreSQL: disconnected")
			}
			if status.Message != "" {
				cmd.Println(status.Message)
			}

			return nil
		},
	}
}

type syncCounts struct {
	Jobs      int `json:"jobs"`
	Reviews   int `json:"reviews"`
	Responses int `json:"responses"`
}

type syncResult struct {
	Name    string     `json:"name"`
	Message string     `json:"message"`
	Pushed  syncCounts `json:"pushed"`
	Pulled  syncCounts `json:"pulled"`
}

func (r syncResult) print() {
	fmt.Println(r.Message)
	fmt.Printf("Pushed: %d jobs, %d reviews, %d comments\n",
		r.Pushed.Jobs, r.Pushed.Reviews, r.Pushed.Responses)
	if r.Name == "" {
		fmt.Printf("Pulled: %d jobs, %d reviews, %d comments\n",
			r.Pulled.Jobs, r.Pulled.Reviews, r.Pulled.Responses)
	}
}

func syncNowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "now",
		Short: "Trigger immediate sync",
		Long:  "Triggers an immediate sync cycle. Requires the daemon to be running with sync enabled.",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Check daemon is running
			if err := ensureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			ep := getDaemonEndpoint()
			addr := ep.BaseURL()
			// Use longer timeout since sync operations can take up to 5 minutes
			client := ep.HTTPClient(6 * time.Minute)

			// Use streaming endpoint to show progress
			resp, err := newDaemonAPI(addr, client).SyncNowRaw(cmd.Context(), &generated.SyncNowRequestOptions{Query: &generated.SyncNowQuery{Stream: new("1")}})
			if err != nil {
				return fmt.Errorf("failed to trigger sync: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusNotFound {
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
			progressLineOpen := false
			var result syncResult
			var targets []syncResult
			for scanner.Scan() {
				var msg struct {
					syncResult
					Type           string       `json:"type"`
					Phase          string       `json:"phase"`
					Batch          int          `json:"batch"`
					Target         string       `json:"target"`
					TotalJobs      int          `json:"total_jobs"`
					TotalReviews   int          `json:"total_revs"`
					TotalResponses int          `json:"total_resps"`
					Error          string       `json:"error"`
					Targets        []syncResult `json:"targets"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Type {
				case "progress":
					prefix := ""
					if msg.Target != "" {
						prefix = "[" + msg.Target + "] "
					}
					switch msg.Phase {
					case "push":
						fmt.Printf("\r%sPushing: batch %d (total: %d jobs, %d reviews, %d comments)     ",
							prefix, msg.Batch, msg.TotalJobs, msg.TotalReviews, msg.TotalResponses)
						progressLineOpen = true
					case "pull":
						fmt.Printf("\r%sPulled: %d jobs, %d reviews, %d comments     \n",
							prefix, msg.TotalJobs, msg.TotalReviews, msg.TotalResponses)
						progressLineOpen = false
					}
				case "error":
					fmt.Println()
					return fmt.Errorf("sync failed: %s", msg.Error)
				case "complete":
					completed = true
					result, targets = msg.syncResult, msg.Targets
					if progressLineOpen {
						fmt.Println()
					}
				}
			}

			if !completed {
				if progressLineOpen {
					fmt.Println()
				}
				msg := "sync ended before the daemon reported completion; retry 'roborev sync now', or run 'roborev sync status' to check the connection and pending pushes"
				if err := scanner.Err(); err != nil {
					return fmt.Errorf("%s: %w", msg, err)
				}
				return fmt.Errorf("%s", msg)
			}
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("error reading sync progress: %w", err)
			}

			if len(targets) > 0 {
				for _, target := range targets {
					fmt.Printf("Target %s\n", target.Name)
					target.print()
				}
			} else {
				if result.Message == "" {
					result.Message = "Sync completed"
				}
				result.print()
			}

			return nil
		},
	}
}
