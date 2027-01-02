package data

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/client/generated"
)

const olderDaemonRecoveryMessage = "the running daemon is from an older release that ignores the recovery hold and does not support backup recovery; stop or update every roborev on this machine first"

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
			return runSyncNow(cmd)
		},
	}
}

func syncRecoverCmd() *cobra.Command {
	var (
		yes       bool
		clearHold bool
	)
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "Recover local history from PostgreSQL after restoring a backup",
		Long: `Pulls all history (including reviews authored by this machine) from PostgreSQL so server records overwrite stale backup rows before pushing remaining local-only changes.

Older roborev versions ignore the recovery hold. Stop or update every roborev process on this machine before restoring a backup or running recovery.

To prevent stale backup rows from uploading on startup, stop all roborev processes, restore reviews.db, start with 'roborev daemon start --sync-recovery-hold' (or 'roborev daemon run --sync-recovery-hold'), and then run 'roborev sync recover'.

Before pulling, the daemon holds local writes, job claiming, and uploads, drains in-flight work, and lists any conflicting local closes, reopens, or reruns (including older unpublished attempts) that would be overwritten. Comments and local-only rows are preserved. Use --clear-hold to release a recovery hold without running recovery.

Warning: recovery pulls every repository present in PostgreSQL, which restores repositories that were deliberately deleted locally.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if clearHold {
				return runSyncRecoverClearHold(cmd)
			}
			return runSyncRecover(cmd, yes)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt when conflicting local changes would be overwritten")
	cmd.Flags().BoolVar(&clearHold, "clear-hold", false, "release the backup recovery hold without running recovery")
	return cmd
}

func runSyncNow(cmd *cobra.Command) error {
	if err := lifecycle.EnsureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	ep := lifecycle.GetDaemonEndpoint()
	addr := ep.BaseURL()
	// Use longer timeout since sync operations can take up to 5 minutes
	client := ep.HTTPClient(6 * time.Minute)

	query := &generated.SyncNowQuery{Stream: new("1")}
	resp, err := session.NewDaemonAPI(addr, client).SyncNowRaw(cmd.Context(), &generated.SyncNowRequestOptions{Query: query})
	if err != nil {
		return fmt.Errorf("failed to trigger sync: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		fmt.Fprintln(cmd.OutOrStdout(), "Sync not enabled on daemon")
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sync failed: %s", extractDaemonErrorMessage(resp.Body))
	}

	return streamSyncResponse(cmd.OutOrStdout(), resp.Body, "Sync completed", "roborev sync now", false)
}

func runSyncRecoverClearHold(cmd *cobra.Command) error {
	if err := lifecycle.EnsureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	ep := lifecycle.GetDaemonEndpoint()
	api := session.NewDaemonAPI(ep.BaseURL(), ep.HTTPClient(30*time.Second))
	resp, err := api.ClearSyncRecoveryHoldRaw(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to clear sync recovery hold: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return errors.New(olderDaemonRecoveryMessage)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("clear sync recovery hold failed: %s", extractDaemonErrorMessage(resp.Body))
	}

	var result generated.SyncRecoverClearHoldResponse
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return fmt.Errorf("decode clear-hold response: %w", err)
	}
	out := cmd.OutOrStdout()
	if result.Cleared {
		fmt.Fprintln(out, "Sync recovery hold cleared.")
	} else {
		fmt.Fprintln(out, "No sync recovery hold was active.")
	}
	return nil
}

func checkLocalDaemonsForRecovery() error {
	runtimes, err := lifecycle.ListAllRuntimes()
	if err != nil {
		return fmt.Errorf("inspect running roborev daemons: %w", err)
	}
	var live []*daemonapi.RuntimeInfo
	for _, rt := range runtimes {
		if rt == nil || rt.PID <= 0 || lifecycle.RuntimeStale(rt) {
			continue
		}
		live = append(live, rt)
		detectedVersion := rt.Version
		if probe, probeErr := lifecycle.ProbeDaemonForEnsure(rt.Endpoint(), 2*time.Second); probeErr == nil && probe != nil && probe.Version != "" {
			detectedVersion = probe.Version
		}
		if detectedVersion == "" || detectedVersion != version.Version {
			display := detectedVersion
			if display == "" {
				display = "unknown"
			}
			return fmt.Errorf(
				"detected an older or mismatched running roborev daemon (PID %d, version %s; CLI is %s); older roborev versions ignore the recovery hold; stop or update every roborev on this machine first",
				rt.PID, display, version.Version,
			)
		}
	}
	if len(live) > 1 {
		pids := make([]string, len(live))
		for i, rt := range live {
			pids[i] = strconv.Itoa(rt.PID)
		}
		return fmt.Errorf(
			"detected %d running roborev daemons (PIDs %s); stop extra roborev processes on this machine before running recovery",
			len(live), strings.Join(pids, ", "),
		)
	}
	return nil
}

func runSyncRecover(cmd *cobra.Command, yes bool) error {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Note: older roborev versions ignore the recovery hold. Make sure every roborev process on this machine is stopped or updated first.")

	if lifecycle.ServerAddr == "" {
		if err := checkLocalDaemonsForRecovery(); err != nil {
			return err
		}
		lifecycle.PendingStartSyncRecoveryHold = true
		defer func() { lifecycle.PendingStartSyncRecoveryHold = false }()
	}
	if err := lifecycle.EnsureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	ep := lifecycle.GetDaemonEndpoint()
	api := session.NewDaemonAPI(ep.BaseURL(), ep.HTTPClient(6*time.Minute))

	prepResp, err := api.PrepareSyncRecoveryRaw(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to prepare sync recovery: %w", err)
	}
	defer prepResp.Body.Close()

	switch prepResp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errors.New(olderDaemonRecoveryMessage)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("sync recovery unavailable: %s", extractDaemonErrorMessage(prepResp.Body))
	default:
		return fmt.Errorf("prepare sync recovery failed: %s", extractDaemonErrorMessage(prepResp.Body))
	}

	var preview generated.SyncRecoverPrepareResponse
	if err := json.UnmarshalRead(prepResp.Body, &preview); err != nil {
		return fmt.Errorf("decode recovery preview: %w", err)
	}

	if len(preview.Conflicts) > 0 {
		printRecoveryConflicts(out, preview)
		if !yes {
			confirmed, eofWithoutAnswer, promptErr := promptRecoveryConfirmation(cmd.InOrStdin(), out)
			if promptErr != nil {
				return promptErr
			}
			if !confirmed {
				if !preview.AlreadyHeld {
					clearResp, clearErr := api.ClearSyncRecoveryHoldRaw(cmd.Context())
					if clearErr != nil {
						return fmt.Errorf("recovery canceled, but failed to release recovery hold: %w", clearErr)
					}
					_ = clearResp.Body.Close()
					if clearResp.StatusCode != http.StatusOK {
						return fmt.Errorf("recovery canceled, but failed to release recovery hold (HTTP %d); run 'roborev sync recover --clear-hold'", clearResp.StatusCode)
					}
					fmt.Fprintln(out, "Recovery canceled. The recovery hold has been released.")
				} else {
					fmt.Fprintln(out, "Recovery canceled. The recovery hold remains active; re-run 'roborev sync recover' or release it with 'roborev sync recover --clear-hold'.")
				}
				if eofWithoutAnswer {
					return fmt.Errorf("local conflicting changes found; re-run with --yes to confirm overwriting them")
				}
				return nil
			}
		}
	}

	recResp, err := api.SyncRecoverRaw(cmd.Context(), &generated.SyncRecoverRequestOptions{
		Query: &generated.SyncRecoverQuery{Stream: new("1")},
		Body: &generated.SyncRecoverBody{
			TargetDatabaseID: preview.TargetDatabaseID,
			PreviewDigest:    preview.PreviewDigest,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to run sync recovery: %w", err)
	}
	defer recResp.Body.Close()

	switch recResp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errors.New(olderDaemonRecoveryMessage)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("sync recovery unavailable: %s", extractDaemonErrorMessage(recResp.Body))
	case http.StatusConflict:
		raw, _ := io.ReadAll(recResp.Body)
		var stale struct {
			Error   string                                `json:"error"`
			Preview *generated.SyncRecoverPrepareResponse `json:"preview,omitempty"`
		}
		if err := json.Unmarshal(raw, &stale); err == nil && stale.Preview != nil {
			fmt.Fprintln(out, "The server or local conflict set changed since the preview:")
			if len(stale.Preview.Conflicts) > 0 {
				printRecoveryConflicts(out, *stale.Preview)
			} else {
				fmt.Fprintln(out, "Updated preview: no conflicting local changes remain.")
			}
			msg := strings.TrimSpace(stale.Error)
			if msg == "" {
				msg = "recovery preview is stale"
			}
			return fmt.Errorf("sync recovery aborted: %s (recovery hold remains active)", msg)
		}
		return fmt.Errorf("sync recovery aborted: %s (recovery hold remains active)", extractDaemonErrorMessage(bytes.NewReader(raw)))
	default:
		return fmt.Errorf("sync recovery failed: %s", extractDaemonErrorMessage(recResp.Body))
	}

	return streamSyncResponse(out, recResp.Body, "Recovery completed", "roborev sync recover", true)
}

func printRecoveryConflicts(out io.Writer, preview generated.SyncRecoverPrepareResponse) {
	shortDB := preview.TargetDatabaseID
	if len(shortDB) > 8 {
		shortDB = shortDB[:8]
	}
	plural := "s"
	if len(preview.Conflicts) == 1 {
		plural = ""
	}
	fmt.Fprintf(out, "Recovery from PostgreSQL database %s will overwrite %d local change%s:\n", shortDB, len(preview.Conflicts), plural)
	for _, c := range preview.Conflicts {
		location := formatRecoveryConflictLocation(c)
		switch c.Kind {
		case generated.Close:
			if c.ServerClosed != nil && !*c.ServerClosed {
				fmt.Fprintf(out, "  - %s: local close (server is open)\n", location)
			} else {
				fmt.Fprintf(out, "  - %s: local close (server replaced this review attempt)\n", location)
			}
		case generated.Reopen:
			if c.ServerClosed != nil && *c.ServerClosed {
				fmt.Fprintf(out, "  - %s: local reopen (server is closed)\n", location)
			} else {
				fmt.Fprintf(out, "  - %s: local reopen (server replaced this review attempt)\n", location)
			}
		case generated.Rerun:
			localStatus := "unknown"
			if c.LocalStatus != nil && *c.LocalStatus != "" {
				localStatus = *c.LocalStatus
			}
			serverStatus := "unknown"
			if c.ServerStatus != nil && *c.ServerStatus != "" {
				serverStatus = *c.ServerStatus
			}
			relation := "different attempt"
			if c.LocalEnqueuedAt != nil && c.ServerEnqueuedAt != nil {
				localAt, errL := time.Parse(time.RFC3339Nano, *c.LocalEnqueuedAt)
				serverAt, errS := time.Parse(time.RFC3339Nano, *c.ServerEnqueuedAt)
				if errL == nil && errS == nil {
					if localAt.After(serverAt) {
						relation = "older attempt"
					} else if localAt.Before(serverAt) {
						relation = "newer attempt"
					}
				}
			}
			fmt.Fprintf(out, "  - %s: local rerun (%s; server has %s: %s)\n", location, localStatus, relation, serverStatus)
		default:
			fmt.Fprintf(out, "  - %s: local %s\n", location, c.Kind)
		}
	}
	fmt.Fprintln(out, "Local comments and local-only reviews/jobs are not affected and will be preserved.")
}

func formatRecoveryConflictLocation(c generated.SyncRecoveryConflict) string {
	var parts []string
	if c.RepoName != nil && *c.RepoName != "" {
		parts = append(parts, *c.RepoName)
	}
	if c.GitRef != nil && *c.GitRef != "" {
		ref := *c.GitRef
		if len(ref) > 12 && !strings.Contains(ref, "..") {
			ref = ref[:12]
		}
		parts = append(parts, ref)
	}
	if len(parts) == 0 {
		return fmt.Sprintf("job #%d", c.JobID)
	}
	return fmt.Sprintf("job #%d (%s)", c.JobID, strings.Join(parts, " "))
}

func promptRecoveryConfirmation(in io.Reader, out io.Writer) (confirmed bool, eofWithoutAnswer bool, err error) {
	fmt.Fprint(out, "Overwrite these local changes with PostgreSQL's records? [y/N]: ")
	reader := bufio.NewReader(in)
	line, readErr := reader.ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, false, fmt.Errorf("read confirmation: %w", readErr)
	}
	if answer == "" && errors.Is(readErr, io.EOF) {
		fmt.Fprintln(out)
		return false, true, nil
	}
	return answer == "y" || answer == "yes", false, nil
}

func extractDaemonErrorMessage(r io.Reader) string {
	raw, _ := io.ReadAll(r)
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "unknown error"
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err == nil {
		if msg, ok := payload["error"].(string); ok && strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
		if detail, ok := payload["detail"].(string); ok && strings.TrimSpace(detail) != "" {
			return strings.TrimSpace(detail)
		}
		if title, ok := payload["title"].(string); ok && strings.TrimSpace(title) != "" {
			return strings.TrimSpace(title)
		}
	}
	return trimmed
}

func streamSyncResponse(out io.Writer, body io.Reader, defaultCompleteMsg, retryCmd string, isRecover bool) error {
	scanner := bufio.NewScanner(body)
	completed := false
	completionMessage := defaultCompleteMsg
	progressLineOpen := false
	var finalPushed, finalPulled struct {
		Jobs      int `json:"jobs"`
		Reviews   int `json:"reviews"`
		Responses int `json:"responses"`
	}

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
			if message := getString(msg, "message"); message != "" && (!isRecover || message != "Sync completed") {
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
		return errors.New(msg)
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
