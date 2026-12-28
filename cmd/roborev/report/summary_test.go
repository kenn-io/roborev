package report

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRepoLabels(t *testing.T) {
	tests := []struct {
		name  string
		repos []reports.RepoSummary
		want  []string
	}{
		{
			name: "unique basenames",
			repos: []reports.RepoSummary{
				{Path: "/home/user/project-a"},
				{Path: "/home/user/project-b"},
			},
			want: []string{"project-a", "project-b"},
		},
		{
			name: "duplicate basenames different parents",
			repos: []reports.RepoSummary{
				{Path: "/home/user/code/roborev"},
				{Path: "/home/user/worktrees/roborev"},
			},
			want: []string{"code/roborev", "worktrees/roborev"},
		},
		{
			name: "duplicate basenames same parent",
			repos: []reports.RepoSummary{
				{Path: "/a/worktrees/roborev"},
				{Path: "/b/worktrees/roborev"},
			},
			want: []string{"a/worktrees/roborev", "b/worktrees/roborev"},
		},
		{
			name: "uses Name field when set",
			repos: []reports.RepoSummary{
				{Name: "my-repo", Path: "/home/user/my-repo"},
				{Path: "/home/user/other-repo"},
			},
			want: []string{"my-repo", "other-repo"},
		},
		{
			name: "duplicate custom names preserved with path context",
			repos: []reports.RepoSummary{
				{Name: "app", Path: "/home/alice/src/app"},
				{Name: "app", Path: "/home/bob/src/app"},
			},
			want: []string{"alice/src/app", "bob/src/app"},
		},
		{
			name: "single repo",
			repos: []reports.RepoSummary{
				{Path: "/home/user/project"},
			},
			want: []string{"project"},
		},
		{
			name: "three duplicates with shared parents",
			repos: []reports.RepoSummary{
				{Path: "/x/a/repo"},
				{Path: "/y/a/repo"},
				{Path: "/z/b/repo"},
			},
			want: []string{"x/a/repo", "y/a/repo", "b/repo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := repoLabels(tt.repos)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSplitPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want []string
	}{
		{"unix absolute", "/home/user/project", []string{"home", "user", "project"}},
		{"unix root child", "/project", []string{"project"}},
		{"relative", "a/b/c", []string{"a", "b", "c"}},
		{"single component", "project", []string{"project"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitPath(tt.path)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSplitPath_Windows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}
	tests := []struct {
		name string
		path string
		want []string
	}{
		{"drive root", `C:\Users\alice\repo`, []string{"Users", "alice", "repo"}},
		{"drive root child", `D:\repo`, []string{"repo"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitPath(tt.path)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRepoLabels_Windows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}
	// Repos that differ only by drive letter — splitPath drops the volume,
	// so disambiguation must fall back to full paths.
	repos := []reports.RepoSummary{
		{Path: `C:\work\repo`},
		{Path: `D:\work\repo`},
	}
	got := repoLabels(repos)
	assert.Equal(t, []string{`C:\work\repo`, `D:\work\repo`}, got)
}

func TestSummaryFindingValidationBeforeDaemon(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Empty(t, r.URL.Path, "unexpected daemon request")
	}))
	defer server.Close()
	clitest.PatchServerAddr(t, server.URL)
	old := lifecycle.ParsedServerEndpoint
	lifecycle.ParsedServerEndpoint = nil
	t.Cleanup(func() { lifecycle.ParsedServerEndpoint = old })
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--by", "agent"}, "require --findings"},
		{[]string{"--min-samples", "5"}, "require --findings"},
		{[]string{"--findings", "--by", "unknown"}, "invalid findings grouping"},
		{[]string{"--findings", "--min-samples", "-1"}, "positive integer"},
		{[]string{"--findings", "--min-samples", "0"}, "positive integer"},
	} {
		cmd := SummaryCmd()
		cmd.SetArgs(tc.args)
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), tc.want)
		assert.Zero(t, requests.Load())
	}
}

func TestPrintFindingSummary(t *testing.T) {
	cmd := SummaryCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	f := reports.FindingStats{
		GroupBy:           "severity",
		MinSamples:        5,
		LogicalReviews:    3,
		StructuredReviews: 2,
		MissingDocuments:  1,
		EligibleFindings:  3,
		Rebuttals:         reports.RebuttalCoverage{Valid: 2, Invalid: 1},
		Total:             reports.FindingOutcomeCounts{Findings: 4, Labeled: 2, Confirmed: 1, Refuted: 1, Unlabeled: 2, FailingReviews: 1, ClosedReviews: 1},
		Cost:              jobcost.CostAggregate{TotalUSD: 3, JobsTotal: 2, JobsWithCost: 1},
		Rows: []reports.FindingStatsRow{{
			Key: "high", Reviews: 2, StructuredReviews: 2, Findings: 4, Labeled: 2, Confirmed: 1, Refuted: 1, Unlabeled: 2,
			RateState: "below_minimum", FailingReviews: 1, ClosedReviews: 1,
			Cost:             jobcost.CostAggregate{TotalUSD: 3, JobsTotal: 2, JobsWithCost: 1},
			CostPerConfirmed: new(3.0),
		}},
	}
	printSummary(cmd, reports.Summary{CI: &reports.CISummary{TotalPanels: 1}, Findings: &f})
	assert.Contains(t, out.String(), "CI Run Health")
	assert.NotContains(t, out.String(), "No review data")
	assert.Contains(t, out.String(), "Labeled findings: 2/4 (2/3 rebuttal-eligible)\n")
	assert.Contains(t, out.String(), "Documents unavailable: 1 missing\n")
	assert.Contains(t, out.String(), "Rebuttals: 2 valid, 1 invalid\n")
	assert.NotContains(t, out.String(), "0 unbound")
	assert.Contains(t, out.String(), "2/3")
	assert.Contains(t, out.String(), "Confirmed%")
	assert.Contains(t, out.String(), "Cost/confirmed")
	assert.Contains(t, out.String(), "n<5")
	assert.Contains(t, out.String(), "1/1")
	assert.Contains(t, out.String(), "≥$3.00 (1/2 priced)")
	out.Reset()
	f.Rows[0].Cost.JobsWithCost = 0
	f.Cost.JobsWithCost = 0
	printFindingSummary(cmd, &f)
	assert.Equal(t, 3, strings.Count(out.String(), "≥$3.00 (0/2 priced)"), "total, cell spend and cost per confirmed are lower bounds")
	out.Reset()
	f.Rows[0].Cost.TotalUSD = 0
	f.Cost.TotalUSD = 0
	f.Rows[0].CostPerConfirmed = nil
	f.MissingDocuments = 0
	f.Rebuttals = reports.RebuttalCoverage{}
	f.EligibleFindings = 4
	printFindingSummary(cmd, &f)
	assert.NotContains(t, out.String(), "Retained spend")
	assert.NotContains(t, out.String(), "Cost/confirmed")
	assert.NotContains(t, out.String(), "Documents unavailable:")
	assert.NotContains(t, out.String(), "Rebuttals:")
	assert.NotContains(t, out.String(), "rebuttal-eligible")
}

func TestPrintFindingSummaryCleanReviewSpend(t *testing.T) {
	assert := assert.New(t)
	cmd := SummaryCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	f := reports.FindingStats{
		GroupBy:           "severity",
		MinSamples:        5,
		LogicalReviews:    1,
		StructuredReviews: 1,
		Cost:              jobcost.CostAggregate{TotalUSD: 2, JobsTotal: 1},
	}
	printFindingSummary(cmd, &f)
	assert.Contains(out.String(), "Total retained spend: ≥$2.00 (0/1 priced) (completed reviews only)")
	assert.NotContains(out.String(), "Group")
	out.Reset()
	f.Cost = jobcost.CostAggregate{TotalUSD: 2, JobsTotal: 1, JobsWithCost: 1, Complete: true}
	printFindingSummary(cmd, &f)
	assert.Contains(out.String(), "Total retained spend: ~$2.00 (1/1 priced) (completed reviews only)")
	out.Reset()
	f.Cost = jobcost.CostAggregate{JobsTotal: 1}
	printFindingSummary(cmd, &f)
	assert.Contains(out.String(), "Total retained spend: unavailable (0/1 priced) (completed reviews only)")
}

func TestPrintFindingSummaryOverlapNote(t *testing.T) {
	for _, group := range []string{"severity", "arm"} {
		cmd := SummaryCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		printFindingSummary(cmd, &reports.FindingStats{GroupBy: group, LogicalReviews: 1, Rows: []reports.FindingStatsRow{{Key: "a", Reviews: 1}}})
		if group == "severity" {
			assert.Contains(t, out.String(), "several severity cells; each review's resolution counts once per cell", group)
		} else {
			assert.NotContains(t, out.String(), "once per cell", group)
		}
	}
}

func TestSummaryFindingRequest(t *testing.T) {
	queries := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			assert.NoError(t, json.MarshalWrite(w, daemonapi.PingInfo{OK: true, Service: "roborev"}))
			return
		}
		assert.Equal(t, "/api/summary", r.URL.Path)
		queries <- r.URL.RawQuery
		assert.NoError(t, json.MarshalWrite(w, reports.Summary{Findings: &reports.FindingStats{GroupBy: "agent", MinSamples: 2}}))
	}))
	defer server.Close()
	clitest.PatchServerAddr(t, server.URL)
	old := lifecycle.ParsedServerEndpoint
	lifecycle.ParsedServerEndpoint = nil
	t.Cleanup(func() { lifecycle.ParsedServerEndpoint = old })
	cmd := SummaryCmd()
	cmd.SetArgs([]string{"--all", "--findings", "--by", "agent", "--min-samples", "2"})
	out, stderr := clitest.CaptureStdoutStderr(t, func() { require.NoError(t, cmd.Execute()) })
	assert.Empty(t, stderr)
	assert.Contains(t, out, "Overview")
	query := <-queries
	assert.Contains(t, query, "findings=true")
	assert.Contains(t, query, "by=agent")
	assert.Contains(t, query, "min_samples=2")
	assert.Contains(t, out, "Finding outcomes by agent")

	cmd = SummaryCmd()
	cmd.SetOut(new(bytes.Buffer))
	cmd.SetArgs([]string{"--all", "--findings"})
	require.NoError(t, cmd.Execute())
	query = <-queries
	assert.Contains(t, query, "findings=true")
	assert.NotContains(t, query, "by=")
}

func TestPrintMemberFindingSummary(t *testing.T) {
	assert := assert.New(t)
	cmd := SummaryCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)

	// Single repo: omit Repo column; show spend + lower bound + skipped panel note.
	single := &reports.FindingStats{
		GroupBy:           "member",
		LogicalReviews:    2,
		StructuredReviews: 2,
		Members: &reports.MemberStats{
			SkippedPanelRuns: 1,
			Rows: []reports.MemberStatsRow{{
				RepoPath: "/synthetic/alpha", PanelName: "careful", MemberName: "correctness",
				Runs: 2, AttributedRuns: 1, SkippedRuns: 1, StructuredRuns: 1, FindingsRaised: 3,
				Cited: 2, Agreed: 1, Solo: 1,
				Cost:         jobcost.CostAggregate{TotalUSD: 1.50, JobsTotal: 2, JobsWithCost: 1},
				CostPerCited: new(0.75),
			}},
		},
	}
	printFindingSummary(cmd, single)
	text := out.String()
	assert.Contains(text, "Panel member contribution")
	assert.Contains(text, "Excluded 1 panel run(s)")
	assert.NotContains(text, "  Repo\t")
	assert.NotContains(text, "alpha")
	assert.Contains(text, "careful")
	assert.Contains(text, "correctness")
	assert.Contains(text, "≥$1.50 (1/2 priced)")
	assert.Contains(text, "≥$0.75 (1/2 priced)")
	assert.Contains(text, "volume, not confirmed outcomes")

	// Multi-repo without usable spend: show disambiguated Repo column, omit spend columns.
	out.Reset()
	multi := &reports.FindingStats{
		GroupBy: "member",
		Members: &reports.MemberStats{
			Rows: []reports.MemberStatsRow{
				{RepoPath: "/synthetic/team-a/app", PanelName: "p", MemberName: "m", Runs: 1, AttributedRuns: 1},
				{RepoPath: "/synthetic/team-b/app", PanelName: "p", MemberName: "m", Runs: 1, AttributedRuns: 1},
			},
		},
	}
	printFindingSummary(cmd, multi)
	text = out.String()
	assert.Contains(text, "team-a/app")
	assert.Contains(text, "team-b/app")
	assert.NotContains(text, "Member spend")
	assert.NotContains(text, "Cost/cited")
}

func TestPrintFindingSummaryRefuteReasons(t *testing.T) {
	cmd := SummaryCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	reasons := reports.RefuteReasonCounts{FalsePositive: 1, Spurious: 2, RiskAccepted: 3, Unspecified: 4, Absent: 3, Conflicting: 1}
	f := reports.FindingStats{
		GroupBy: "severity",
		Kata:    &reports.FindingKataCoverage{State: "available", Eligible: 10, Mapped: 8, Readable: 8, Labeled: 6, Refutes: 6, ExplicitReasons: 6, Unmapped: 2},
		Total:   reports.FindingOutcomeCounts{Findings: 10, Labeled: 10, Refuted: 10, RefuteReasons: reasons},
		Rows:    []reports.FindingStatsRow{{Key: "high", Findings: 10, Labeled: 10, Refuted: 10, RefuteReasons: reasons}},
	}
	printFindingSummary(cmd, &f)
	text := out.String()
	assert.Contains(t, text, "Kata replies (available): 8/10 mapped, 8/10 readable | labeled: 6 | explicit reasons: 6/6 refutes")
	assert.Contains(t, text, "Kata evidence: 2 unmapped")
	assert.Contains(t, text, "Refutes: false-positive: 1 | spurious: 2 | risk-accepted: 3 | unspecified: 4")
	assert.Contains(t, text, "Refute reason coverage: 3 absent, 1 conflicting")
	assert.Contains(t, text, "False-positive")
	assert.Contains(t, text, "Risk-accepted")

	// When Kata reads all time out or turn stale/incomplete, show unavailable
	// coverage, retain anomaly counts, and explain local rebuttal fallback.
	out.Reset()
	printFindingSummary(cmd, &reports.FindingStats{
		GroupBy: "severity",
		Kata: &reports.FindingKataCoverage{
			State: "unavailable", Eligible: 5, Unavailable: 5, Incomplete: 2, Stale: 1,
		},
		Total: reports.FindingOutcomeCounts{Findings: 5, Unlabeled: 5},
		Rows:  []reports.FindingStatsRow{{Key: "high", Findings: 5, Unlabeled: 5}},
	})
	unavailText := out.String()
	assert.Contains(t, unavailText, "Kata replies (unavailable): 0/5 mapped, 0/5 readable | labeled: 0 | explicit reasons: 0/0 refutes")
	assert.Contains(t, unavailText, "Kata evidence: 5 unavailable, 2 incomplete, 1 stale")
	assert.Contains(t, unavailText, "Kata replies unavailable; displayed outcomes use local rebuttal assessments only.")

	// Partial Kata coverage notes fallback for affected findings.
	out.Reset()
	printFindingSummary(cmd, &reports.FindingStats{
		GroupBy: "severity",
		Kata: &reports.FindingKataCoverage{
			State: "partial", Eligible: 4, Mapped: 2, Readable: 2, Unavailable: 2, Stale: 2,
		},
		Total: reports.FindingOutcomeCounts{Findings: 4, Unlabeled: 4},
		Rows:  []reports.FindingStatsRow{{Key: "medium", Findings: 4, Unlabeled: 4}},
	})
	partialText := out.String()
	assert.Contains(t, partialText, "Kata replies (partial): 2/4 mapped, 2/4 readable")
	assert.Contains(t, partialText, "Kata evidence: 2 unavailable, 2 stale")
	assert.Contains(t, partialText, "Some Kata replies were unavailable; affected findings fall back to local rebuttal assessments.")

	// When Kata is disabled (Kata == nil) and no findings are refuted, omit Kata lines and refute columns.
	out.Reset()
	printFindingSummary(cmd, &reports.FindingStats{
		GroupBy: "severity",
		Total:   reports.FindingOutcomeCounts{Findings: 2, Unlabeled: 2},
		Rows:    []reports.FindingStatsRow{{Key: "low", Findings: 2, Unlabeled: 2}},
	})
	assert.NotContains(t, out.String(), "Refutes:")
	assert.NotContains(t, out.String(), "False-positive")
	assert.NotContains(t, out.String(), "Kata replies")
}

func TestPrintSummaryOverview(t *testing.T) {
	cmd := SummaryCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	printSummary(cmd, reports.Summary{
		Overview: reports.OverviewStats{
			Total: 21, Done: 1, Failed: 2, Canceled: 3, Skipped: 4, Queued: 5, Running: 6,
		},
		Cost: jobcost.CostAggregate{JobsTotal: 1, TotalUSD: 0.25},
	})
	assert.Contains(t, out.String(),
		"Total: 21 | Done: 1 | Failed: 2 | Canceled: 3 | Skipped: 4 | Queued: 5 | Running: 6\n")
	assert.Contains(t, out.String(), "Approx: ~$0.25  (0/1 jobs fully priced)")
}

func TestReportCheckoutScope(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	t.Chdir(repo.Dir)
	queries := make(chan url.Values, 1)
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/repos/detail" {
			testutil.RegisteredPath(repo.Dir, repo.Dir)(w, r)
			return
		}
		queries <- r.URL.Query()
		clitest.WriteJSON(w, struct{}{})
	}))
	for _, report := range []func() *cobra.Command{SummaryCmd, CostCmd} {
		for _, args := range [][]string{{}, {"--repo", repo.Dir}} {
			cmd := report()
			cmd.SetArgs(args)
			cmd.SetOut(&bytes.Buffer{})
			require.NoError(t, cmd.Execute())
			q := <-queries
			assert.NotEmpty(t, q.Get("repo"))
			if len(args) == 0 {
				assert.Equal(t, "true", q.Get("shared_history"))
			} else {
				assert.NotContains(t, q, "shared_history")
			}
		}
	}
}
