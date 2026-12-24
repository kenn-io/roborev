// Package report holds the commands that summarize reviews: summary, cost, insights and
// experiment reports.
package report

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/internal/texttable"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/pkg/client/generated"
)

func validateReportSince(cmd *cobra.Command, since string) error {
	if since == "" && !cmd.Flags().Changed("since") {
		return nil
	}
	if _, err := daemonapi.ParseReportDuration(since); err != nil {
		return cli.ValidationError(cmd, fmt.Errorf("invalid --since: %w", err))
	}
	return nil
}

func SummaryCmd() *cobra.Command {
	var (
		repoPath   string
		branch     string
		since      string
		allRepos   bool
		findings   bool
		groupBy    string
		minSamples int
		jsonOutput bool
	)

	cmd := &cobra.Command{
		Use:   "summary",
		Args:  reportNoArgs,
		Short: "Show aggregate review statistics",
		Long: `Show aggregate review statistics from existing data.

Surfaces pass/fail trends, agent effectiveness, review duration,
fix adoption rates, and per-repo breakdowns.

Examples:
  roborev summary                     # Last 7 days, current repo
  roborev summary --all               # Last 7 days, all repos
  roborev summary --since 30d         # Last 30 days
  roborev summary --branch main       # Filter by branch
  roborev summary --repo /path/to/repo
  roborev summary --json              # Structured output for scripting
  roborev summary --findings          # Finding outcomes by severity`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !findings && (cmd.Flags().Changed("by") || cmd.Flags().Changed("min-samples")) {
				return cli.UsageError(cmd, fmt.Errorf("--by and --min-samples require --findings"))
			}
			if err := reports.ValidateFindingOptions(findings, groupBy, 0); err != nil {
				return cli.ValidationError(cmd, err)
			}
			if minSamples < 1 {
				return cli.ValidationError(cmd, fmt.Errorf("--min-samples must be a positive integer"))
			}
			ctx := cmd.Context()
			if err := validateReportSince(cmd, since); err != nil {
				return err
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			ep := lifecycle.GetDaemonEndpoint()

			// Auto-resolve repo from cwd when not specified (unless --all)
			currentCheckout := !allRepos && repoPath == ""
			if currentCheckout {
				root, err := gitrepo.MainRoot(ctx, ".")
				if err != nil {
					return fmt.Errorf("not in a git repo; use --all for all repos or --repo to specify one")
				}
				repoPath = root
			} else if repoPath != "" {
				root, err := session.ResolveKnownRepo(cmd, ep, repoPath)
				if err != nil {
					return err
				}
				repoPath = root
			}

			params := generated.GetSummaryQuery{}
			if findings {
				params.Findings = new(generated.GetSummaryQueryFindings("true"))
				if groupBy != "" {
					params.By = new(generated.GetSummaryQueryBy(groupBy))
				}
				params.MinSamples = new(int64(minSamples))
			}
			if repoPath != "" {
				if currentCheckout {
					params.SharedHistory = new(true)
				}
				params.Repo = new(repoPath)
			}
			if branch != "" {
				params.Branch = new(branch)
			}
			if since != "" {
				params.Since = new(since)
			}
			if allRepos {
				params.All = new(generated.GetSummaryQueryAll("true"))
			}

			client := ep.APIClient(10 * time.Second)
			resp, err := client.GetSummaryRaw(cmd.Context(), &generated.GetSummaryRequestOptions{Query: &params})
			if err != nil {
				return fmt.Errorf("failed to connect to daemon: %w", err)
			}
			summary, err := session.DecodeDaemonResponse[reports.Summary](resp, "fetch summary")
			if err != nil {
				return err
			}

			if jsonOutput {
				enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "))
				return json.MarshalEncode(enc, summary)
			}

			// Cobra defaults Print methods to stderr. Use the same stream as the tables.
			cmd.SetOut(cmd.OutOrStdout())
			printSummary(cmd, summary)
			return nil
		},
	}

	cmd.Flags().BoolVar(&findings, "findings", false, "show version-bound finding outcomes")
	cmd.Flags().StringVar(&groupBy, "by", "", "group findings by severity, review-type, agent, model, arm, or member (default severity)")
	cmd.Flags().IntVar(&minSamples, "min-samples", reports.DefaultFindingMinSamples, "minimum labeled findings for displaying a rate")
	cmd.Flags().StringVar(&repoPath, "repo", "", "scope to a single repo (default: current repo)")
	cmd.Flags().StringVar(&branch, "branch", "", "scope to a single branch")
	cmd.Flags().StringVar(&since, "since", "7d", "time window (e.g. 24h, 7d, 30d)")
	cmd.Flags().BoolVar(&allRepos, "all", false, "show summary across all repos")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "structured output for scripting")
	cmd.MarkFlagsMutuallyExclusive("all", "repo")

	return cmd
}

func printSummary(cmd *cobra.Command, s reports.Summary) {
	repoLabel := s.RepoPath
	if repoLabel != "" {
		repoLabel = filepath.Base(repoLabel)
	} else {
		repoLabel = "all repos"
	}

	sinceLabel := formatSince(s.Since)
	header := fmt.Sprintf("Review Summary: %s", repoLabel)
	if s.Branch != "" {
		header += fmt.Sprintf(" (%s)", s.Branch)
	}
	header += fmt.Sprintf(" [last %s]", sinceLabel)
	cmd.Println(header)
	cmd.Println()

	// Overview
	cmd.Println("Overview")
	o := s.Overview
	cmd.Printf("  Total: %d | Done: %d | Failed: %d | Canceled: %d | Skipped: %d | Queued: %d | Running: %d\n",
		o.Total, o.Done+o.Applied+o.Rebased, o.Failed, o.Canceled, o.Skipped, o.Queued, o.Running)
	if o.Applied > 0 || o.Rebased > 0 {
		cmd.Printf("  Fix patches: %d applied, %d rebased\n", o.Applied, o.Rebased)
	}
	cmd.Println()

	// Verdicts
	if s.Verdicts.Total > 0 {
		cmd.Println("Verdicts")
		v := s.Verdicts
		cmd.Printf("  Pass: %d | Fail: %d | Pass rate: %.0f%%\n",
			v.Passed, v.Failed, v.PassRate*100)
		if v.Failed > 0 {
			cmd.Printf("  Addressed: %d of %d failures (%.0f%% resolution rate)\n",
				v.Addressed, v.Failed, v.ResolutionRate*100)
		}
		cmd.Println()
	}

	// Agent breakdown
	if len(s.Agents) > 0 {
		cmd.Println("Agent Breakdown")
		w := texttable.NewWriter(cmd.OutOrStdout())
		fmt.Fprintf(w, "  Agent\tJobs\tPass\tFail\tErrors\tPass Rate\tMedian\n")
		for _, a := range s.Agents {
			passRate := "-"
			if a.Passed+a.Failed > 0 {
				passRate = fmt.Sprintf("%.0f%%", a.PassRate*100)
			}
			median := "-"
			if a.MedianSecs > 0 {
				median = formatDuration(a.MedianSecs)
			}
			fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\t%s\t%s\n",
				a.Agent, a.Total, a.Passed, a.Failed, a.Errors, passRate, median)
		}
		w.Flush()
		cmd.Println()
	}

	// Duration stats
	if s.Duration.ReviewP50 > 0 {
		cmd.Println("Duration")
		cmd.Printf("  Review:  p50=%s  p90=%s  p99=%s\n",
			formatDuration(s.Duration.ReviewP50),
			formatDuration(s.Duration.ReviewP90),
			formatDuration(s.Duration.ReviewP99))
		cmd.Printf("  Queue:   p50=%s  p90=%s  p99=%s\n",
			formatDuration(s.Duration.QueueP50),
			formatDuration(s.Duration.QueueP90),
			formatDuration(s.Duration.QueueP99))
		cmd.Println()
	}

	// Job types
	if len(s.JobTypes) > 0 {
		cmd.Println("Job Types")
		for _, t := range s.JobTypes {
			line := fmt.Sprintf("  %-10s %d", t.Type, t.Count)
			if t.Applied > 0 || t.Rebased > 0 {
				line += fmt.Sprintf(" (applied: %d, rebased: %d)", t.Applied, t.Rebased)
			}
			cmd.Println(line)
		}
		cmd.Println()
	}

	// Per-repo breakdown (only when showing all repos)
	if len(s.Repos) > 0 {
		cmd.Println("Repos")
		labels := repoLabels(s.Repos)
		w := texttable.NewWriter(cmd.OutOrStdout())
		fmt.Fprintf(w, "  Repo\tJobs\tPass\tFail\tAddressed\n")
		for i, r := range s.Repos {
			fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\n",
				labels[i], r.Total, r.Passed, r.Failed, r.Addressed)
		}
		w.Flush()
		cmd.Println()
	}

	// Failures
	if s.Failures.Total > 0 {
		cmd.Println("Failures")
		cmd.Printf("  Total: %d | Retries: %d\n", s.Failures.Total, s.Failures.Retries)
		if len(s.Failures.Errors) > 0 {
			cmd.Println("  By category:")
			for _, cat := range sortedErrorCategories(s.Failures.Errors) {
				cmd.Printf("    %-12s %d\n", cat, s.Failures.Errors[cat])
			}
		}
		cmd.Println()
	}

	// Cost (windowed, like the rest of summary)
	if s.Cost.JobsTotal > 0 {
		cmd.Println("Cost")
		if s.Cost.Complete {
			cmd.Printf("  Approx: ~$%.2f\n", s.Cost.TotalUSD)
		} else {
			cmd.Printf("  Approx: ~$%.2f  (%d/%d jobs fully priced)\n",
				s.Cost.TotalUSD, s.Cost.JobsWithCost, s.Cost.JobsTotal)
		}
		cmd.Println()
	}

	if s.CI != nil && s.CI.TotalPanels > 0 {
		printCISummary(cmd, *s.CI)
	}

	if s.Findings != nil {
		printFindingSummary(cmd, s.Findings)
	}
	if s.Overview.Total == 0 && (s.CI == nil || s.CI.TotalPanels == 0) && s.Findings == nil {
		cmd.Println("No review data for this time window.")
	}
}

func printCISummary(cmd *cobra.Command, ci reports.CISummary) {
	cmd.Println("CI Run Health")
	cmd.Printf("  Panels: %d | Active: %d | Finalized: %d | Retired unposted: %d\n",
		ci.TotalPanels, ci.ActivePanels, ci.PostedPanels, ci.RetiredUnpostedPanels)
	for _, group := range []struct {
		label  string
		counts map[string]int
	}{
		{"Outcomes", ci.Outcomes}, {"Retirement reasons (all retired rows)", ci.RetiredByReason},
	} {
		if len(group.counts) == 0 {
			continue
		}
		cmd.Printf("  %s:\n", group.label)
		keys := make([]string, 0, len(group.counts))
		for key := range group.counts {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			cmd.Printf("    %s: %d\n", key, group.counts[key])
		}
	}
	cmd.Printf("  Runs per PR (%d PRs): p50=%.1f  p90=%.1f  max=%d\n",
		ci.DistinctPRs, ci.RunsPerPRP50, ci.RunsPerPRP90, ci.RunsPerPRMax)
	if ci.TurnaroundSamples == 0 {
		cmd.Println("  Turnaround: unavailable (0 samples)")
	} else {
		cmd.Printf("  Turnaround: p50=%s  p90=%s (%d samples)\n", formatDuration(ci.TurnaroundP50Secs), formatDuration(ci.TurnaroundP90Secs), ci.TurnaroundSamples)
	}
	cmd.Printf("  Total cost: %s\n", formatCICost(ci.Cost))
	cmd.Printf("  Retired unposted cost: %s\n", formatCICost(ci.RetiredUnpostedCost))
	if len(ci.PRs) > 0 {
		cmd.Println("  Per PR (recorded cost):")
		for _, pr := range ci.PRs {
			cmd.Printf("    %s#%d: %d runs (%d in busiest hour); %s\n", pr.GithubRepo, pr.PRNumber, pr.Runs, pr.PeakHourRuns, formatCICost(pr.Cost))
		}
	}
	cmd.Println()
}

func formatCICost(cost jobcost.CostAggregate) string {
	amount := "unavailable"
	if cost.HasUsableSpend() {
		amount = fmt.Sprintf("$%.2f", cost.TotalUSD)
	}
	return fmt.Sprintf("%s (%d/%d eligible jobs priced)", amount, cost.JobsWithCost, cost.JobsTotal)
}

// repoLabels returns display labels for repos, disambiguating duplicate names
// by prepending parent directory components until all labels are unique.
func repoLabels(repos []reports.RepoSummary) []string {
	labels := make([]string, len(repos))
	// Track how many path components each label uses (1 = basename only)
	depth := make([]int, len(repos))
	for i, r := range repos {
		labels[i] = r.Name
		if labels[i] == "" {
			labels[i] = filepath.Base(r.Path)
		}
		depth[i] = 1
	}

	for {
		seen := make(map[string][]int)
		for i, l := range labels {
			seen[l] = append(seen[l], i)
		}

		progress := false
		for _, indices := range seen {
			if len(indices) < 2 {
				continue
			}
			for _, i := range indices {
				parts := splitPath(repos[i].Path)
				depth[i]++
				if depth[i] > len(parts) {
					// Fall back to full path (includes volume/root)
					if labels[i] != repos[i].Path {
						labels[i] = repos[i].Path
						progress = true
					}
					continue
				}
				prefix := filepath.Join(parts[len(parts)-depth[i] : len(parts)-depth[i]+1]...)
				labels[i] = prefix + "/" + labels[i]
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	return labels
}

// splitPath splits a cleaned path into its components.
func splitPath(p string) []string {
	p = filepath.Clean(p)
	var parts []string
	for {
		dir, base := filepath.Dir(p), filepath.Base(p)
		if dir == p {
			break
		}
		parts = append([]string{base}, parts...)
		p = dir
	}
	return parts
}

// sortedErrorCategories returns error category keys in deterministic order.
func sortedErrorCategories(errors map[string]int) []string {
	keys := make([]string, 0, len(errors))
	for k := range errors {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if errors[a] != errors[b] {
			return cmp.Compare(errors[b], errors[a]) // descending
		}
		return cmp.Compare(a, b)
	})
	return keys
}

// formatDuration formats seconds into a human-readable string.
func formatDuration(secs float64) string {
	d := time.Duration(secs * float64(time.Second))
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", secs)
	}
	if d < time.Hour {
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fh", d.Hours())
}

// formatSince returns a human-friendly label for how long ago the since time was.
func formatSince(since time.Time) string {
	d := time.Since(since)
	hours := d.Hours()
	if hours < 48 {
		return fmt.Sprintf("%.0fh", hours)
	}
	days := hours / 24
	if days < 14 {
		return fmt.Sprintf("%.0fd", days)
	}
	return fmt.Sprintf("%.0fw", days/7)
}

type findingCountPart struct {
	count int
	label string
}

func nonZeroFindingCounts(items []findingCountPart) []string {
	var parts []string
	for _, item := range items {
		if item.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", item.count, item.label))
		}
	}
	return parts
}

// printFindingSummary keeps unavailable rates separate from raw counts.
func printFindingSummary(cmd *cobra.Command, f *reports.FindingStats) {
	cmd.Printf("Finding outcomes by %s (as of %s)\n", f.GroupBy, f.AsOf.UTC().Format(time.RFC3339))
	labeled := fmt.Sprintf("%d/%d", f.Total.Labeled, f.Total.Findings)
	if f.EligibleFindings != f.Total.Findings {
		labeled += fmt.Sprintf(" (%d/%d rebuttal-eligible)", f.Total.Labeled, f.EligibleFindings)
	}
	cmd.Printf("  Structured reviews: %d/%d | Labeled findings: %s\n", f.StructuredReviews, f.LogicalReviews, labeled)
	if parts := nonZeroFindingCounts([]findingCountPart{
		{f.MissingDocuments, "missing"},
		{f.InvalidDocuments, "invalid"},
		{f.LegacyDocuments, "legacy"},
		{f.UnableDocuments, "unable to review"},
	}); len(parts) > 0 {
		cmd.Printf("  Documents unavailable: %s\n", strings.Join(parts, ", "))
	}
	if parts := nonZeroFindingCounts([]findingCountPart{
		{f.Rebuttals.Valid, "valid"},
		{f.Rebuttals.Unbound, "unbound"},
		{f.Rebuttals.Stale, "stale"},
		{f.Rebuttals.Ambiguous, "unmatched/ambiguous"},
		{f.Rebuttals.Invalid, "invalid"},
		{f.Rebuttals.Ineligible, "ineligible"},
	}); len(parts) > 0 {
		cmd.Printf("  Rebuttals: %s\n", strings.Join(parts, ", "))
	}
	if k := f.Kata; k != nil && k.Eligible > 0 {
		state := k.State
		if state == "" {
			state = "unavailable"
		}
		cmd.Printf("  Kata replies (%s): %d/%d mapped, %d/%d readable | labeled: %d | explicit reasons: %d/%d refutes\n",
			state, k.Mapped, k.Eligible, k.Readable, k.Eligible, k.Labeled, k.ExplicitReasons, k.Refutes)
		if parts := nonZeroFindingCounts([]findingCountPart{
			{k.Unmapped, "unmapped"},
			{k.Unavailable, "unavailable"},
			{k.Incomplete, "incomplete"},
			{k.Stale, "stale"},
			{k.Invalid, "invalid"},
			{k.Conflicting, "conflicting"},
			{k.Excluded, "superseded"},
			{k.Edited, "edited"},
		}); len(parts) > 0 {
			cmd.Printf("  Kata evidence: %s\n", strings.Join(parts, ", "))
		}
		switch state {
		case "unavailable":
			cmd.Println("  Kata replies unavailable; displayed outcomes use local rebuttal assessments only.")
		case "partial":
			cmd.Println("  Some Kata replies were unavailable; affected findings fall back to local rebuttal assessments.")
		}
	}
	if rr := f.Total.RefuteReasons; f.Total.Refuted > 0 || rr.Invalid > 0 || rr.Conflicting > 0 {
		cmd.Printf("  Refutes: false-positive: %d | spurious: %d | risk-accepted: %d | unspecified: %d\n",
			rr.FalsePositive, rr.Spurious, rr.RiskAccepted, rr.Unspecified)
		if parts := nonZeroFindingCounts([]findingCountPart{
			{rr.Absent, "absent"},
			{rr.Invalid, "invalid"},
			{rr.Conflicting, "conflicting"},
		}); len(parts) > 0 {
			cmd.Printf("  Refute reason coverage: %s\n", strings.Join(parts, ", "))
		}
	}
	if f.Cost.JobsTotal > 0 {
		// The total covers every logical review, including clean ones that
		// produce no severity row, so it stays visible when the table is empty.
		spend := "unavailable"
		if f.Cost.HasUsableSpend() {
			spend = formatFindingSpend(f.Cost, f.Cost.TotalUSD)
		}
		if f.Cost.Complete || !f.Cost.HasUsableSpend() {
			// Partial lower bounds already carry their coverage.
			spend += fmt.Sprintf(" (%d/%d priced)", f.Cost.JobsWithCost, f.Cost.JobsTotal)
		}
		cmd.Printf("  Total retained spend: %s (completed reviews only)\n", spend)
	}
	if f.Members != nil {
		printMemberFindingSummary(cmd, f.Members)
		return
	}
	if len(f.Rows) == 0 {
		cmd.Println()
		return
	}
	showSpend := false
	for _, r := range f.Rows {
		if r.Cost.HasUsableSpend() {
			showSpend = true
			break
		}
	}
	showRefuteReasons := f.Total.Refuted > 0
	for _, r := range f.Rows {
		if r.Refuted > 0 {
			showRefuteReasons = true
			break
		}
	}
	w := texttable.NewWriter(cmd.OutOrStdout())
	fmt.Fprint(w, "  Group\tFindings\tLabeled\tConfirmed\tRefuted\tSuperseded\tUnlabeled")
	if showRefuteReasons {
		fmt.Fprint(w, "\tFalse-positive\tSpurious\tRisk-accepted\tUnspecified")
	}
	fmt.Fprint(w, "\tConfirmed%\tResolution")
	if showSpend {
		fmt.Fprint(w, "\tRetained spend\tCost/confirmed")
	}
	fmt.Fprintln(w)
	for _, r := range f.Rows {
		rate := "-"
		if r.RateState == "below_minimum" {
			rate = fmt.Sprintf("n<%d", f.MinSamples)
		} else if r.ConfirmedRate != nil {
			rate = fmt.Sprintf("%.0f%%", 100**r.ConfirmedRate)
		}
		resolution := fmt.Sprintf("%d/%d", r.ClosedReviews, r.FailingReviews)
		if r.ResolutionRate != nil {
			resolution += fmt.Sprintf(" (%.0f%%)", 100**r.ResolutionRate)
		}
		key := r.Key
		if key == "" {
			key = "(unspecified)"
		}
		fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\t%d\t%d", key, r.Findings, r.Labeled, r.Confirmed, r.Refuted, r.Superseded, r.Unlabeled)
		if showRefuteReasons {
			fmt.Fprintf(w, "\t%d\t%d\t%d\t%d", r.RefuteReasons.FalsePositive, r.RefuteReasons.Spurious, r.RefuteReasons.RiskAccepted, r.RefuteReasons.Unspecified)
		}
		fmt.Fprintf(w, "\t%s\t%s", rate, resolution)
		if showSpend {
			spend, per := "-", "-"
			if r.Cost.HasUsableSpend() {
				spend = formatFindingSpend(r.Cost, r.Cost.TotalUSD)
				if r.CostPerConfirmed != nil {
					per = formatFindingSpend(r.Cost, *r.CostPerConfirmed)
				}
			}
			fmt.Fprintf(w, "\t%s\t%s", spend, per)
		}
		fmt.Fprintln(w)
	}
	_ = w.Flush()
	if f.GroupBy == "severity" {
		counted := "resolution counts"
		if showSpend {
			counted = "resolution and spend count"
		}
		cmd.Printf("  A review can appear in several severity cells; each review's %s once per cell, so cells do not add up to the total.\n", counted)
	}
	cmd.Println()
}

func formatFindingSpend(cost jobcost.CostAggregate, amount float64) string {
	if cost.Complete {
		return fmt.Sprintf("~$%.2f", amount)
	}
	return fmt.Sprintf("≥$%.2f (%d/%d priced)", amount, cost.JobsWithCost, cost.JobsTotal)
}

func memberRepoLabels(rows []reports.MemberStatsRow) ([]string, bool) {
	seen := map[string]int{}
	var distinct []reports.RepoSummary
	for _, row := range rows {
		if _, ok := seen[row.RepoPath]; !ok {
			seen[row.RepoPath] = len(distinct)
			distinct = append(distinct, reports.RepoSummary{Path: row.RepoPath})
		}
	}
	if len(distinct) <= 1 {
		return nil, false
	}
	short := repoLabels(distinct)
	labels := make([]string, len(rows))
	for i, row := range rows {
		labels[i] = short[seen[row.RepoPath]]
	}
	return labels, true
}

func printMemberFindingSummary(cmd *cobra.Command, stats *reports.MemberStats) {
	cmd.Println("Panel member contribution")
	if stats.SkippedPanelRuns > 0 {
		cmd.Printf("  Excluded %d panel run(s) from attribution and member spend (source attribution unavailable).\n", stats.SkippedPanelRuns)
	}
	if len(stats.Rows) == 0 {
		cmd.Println("  No panel member runs in this window.")
		cmd.Println()
		return
	}
	labels, showRepo := memberRepoLabels(stats.Rows)
	showSpend := false
	for _, row := range stats.Rows {
		if row.Cost.HasUsableSpend() {
			showSpend = true
			break
		}
	}
	w := texttable.NewWriter(cmd.OutOrStdout())
	if showRepo {
		fmt.Fprint(w, "  Repo\tPanel\tMember\tRuns\tAttributed\tStructured\tSkipped\tRaised\tCited\tAgreed\tSolo")
	} else {
		fmt.Fprint(w, "  Panel\tMember\tRuns\tAttributed\tStructured\tSkipped\tRaised\tCited\tAgreed\tSolo")
	}
	if showSpend {
		fmt.Fprint(w, "\tMember spend\tCost/cited")
	}
	fmt.Fprintln(w)
	for i, row := range stats.Rows {
		panel := row.PanelName
		if panel == "" {
			panel = "(unnamed)"
		}
		member := row.MemberName
		if member == "" {
			member = "(unnamed)"
		}
		if showRepo {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d",
				labels[i], panel, member, row.Runs, row.AttributedRuns, row.StructuredRuns, row.SkippedRuns, row.FindingsRaised, row.Cited, row.Agreed, row.Solo)
		} else {
			fmt.Fprintf(w, "  %s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d",
				panel, member, row.Runs, row.AttributedRuns, row.StructuredRuns, row.SkippedRuns, row.FindingsRaised, row.Cited, row.Agreed, row.Solo)
		}
		if showSpend {
			spend, per := "-", "-"
			if row.Cost.HasUsableSpend() {
				spend = formatFindingSpend(row.Cost, row.Cost.TotalUSD)
				if row.CostPerCited != nil {
					per = formatFindingSpend(row.Cost, *row.CostPerCited)
				}
			}
			fmt.Fprintf(w, "\t%s\t%s", spend, per)
		}
		fmt.Fprintln(w)
	}
	_ = w.Flush()
	cmd.Println("  Cited/Agreed count synthesis citations (volume, not confirmed outcomes); multi-member findings count under each citing member.")
	cmd.Println()
}

func reportNoArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return &cli.ExitError{
		Code: 2, Kind: "usage",
		Cause: fmt.Errorf("%s takes no positional arguments", cmd.CommandPath()),
		Hint:  "use --repo <path> to select a repository",
	}
}
