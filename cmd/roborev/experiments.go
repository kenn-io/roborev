package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/internal/experimentfmt"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

func experimentReportPath(id string) *generated.GetExperimentReportPath {
	id = url.PathEscape(id)
	// ServeMux cleans literal dot segments before routing.
	if id == "." || id == ".." {
		id = strings.ReplaceAll(id, ".", "%2E")
	}
	return &generated.GetExperimentReportPath{ID: id}
}

// Only a confirmed conflict invalidates the config. The daemon may be offline
// or have no assignments yet for this experiment.
func checkStoredExperiments(ctx context.Context, global *config.Config, repo *config.RepoConfig, raw map[string]any) error {
	seen := make(map[string]bool)
	for _, workflow := range []config.ExperimentWorkflow{config.ExperimentWorkflowReview, config.ExperimentWorkflowCI} {
		arms, err := config.WorkflowExperimentArms(workflow, global, repo, raw)
		if err != nil {
			continue
		}
		for _, arm := range arms {
			id := arm.ExperimentID
			if arm.DefinitionHash == "" || seen[id] {
				continue
			}
			seen[id] = true
			ep, err := resolveDaemonEndpoint()
			if err != nil || ep.IsRemote() {
				return nil
			}
			// Exclude all review cohorts; only the stored definition matters.
			resp, err := ep.APIClient(statusRequestTimeout).GetExperimentReportRaw(ctx, &generated.GetExperimentReportRequestOptions{
				PathParams: experimentReportPath(id), Query: &generated.GetExperimentReportQuery{Until: new("1970-01-01T00:00:00Z")},
			})
			if err != nil {
				continue
			}
			report, err := decodeDaemonResponse[storage.ExperimentReport](resp, "read experiment definition")
			if err == nil && report.DefinitionHash != "" && report.DefinitionHash != arm.DefinitionHash {
				return &exitError{code: 1, cause: storage.ExperimentDefinitionConflict(id), noHelp: true}
			}
		}
	}
	return nil
}

func reportExperimentCmd() *cobra.Command {
	var since, until string
	var minSubjects int
	var jsonOutput bool
	cmd := &cobra.Command{
		Use: "experiment <id>", Short: "Compare an enrolled experiment's arms", Args: cobra.ExactArgs(1),
		Long: `Compare branch subjects enrolled in an immutable experiment.

Time bounds select assignment cohorts, not historical snapshots of results.
Comparisons are exploratory and unadjusted; no overall winner is declared.`,
		Example: "  roborev report experiment review-session-v1",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := ensureDaemon(); err != nil {
				return fmt.Errorf("daemon not running: %w", err)
			}
			query := generated.GetExperimentReportQuery{MinSubjects: new(strconv.Itoa(minSubjects))}
			// Explicit empty bounds reach the daemon, which rejects them.
			if cmd.Flags().Changed("since") {
				query.Since = new(since)
			}
			if cmd.Flags().Changed("until") {
				query.Until = new(until)
			}
			ep := getDaemonEndpoint()
			resp, err := ep.APIClient(0).GetExperimentReportRaw(cmd.Context(), &generated.GetExperimentReportRequestOptions{
				// The generated runtime substitutes path parameters without escaping.
				PathParams: experimentReportPath(args[0]), Query: &query,
			})
			if err != nil {
				return fmt.Errorf("failed to connect to daemon: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				var problem generated.ErrorModel
				err := fmt.Errorf("daemon returned %s", resp.Status)
				if json.UnmarshalRead(resp.Body, &problem) == nil {
					detail := problem.Detail
					if resp.StatusCode == http.StatusBadRequest && len(problem.Errors) > 0 && problem.Errors[0].Message != nil {
						detail = problem.Errors[0].Message
					}
					if detail != nil && strings.TrimSpace(*detail) != "" {
						err = fmt.Errorf("%w: %s", err, *detail)
					}
				}
				if resp.StatusCode == http.StatusBadRequest {
					return validationErr(cmd, err)
				}
				return err
			}
			var report storage.ExperimentReport
			if err := json.UnmarshalRead(resp.Body, &report); err != nil {
				return fmt.Errorf("failed to parse response: %w", err)
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  ")), report)
			}
			fmt.Fprint(cmd.OutOrStdout(), experimentfmt.Report(report))
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "inclusive assignment-time lower bound (RFC3339); default all time")
	cmd.Flags().StringVar(&until, "until", "", "exclusive assignment-time upper bound (RFC3339); default all time")
	cmd.Flags().IntVar(&minSubjects, "min-subjects", storage.DefaultExperimentMinSubjects, "minimum contributing subjects per arm for each metric (positive integer)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "full structured report for scripting")
	return cmd
}
