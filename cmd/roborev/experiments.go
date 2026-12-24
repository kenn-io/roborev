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
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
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
			ep, err := lifecycle.ResolveDaemonEndpoint()
			if err != nil || ep.IsRemote() {
				return nil
			}
			// Exclude all review cohorts; only the stored definition matters.
			resp, err := ep.APIClient(lifecycle.StatusRequestTimeout).GetExperimentReportRaw(ctx, &generated.GetExperimentReportRequestOptions{
				PathParams: experimentReportPath(id), Query: &generated.GetExperimentReportQuery{Until: new("1970-01-01T00:00:00Z")},
			})
			if err != nil {
				continue
			}
			report, err := session.DecodeDaemonResponse[storage.ExperimentReport](resp, "read experiment definition")
			if err == nil && report.DefinitionHash != "" && report.DefinitionHash != arm.DefinitionHash {
				return &cli.ExitError{Code: 1, Cause: storage.ExperimentDefinitionConflict(id), NoHelp: true}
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
			if err := lifecycle.EnsureDaemon(); err != nil {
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
			ep := lifecycle.GetDaemonEndpoint()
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
					return cli.ValidationError(cmd, err)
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
			fmt.Fprint(cmd.OutOrStdout(), formatExperimentReport(report))
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "inclusive assignment-time lower bound (RFC3339); default all time")
	cmd.Flags().StringVar(&until, "until", "", "exclusive assignment-time upper bound (RFC3339); default all time")
	cmd.Flags().IntVar(&minSubjects, "min-subjects", storage.DefaultExperimentMinSubjects, "minimum contributing subjects per arm for each metric (positive integer)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "full structured report for scripting")
	return cmd
}

func formatExperimentReport(report storage.ExperimentReport) string {
	var out strings.Builder
	seenReasons := map[string]bool{}
	fmt.Fprintf(&out, "Experiment %s (as of %s)\n", report.ID, report.AsOf.UTC().Format(time.RFC3339Nano))
	fmt.Fprintf(&out, "Assignment cohort UTC: [%s, %s); minimum %d subjects per arm\n",
		experimentReportBound(report.Since), experimentReportBound(report.Until), report.MinSubjects)
	fmt.Fprintf(&out, "Outcome basis: %s\n", report.Method.OutcomeBasis)
	for _, arm := range []struct {
		name string
		data storage.ExperimentArmReport
	}{{"default", report.Default}, {"experiment", report.Experiment}} {
		a := arm.data
		fmt.Fprintf(&out, "%s: subjects=%d, review units=%d, terminal=%d, pending=%d, failed=%d, canceled=%d, skipped=%d\n",
			arm.name, a.Subjects, a.ReviewUnits, a.TerminalUnits, a.PendingUnits, a.FailedUnits, a.CanceledUnits, a.SkippedUnits)
		cost := "cost unknown"
		if a.Cost.RecordedUSD != nil {
			cost = fmt.Sprintf("recorded cost=$%.4f", *a.Cost.RecordedUSD)
		}
		fmt.Fprintf(&out, "  %s; %d/%d components priced; %d/%d units have complete cost; attribution=%d/%d units; readable outputs=%d/%d\n",
			cost, a.Cost.PricedComponents, a.Cost.EligibleComponents, a.Cost.CompleteUnits, a.ReviewUnits,
			a.AttributionCompleteUnits, a.ReviewUnits, a.OutputUnits, a.ReviewUnits)
	}
	for _, cost := range []storage.ExperimentCostCoverage{report.Default.Cost, report.Experiment.Cost} {
		if cost.Reason != "" && !seenReasons[cost.Reason] {
			fmt.Fprintf(&out, "Cost: %s\n", cost.Reason)
			seenReasons[cost.Reason] = true
		}
	}
	if !report.Integrity.Complete {
		seenReasons[report.Integrity.Reason] = true
		fmt.Fprintf(&out, "Integrity: %s (conflicting subjects=%d, incomplete units=%d)\n",
			report.Integrity.Reason, report.Integrity.ConflictingSubjects, report.Integrity.IncompleteUnits)
	}
	fmt.Fprintf(&out, "Allocation: default=%d, experiment=%d, stored experimental ratio=%s, chi-square=%s, p=%s",
		report.Allocation.DefaultSubjects, report.Allocation.ExperimentalSubjects, experimentReportNumber(report.Ratio),
		experimentReportNumber(report.Allocation.ChiSquare), experimentReportNumber(report.Allocation.PValue))
	if report.Allocation.Approximate {
		out.WriteString(" (approximate)")
	}
	out.WriteByte('\n')
	if report.Allocation.Warning != "" {
		seenReasons[report.Allocation.Warning] = true
		fmt.Fprintf(&out, "  %s\n", report.Allocation.Warning)
	}
	if report.Success != nil {
		bar := report.Success
		// Name the look's statistical standing in the heading, from the report method.
		heading := "Success bar across enrolled repositories"
		var qualifiers []string
		if report.Method.Exploratory {
			qualifiers = append(qualifiers, "exploratory")
		}
		if !report.Method.Adjusted {
			qualifiers = append(qualifiers, "unadjusted")
		}
		if len(qualifiers) > 0 {
			heading += " (" + strings.Join(qualifiers, ", ") + " look)"
		}
		fmt.Fprintf(&out, "%s: %s", heading, bar.State)
		if bar.Metric != "" && bar.Direction != "" && bar.MinEffect != "" {
			fmt.Fprintf(&out, " (%s %s by at least %s)", bar.Metric, bar.Direction, bar.MinEffect)
		}
		out.WriteByte('\n')
		if bar.Reason != "" {
			fmt.Fprintf(&out, "  %s\n", bar.Reason)
		}
		for _, guard := range bar.Guards {
			fmt.Fprintf(&out, "  %s: %s", guard.Guard, guard.State)
			if guard.Reason != "" && guard.Reason != storage.ExperimentSuccessGatedReason {
				fmt.Fprintf(&out, "; %s", guard.Reason)
			}
			out.WriteByte('\n')
		}
	}
	out.WriteString("\nMetrics (experiment minus default; costs in USD, durations in seconds, rates as fractions):\n")
	for _, metric := range report.Metrics {
		fmt.Fprintf(&out, "%s: %s\n", metric.Metric, metric.State)
		fmt.Fprintf(&out, "  default=%s; experiment=%s; delta=%s\n",
			experimentReportMetricValue(metric.Default), experimentReportMetricValue(metric.Experiment), experimentReportNumber(metric.Delta))
		if metric.Interval != nil {
			method := "exact"
			if metric.Approximate {
				method = "approximate"
			}
			fmt.Fprintf(&out, "  bootstrap 95%% interval=[%g, %g]; p=%s; 95%% randomization threshold=%s (%s, %d permutations)\n",
				metric.Interval.Low, metric.Interval.High, experimentReportNumber(metric.PValue),
				experimentReportNumber(metric.RandomizationThreshold), method, metric.Permutations)
		}
		if metric.Reason != "" && !seenReasons[metric.Reason] {
			fmt.Fprintf(&out, "  %s\n", metric.Reason)
			seenReasons[metric.Reason] = true
		}
	}
	fmt.Fprintf(&out, "\nMethod: exploratory, unadjusted subject-label permutation comparisons; %d resamples. Bootstrap intervals are approximate, including with exact permutations.\n", report.Method.Resamples)
	out.WriteString("The 95% randomization threshold is a null absolute-difference percentile; it is not statistical power or an A/A run.\n")
	return out.String()
}

func experimentReportBound(bound *time.Time) string {
	if bound == nil {
		return "unbounded"
	}
	return bound.UTC().Format(time.RFC3339Nano)
}

func experimentReportNumber(value *float64) string {
	if value == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*value, 'g', 6, 64)
}

func experimentReportMetricValue(value storage.ExperimentMetricValue) string {
	coverage := "unavailable"
	if value.Coverage != nil {
		coverage = fmt.Sprintf("%.1f%%", *value.Coverage*100)
	}
	return fmt.Sprintf("%s (subjects=%d, units=%d/%d, coverage=%s)",
		experimentReportNumber(value.Value), value.Subjects, value.Units, value.ExpectedUnits, coverage)
}
