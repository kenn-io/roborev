// Package experimentfmt renders experiment reports for the CLI.
package experimentfmt

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// Report formats a human-readable experiment report.
func Report(report storage.ExperimentReport) string {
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
