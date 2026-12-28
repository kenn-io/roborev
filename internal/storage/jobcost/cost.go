// Package jobcost adds up what review jobs cost, and finds jobs whose token usage is still
// missing.
package jobcost

import (
	"strings"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// CostAggregate is the approximate agent spend for a scope. It is partial by
// nature: JobsWithCost <= JobsTotal because only some agents report cost.
type CostAggregate struct {
	TotalUSD     float64 `json:"total_usd"`
	JobsWithCost int     `json:"jobs_with_cost"`
	JobsTotal    int     `json:"jobs_total"`
	Complete     bool    `json:"complete"` // JobsTotal > 0 && JobsWithCost == JobsTotal
}

// HasUsableSpend reports whether a recorded amount can be shown. A fully priced
// zero-dollar job is usable, as is nonzero spend from partly priced jobs.
func (c CostAggregate) HasUsableSpend() bool {
	return c.JobsWithCost > 0 || c.TotalUSD != 0
}

// CostOptions scopes a cost aggregate. The zero value selects all repos, all
// branches, and all time.
type CostOptions struct {
	History     *storage.CheckoutHistory
	RepoPaths   []string  // empty = all repos; multiple = OR over repos.root_path
	Branch      string    // exact branch; ignored when BranchEmpty is true
	BranchEmpty bool      // true = only jobs with empty/NULL branch or the "(none)" backfill sentinel
	Since       time.Time // zero = all time; else enqueued_at >= Since
}

// CostComplete narrows HasCost to rows whose dollars cover every expected
// provider session, matching tokens.Usage.CostComplete. A priced row missing a
// session still adds to total_usd but stays out of jobs_with_cost, so coverage
// reads partial. Requires review_jobs aliased as "j".
const CostComplete = storage.HasCost + " AND " +
	"COALESCE(json_extract(j.token_usage, '$.expected_provider_sessions'), 0) <= " +
	"COALESCE(json_array_length(j.token_usage, '$.provider_session_ids'), 0)"

// A dropped attempt counts even while its retry is queued or running.
const AggregateEligible = "j.attempt_dropped = 1 OR " + storage.CostEligible

// GetCostAggregate computes approximate agent spend for the given scope on a
// fresh read.
func GetCostAggregate(db *storage.DB, opts CostOptions) (CostAggregate, error) {
	return AggregateCost(db, opts)
}

// AggregateCost computes approximate agent spend against any querier, so callers
// can share a read snapshot (e.g. GetSummary's transaction). Panel member rows
// are included — spend is per-row, not row-count.
func AggregateCost(q storage.Querier, opts CostOptions) (CostAggregate, error) {
	from, sincePredicate := storage.AggregateJobScope(!opts.Since.IsZero(), len(opts.RepoPaths) > 0, opts.Branch != "" || opts.BranchEmpty)
	var conditions []string
	var args []any

	if opts.History != nil {
		clause, values := opts.History.Filter()
		conditions = append(conditions, clause)
		args = append(args, values...)
	} else if len(opts.RepoPaths) > 0 {
		placeholders := make([]string, len(opts.RepoPaths))
		for i, p := range opts.RepoPaths {
			placeholders[i] = "?"
			args = append(args, p)
		}
		conditions = append(conditions, "r.root_path IN ("+strings.Join(placeholders, ",")+")")
	}
	if opts.BranchEmpty {
		conditions = append(conditions, storage.EmptyBranchCondition)
	} else if opts.Branch != "" {
		conditions = append(conditions, "j.branch = ?")
		args = append(args, opts.Branch)
	}
	if !opts.Since.IsZero() {
		conditions = append(conditions, sincePredicate)
		args = append(args, opts.Since.UTC().Format("2006-01-02 15:04:05"))
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := `
		SELECT
			COALESCE(SUM(CASE WHEN ` + AggregateEligible + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN ` + storage.CostEligible + `
				AND j.attempt_dropped = 0 AND ` + CostComplete + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN ` + storage.CostEligible + `
				AND ` + storage.HasCost + `
				THEN json_extract(j.token_usage, '$.cost_usd') ELSE 0 END), 0)
		` + from + `
		` + where

	var c CostAggregate
	if err := q.QueryRow(query, args...).Scan(&c.JobsTotal, &c.JobsWithCost, &c.TotalUSD); err != nil {
		return CostAggregate{}, err
	}
	c.Complete = c.JobsTotal > 0 && c.JobsWithCost == c.JobsTotal
	return c, nil
}
