package service

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/internal/texttable"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

var StatusDiscover = uiRuntimeInfo

type statusJSONResult struct {
	Running           bool                  `json:"running"`
	WebURL            string                `json:"web_url"`
	WebDisabledReason string                `json:"web_disabled_reason,omitempty"`
	Daemon            *storage.DaemonStatus `json:"daemon,omitempty"`
	Health            *storage.HealthStatus `json:"health,omitempty"`
	Jobs              []storage.ReviewJob   `json:"jobs,omitempty"`
	Error             string                `json:"error,omitempty"`
}

// managedRecoveryStatus checks process liveness when HTTP discovery fails.
func managedRecoveryStatus(err error) statusJSONResult {
	info, discoverErr := StatusDiscover()
	web := discoverWebUI(func() (*daemonapi.RuntimeInfo, error) { return info, discoverErr })
	running := discoverErr == nil
	if !running {
		runtimes, _ := lifecycle.LiveDaemonRuntimes()
		running = len(runtimes) > 0
	}
	return unavailableStatus(err, running, web)
}

func unavailableStatus(err error, running bool, web webUIStatus) statusJSONResult {
	return statusJSONResult{
		Running:           running,
		WebURL:            web.url,
		WebDisabledReason: web.disabledReason,
		Error:             err.Error(),
	}
}

func StatusCmd() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon, browser UI, and queue status",
		RunE: func(cmd *cobra.Command, args []string) error {
			webStatus := webUIStatus{}
			writeJSONResult := func(result statusJSONResult) error {
				enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "))
				return json.MarshalEncode(enc, result)
			}
			writeStatusUnavailable := func(result statusJSONResult) error {
				if jsonOutput {
					return writeJSONResult(result)
				}
				state := "not running"
				if result.Running {
					state = "running"
				}
				fmt.Printf("Daemon: %s\n", state)
				fmt.Printf("Web UI: %s\n", displayWebUI(webUIStatus{url: result.WebURL, disabledReason: result.WebDisabledReason}))
				fmt.Printf("Status: unavailable: %s\n", result.Error)
				return nil
			}

			ep, err := lifecycle.ResolveDaemonEndpoint()
			if err == nil && lifecycle.ServerAddr != "" {
				_, err = daemonapi.ProbeDaemon(ep, 2*time.Second)
			}
			if err != nil {
				if errors.Is(err, daemonapi.ErrClientConfig) {
					return cli.WithHint(err, lifecycle.ClientConfigHint())
				}
				if lifecycle.ServerAddr == "" && errors.Is(err, lifecycle.ErrDaemonNotRunning) {
					if result := managedRecoveryStatus(err); result.Running {
						result.Error += "; run 'roborev doctor' to diagnose the daemon"
						return writeStatusUnavailable(result)
					}
				}
				if daemonapi.IsDaemonAccessError(err) {
					message := fmt.Sprintf(
						"%v; if roborev is running in a sandbox, allow loopback or Unix socket access and retry",
						err,
					)
					if jsonOutput {
						return writeJSONResult(statusJSONResult{
							Running:           true,
							WebURL:            webStatus.url,
							WebDisabledReason: webStatus.disabledReason,
							Error:             message,
						})
					}
					fmt.Println("Daemon: status unavailable")
					fmt.Printf("Web UI: %s\n", displayWebUI(webStatus))
					fmt.Println(message)
					return nil
				}
				if lifecycle.ServerAddr == "" && !errors.Is(err, lifecycle.ErrDaemonNotRunning) {
					return err
				}
				if jsonOutput {
					return writeJSONResult(statusJSONResult{Running: false})
				}
				fmt.Println("Daemon: not running")
				if log := lifecycle.StoppedDaemonLog(); log != "" {
					fmt.Printf("Startup log: %s\n", log)
				}
				fmt.Println()
				_, advice := lifecycle.DaemonStartAdvice()
				fmt.Printf("hint: %s\n", advice)
				return nil
			}
			webStatus = discoverWebUI(StatusDiscover)

			client := ep.APIClient(lifecycle.StatusRequestTimeout)
			resp, err := client.GetStatusRaw(cmd.Context())
			if err != nil {
				return writeStatusUnavailable(unavailableStatus(err, true, webStatus))
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return writeStatusUnavailable(unavailableStatus(fmt.Errorf("daemon returned %s", resp.Status), true, webStatus))
			}

			var status storage.DaemonStatus
			if err := json.UnmarshalRead(resp.Body, &status); err != nil {
				return fmt.Errorf("failed to parse response: %w", err)
			}

			// Get health status
			healthResp, err := client.GetHealthRaw(cmd.Context())
			var health *storage.HealthStatus
			if err == nil {
				defer healthResp.Body.Close()
				var decoded storage.HealthStatus
				if err := json.UnmarshalRead(healthResp.Body, &decoded); err != nil {
					log.Printf("failed to parse health response: %v", err)
				} else {
					health = &decoded
				}
			}

			// Get recent jobs
			var jobs []storage.ReviewJob
			resp, err = client.ListJobsRaw(cmd.Context(), &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{Limit: new(int64(10)), OmitStats: new(generated.ListJobsQueryOmitStatsTrue), OmitPrompt: new(generated.ListJobsQueryOmitPromptTrue)}})
			if err == nil {
				defer resp.Body.Close()

				var jobsResp struct {
					Jobs []storage.ReviewJob `json:"jobs"`
				}
				if err := json.UnmarshalRead(resp.Body, &jobsResp); err == nil {
					jobs = jobsResp.Jobs
				}
			}

			if jsonOutput {
				return writeJSONResult(statusJSONResult{
					Running:           true,
					WebURL:            webStatus.url,
					WebDisabledReason: webStatus.disabledReason,
					Daemon:            &status,
					Health:            health,
					Jobs:              jobs,
				})
			}

			// Display daemon info with uptime and version
			daemonLine := "Daemon: running"
			if health != nil && health.Uptime != "" {
				daemonLine += fmt.Sprintf(" (uptime: %s)", health.Uptime)
			}
			if status.Version != "" {
				daemonLine += fmt.Sprintf(" [%s]", status.Version)
			}
			fmt.Println(daemonLine)
			fmt.Printf("Web UI: %s\n", displayWebUI(webStatus))
			workersLine := fmt.Sprintf("Workers: %d/%d active", status.ActiveWorkers, status.MaxWorkers)
			if status.QueuePaused {
				workersLine += " (paused)"
			}
			if updateDrain := formatUpdateDrainStatus(status, time.Now()); updateDrain != "" {
				workersLine += " (" + updateDrain + ")"
			}
			fmt.Println(workersLine)
			fmt.Printf("Jobs:    %d queued, %d running, %d completed, %d failed, %d skipped\n",
				status.QueuedJobs, status.RunningJobs, status.CompletedJobs, status.FailedJobs, status.SkippedJobs)
			fmt.Println()

			// Display health status
			if health != nil && health.Version != "" {
				if health.Healthy {
					fmt.Println("Health: OK")
				} else {
					fmt.Println("Health: DEGRADED")
				}
				for _, comp := range health.Components {
					checkmark := "+"
					if !comp.Healthy {
						checkmark = "!"
					}
					if comp.Message != "" {
						fmt.Printf("  %s %s: %s\n", checkmark, comp.Name, comp.Message)
					} else {
						fmt.Printf("  %s %s: healthy\n", checkmark, comp.Name)
					}
				}
				if health.Search != nil {
					printSearchCounts(health.Search)
					if health.Search.Credential != "" {
						line := "  Credential: " + health.Search.Credential
						if health.Search.CredentialSource != "" {
							line += " (" + health.Search.CredentialSource + ")"
						}
						fmt.Println(line)
						if health.Search.CredentialReason != "" {
							fmt.Println("  " + health.Search.CredentialReason)
						}
					}
					if health.Search.LastError != "" {
						errorLine := "  Error: " + health.Search.LastError
						if health.Search.LastErrorStatus != 0 {
							errorLine += fmt.Sprintf(" (HTTP %d)", health.Search.LastErrorStatus)
						}
						fmt.Println(errorLine)
					}
				}
				fmt.Println()

				// Display recent errors if any
				if health.ErrorCount > 0 {
					fmt.Printf("Warnings and Errors (last 24h): %d\n", health.ErrorCount)
					for _, e := range health.RecentErrors {
						ago := time.Since(e.Timestamp).Round(time.Minute)
						if e.JobID > 0 {
							fmt.Printf("  [%v ago] %s: job %d - %s\n", ago, e.Component, e.JobID, e.Message)
						} else {
							fmt.Printf("  [%v ago] %s: %s\n", ago, e.Component, e.Message)
						}
					}
					fmt.Println()
				}
			}

			if len(status.ActiveSnoozes) > 0 {
				fmt.Println("Active Snoozes:")
				w := texttable.NewWriter(os.Stdout)
				fmt.Fprintln(w, "  Repo\tWorktree\tBranch\tUntil")
				for _, snooze := range status.ActiveSnoozes {
					fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n",
						snooze.RepoName,
						snooze.WorktreePath,
						snooze.Branch,
						snooze.SnoozedUntil.Local().Format("Jan 02 15:04 MST"),
					)
				}
				if err := w.Flush(); err != nil {
					return fmt.Errorf("flush active snoozes: %w", err)
				}
				fmt.Println()
			}

			if len(jobs) > 0 {
				fmt.Println("Recent Jobs:")
				w := texttable.NewWriter(os.Stdout)
				fmt.Fprintf(w, "  ID\tSHA\tRepo\tAgent\tStatus\tTime\n")
				for _, j := range jobs {
					elapsed := ""
					if j.StartedAt != nil {
						if j.FinishedAt != nil {
							elapsed = j.FinishedAt.Sub(*j.StartedAt).Round(time.Second).String()
						} else {
							elapsed = time.Since(*j.StartedAt).Round(time.Second).String() + "..."
						}
					}
					// Show [remote] indicator for jobs from other machines
					repoDisplay := j.RepoName
					if status.MachineID != nil && j.SourceMachineID != nil && *j.SourceMachineID != *status.MachineID {
						repoDisplay += " [remote]"
					}
					fmt.Fprintf(w, "  %d\t%s\t%s\t%s\t%s\t%s\n",
						j.ID, git.ShortRef(j.GitRef), repoDisplay, j.Agent, j.Status, elapsed)
				}
				w.Flush()
			}

			// Check for outdated hooks in current repo
			if root, err := gitrepo.Root(cmd.Context(), "."); err == nil {
				if warning := githook.IgnoredHooksWarning(cmd.Context(), root); warning != "" {
					fmt.Println()
					fmt.Println(warning)
				}
				if githook.NeedsUpgrade(cmd.Context(), root, "post-commit", githook.PostCommitVersionMarker) {
					fmt.Println()
					fmt.Println("Warning: post-commit hook is outdated -- run 'roborev init' to upgrade")
				}
				for _, name := range githook.HookNames[1:] {
					if githook.NeedsUpgrade(cmd.Context(), root, name, githook.VersionMarker(name)) || (!githook.NotInstalled(cmd.Context(), root, "post-commit") && !githook.HookActive(cmd.Context(), root, name)) {
						fmt.Printf("\nWarning: %s hook is missing, inactive, or outdated -- run 'roborev init' to install\n", name)
					}
				}
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "structured output for scripting")
	return cmd
}

func formatUpdateDrainStatus(status storage.DaemonStatus, now time.Time) string {
	if !status.UpdateDraining {
		return ""
	}
	expiresAt, err := time.Parse(time.RFC3339, status.UpdateDrainExpiresAt)
	if err == nil && !expiresAt.After(now) {
		return fmt.Sprintf("update recovery (%s)", status.UpdateDrainPolicy)
	}
	if err == nil {
		return fmt.Sprintf(
			"update %s (lease %s)",
			status.UpdateDrainPolicy,
			expiresAt.Sub(now).Round(time.Second),
		)
	}
	if status.UpdateDrainPolicy != "" {
		return "update " + status.UpdateDrainPolicy
	}
	return "update drain"
}

func printSearchCounts(search *storage.SearchHealth) {
	if search.LastSuccessAt == nil && !search.MirrorComplete && search.Indexed == 0 {
		fmt.Println("Search: waiting for index counts")
		return
	}
	fmt.Println("Search:")
	mirrorState := "scanning"
	if search.MirrorComplete {
		mirrorState = "complete"
	}
	mirrorBacklog := "unknown pending"
	if search.MirrorBacklog != nil {
		mirrorBacklog = fmt.Sprintf("%d pending", *search.MirrorBacklog)
	}
	fmt.Printf("  Full-text search: %d indexed, review index %s, %s\n",
		search.Indexed, mirrorState, mirrorBacklog)
	if search.EmbeddingsConfigured {
		vectorLine := fmt.Sprintf("  Semantic search: %s, %d indexed, %d pending, %d skipped",
			search.VectorState, search.Embedded,
			search.EmbeddingBacklog, search.Skipped)
		if search.RatePerSecond != nil {
			vectorLine += fmt.Sprintf(", %.2f/s", *search.RatePerSecond)
		}
		if search.ETASeconds != nil {
			vectorLine += fmt.Sprintf(", ETA %s",
				(time.Duration(*search.ETASeconds) * time.Second).String())
		}
		fmt.Println(vectorLine)
	} else {
		fmt.Println("  Semantic search: disabled")
	}
}
