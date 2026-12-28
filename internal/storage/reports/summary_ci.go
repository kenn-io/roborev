package reports

import (
	"cmp"
	"database/sql"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/storage/jobcost"
)

// CISummary describes panels created in the selected summary window.
// ActivePanels + PostedPanels + RetiredUnpostedPanels equals TotalPanels.
// PostedPanels means finalized (posted_at is set), including abandoned runs
// finalized without a review comment. RetiredByReason counts all retired rows,
// including finalized rows later retired to release rerun ownership.
type CISummary struct {
	TotalPanels           int `json:"total_panels"`
	ActivePanels          int `json:"active_panels"`
	PostedPanels          int `json:"posted_panels"`
	RetiredUnpostedPanels int `json:"retired_unposted_panels"`
	// ClosedBeforePost counts retired, unposted rows with reason closed_pr.
	// Its denominator is TotalPanels, including active and unknown-history rows.
	ClosedBeforePost int            `json:"closed_before_post"`
	Outcomes         map[string]int `json:"outcomes"`
	RetiredByReason  map[string]int `json:"retired_by_reason"`
	DistinctPRs      int            `json:"distinct_prs"`
	RunsPerPRP50     float64        `json:"runs_per_pr_p50"`
	RunsPerPRP90     float64        `json:"runs_per_pr_p90"`
	RunsPerPRMax     int            `json:"runs_per_pr_max"`
	PRs              []CIPRSummary  `json:"prs"`
	// Zero TurnaroundSamples makes the turnaround percentiles unavailable.
	TurnaroundSamples   int                   `json:"turnaround_samples"`
	TurnaroundP50Secs   float64               `json:"turnaround_p50_secs"`
	TurnaroundP90Secs   float64               `json:"turnaround_p90_secs"`
	Cost                jobcost.CostAggregate `json:"cost"`
	RetiredUnpostedCost jobcost.CostAggregate `json:"retired_unposted_cost"`
}

// CIPRSummary counts runs and recorded cost for one repository-scoped PR.
// PRs are ordered by descending Runs, then GithubRepo and PRNumber.
// PeakHourRuns is the most runs created within any one hour of each other.
// Cost is unavailable only when no spend is recorded and no jobs are fully priced.
type CIPRSummary struct {
	GithubRepo   string                `json:"github_repo"`
	PRNumber     int                   `json:"pr_number"`
	Runs         int                   `json:"runs"`
	PeakHourRuns int                   `json:"peak_hour_runs"`
	Cost         jobcost.CostAggregate `json:"cost"`
}

// ciPeakWindowSecs is the span PeakHourRuns counts runs within.
const ciPeakWindowSecs = 3600

type ciSummaryPanel struct {
	githubRepo            string
	prNumber              int
	posted, retired       bool
	outcome, retireReason string
	createdAt             sql.NullInt64 // Unix seconds
	turnaround            sql.NullFloat64
	cost                  jobcost.CostAggregate
}

// summaryCI aggregates jobs per panel before joining them to the panel cohort.
// No job timestamp predicate applies: panel creation time owns this scope.
func summaryCI(q storage.Querier, opts SummaryOptions) (*CISummary, error) {
	conditions := []string{"datetime(cp.created_at) >= datetime(?)"}
	args := []any{opts.Since.UTC().Format("2006-01-02 15:04:05")}
	if opts.RepoPath != "" {
		clause, values := opts.repoFilter()
		conditions = append(conditions, clause)
		args = append(args, values...)
	}
	if opts.Branch != "" {
		conditions = append(conditions, "j.branch = ?")
		args = append(args, opts.Branch)
	}
	rows, err := q.Query(`WITH selected AS (
  SELECT cp.* FROM ci_pr_panels cp
  LEFT JOIN review_jobs j ON j.id = cp.synthesis_job_id
  LEFT JOIN repos r ON r.id = j.repo_id
  WHERE `+strings.Join(conditions, " AND ")+`
 ), costs AS (
  SELECT j.panel_run_uuid,
   SUM(CASE WHEN `+jobcost.AggregateEligible+` THEN 1 ELSE 0 END) AS eligible,
   SUM(CASE WHEN `+storage.CostEligible+` AND j.attempt_dropped = 0 AND `+jobcost.CostComplete+` THEN 1 ELSE 0 END) AS priced,
   SUM(CASE WHEN `+storage.CostEligible+` AND `+storage.HasCost+` THEN json_extract(j.token_usage, '$.cost_usd') ELSE 0 END) AS usd
  FROM review_jobs j
  WHERE j.panel_run_uuid IN (SELECT panel_run_uuid FROM selected)
  GROUP BY j.panel_run_uuid
 )
 SELECT cp.github_repo, cp.pr_number, cp.posted_at IS NOT NULL, cp.retired_at IS NOT NULL,
  COALESCE(cp.outcome,'unknown'), COALESCE(cp.retire_reason,'unknown'),
  CAST(strftime('%s', cp.created_at) AS INTEGER),
  (julianday(cp.posted_at) - julianday(cp.first_attempt_at)) * 86400,
  COALESCE(c.eligible,0), COALESCE(c.priced,0), COALESCE(c.usd,0)
 FROM selected cp LEFT JOIN costs c ON c.panel_run_uuid = cp.panel_run_uuid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var panels []ciSummaryPanel
	for rows.Next() {
		var p ciSummaryPanel
		if err := rows.Scan(&p.githubRepo, &p.prNumber, &p.posted, &p.retired, &p.outcome, &p.retireReason, &p.createdAt, &p.turnaround, &p.cost.JobsTotal, &p.cost.JobsWithCost, &p.cost.TotalUSD); err != nil {
			return nil, err
		}
		panels = append(panels, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return aggregateCIPanels(panels), nil
}

func aggregateCIPanels(panels []ciSummaryPanel) *CISummary {
	if len(panels) == 0 {
		return nil
	}
	s := &CISummary{TotalPanels: len(panels), Outcomes: map[string]int{}, RetiredByReason: map[string]int{}, PRs: []CIPRSummary{}}
	type prKey struct {
		repo   string
		number int
	}
	prs := map[prKey]*CIPRSummary{}
	created := map[prKey][]int64{}
	var turnaround []float64
	// Sort before floating point addition for reproducible aggregation regardless
	// of query order. The caller owns this temporary row slice.
	slices.SortFunc(panels, func(a, b ciSummaryPanel) int {
		if n := cmp.Compare(a.githubRepo, b.githubRepo); n != 0 {
			return n
		}
		if n := cmp.Compare(a.prNumber, b.prNumber); n != 0 {
			return n
		}
		return cmp.Compare(a.cost.TotalUSD, b.cost.TotalUSD)
	})
	for _, p := range panels {
		switch {
		case p.posted:
			s.PostedPanels++
			outcome := p.outcome
			if outcome == "" {
				outcome = "unknown"
			}
			s.Outcomes[outcome]++
		case p.retired:
			s.RetiredUnpostedPanels++
		default:
			s.ActivePanels++
		}
		if p.retired {
			reason := p.retireReason
			if reason == "" {
				reason = "unknown"
			}
			s.RetiredByReason[reason]++
			if !p.posted {
				addCICost(&s.RetiredUnpostedCost, p.cost)
				if reason == cistore.PanelRetireReasonClosedPR {
					s.ClosedBeforePost++
				}
			}
		}
		if p.posted && p.turnaround.Valid && p.turnaround.Float64 >= 0 {
			turnaround = append(turnaround, p.turnaround.Float64)
		}
		key := prKey{p.githubRepo, p.prNumber}
		if prs[key] == nil {
			prs[key] = &CIPRSummary{GithubRepo: p.githubRepo, PRNumber: p.prNumber}
		}
		prs[key].Runs++
		if p.createdAt.Valid {
			created[key] = append(created[key], p.createdAt.Int64)
		}
		addCICost(&prs[key].Cost, p.cost)
		addCICost(&s.Cost, p.cost)
	}
	var runs []float64
	for key, pr := range prs {
		pr.PeakHourRuns = peakRunsWithin(created[key], ciPeakWindowSecs)
		s.PRs = append(s.PRs, *pr)
		runs = append(runs, float64(pr.Runs))
		s.RunsPerPRMax = max(s.RunsPerPRMax, pr.Runs)
	}
	slices.SortFunc(s.PRs, func(a, b CIPRSummary) int {
		if n := cmp.Compare(b.Runs, a.Runs); n != 0 {
			return n
		}
		if n := cmp.Compare(a.GithubRepo, b.GithubRepo); n != 0 {
			return n
		}
		return cmp.Compare(a.PRNumber, b.PRNumber)
	})
	s.DistinctPRs = len(prs)
	s.RunsPerPRP50 = percentile(runs, 0.5)
	s.RunsPerPRP90 = percentile(runs, 0.9)
	s.TurnaroundSamples = len(turnaround)
	s.TurnaroundP50Secs = percentile(turnaround, 0.5)
	s.TurnaroundP90Secs = percentile(turnaround, 0.9)
	return s
}

// peakRunsWithin returns the most timestamps that fall within window seconds
// of the earliest one in the group. It sorts times in place.
func peakRunsWithin(times []int64, window int64) int {
	slices.Sort(times)
	peak, start := 0, 0
	for end, t := range times {
		for t-times[start] >= window {
			start++
		}
		peak = max(peak, end-start+1)
	}
	return peak
}

func addCICost(total *jobcost.CostAggregate, cost jobcost.CostAggregate) {
	total.TotalUSD += cost.TotalUSD
	total.JobsTotal += cost.JobsTotal
	total.JobsWithCost += cost.JobsWithCost
	total.Complete = total.JobsTotal > 0 && total.JobsWithCost == total.JobsTotal
}
