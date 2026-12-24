package reports

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/rebuttal"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// DefaultFindingMinSamples is a display threshold, never a read/execution cap.
// Adapted from github/lever at f859d0a, automations/precision-review/
// improver-prompt.md's five-example evidence rule.
const DefaultFindingMinSamples = 5

// FindingOutcomeCounts keeps raw denominators even when rates are unavailable.
// Confirmed and refuted come from rebuttal reassessments, not applied fixes.
type FindingOutcomeCounts struct {
	Findings       int                `json:"findings"`
	Labeled        int                `json:"labeled"`
	Confirmed      int                `json:"confirmed"`
	Refuted        int                `json:"refuted"`
	Superseded     int                `json:"superseded"`
	Unlabeled      int                `json:"unlabeled"`
	RefuteReasons  RefuteReasonCounts `json:"refute_reasons"`
	ConfirmedRate  *float64           `json:"confirmed_rate"`
	RateState      string             `json:"rate_state" enum:"available,below_minimum,unavailable"`
	FailingReviews int                `json:"failing_reviews"`
	ClosedReviews  int                `json:"closed_reviews"`
	ResolutionRate *float64           `json:"resolution_rate"`
}

// FindingStatsRow describes one stable grouping cell. Severity spend overlaps
// across cells; other groupings include units with zero structured findings.
type FindingStatsRow struct {
	Key string `json:"key"`
	FindingOutcomeCounts
	Reviews           int                   `json:"reviews"`
	StructuredReviews int                   `json:"structured_reviews"`
	Cost              jobcost.CostAggregate `json:"cost"`
	CostPerConfirmed  *float64              `json:"cost_per_confirmed"`
}

// FindingEvidence identifies an assessment within a review version. Index is
// zero-based and is meaningful only with ReviewUUID; it is not a persistent ID.
type FindingEvidence struct {
	JobID           int64
	ReviewUUID      string
	Index           int
	Finding         structuredreview.Finding
	Outcome         string // confirmed, refuted, superseded, or unlabeled
	Tier            string // Effective R rebuttal or K assertion; empty when unlabeled
	AssessmentJobID int64
	AssessmentUUID  string
	Explanation     string
	Reason          string
	ReasonState     string
	KataRootUID     string
	KataReplies     []FindingKataReply
	ROutcome        string
	RExplanation    string
}

// RebuttalCoverage reports why retained assessments did not become labels.
type RebuttalCoverage struct {
	Valid      int `json:"valid"`
	Unbound    int `json:"unbound"`
	Stale      int `json:"stale"`
	Ambiguous  int `json:"ambiguous"`
	Invalid    int `json:"invalid"`
	Ineligible int `json:"ineligible"`
}

// FindingStats is a completion-window snapshot of logical code reviews.
// Document counts partition LogicalReviews: StructuredReviews +
// MissingDocuments + InvalidDocuments + LegacyDocuments + UnableDocuments == LogicalReviews.
// EligibleFindings counts structured findings from local standalone reviews
// eligible for rebuttal labeling.
// Evidence is reusable by insights without exporting full review text in summary.
type FindingStats struct {
	AsOf              time.Time             `json:"as_of"`
	GroupBy           string                `json:"group_by" enum:"severity,review-type,agent,model,arm,member"`
	MinSamples        int                   `json:"min_samples"`
	LogicalReviews    int                   `json:"logical_reviews"`
	StructuredReviews int                   `json:"structured_reviews"`
	MissingDocuments  int                   `json:"missing_documents"`
	InvalidDocuments  int                   `json:"invalid_documents"`
	LegacyDocuments   int                   `json:"legacy_documents"`
	UnableDocuments   int                   `json:"unable_documents"`
	EligibleFindings  int                   `json:"eligible_findings"`
	Rebuttals         RebuttalCoverage      `json:"rebuttals"`
	Kata              *FindingKataCoverage  `json:"kata,omitempty"`
	Total             FindingOutcomeCounts  `json:"total"`
	Cost              jobcost.CostAggregate `json:"cost"`
	Rows              []FindingStatsRow     `json:"rows"`
	Members           *MemberStats          `json:"members,omitempty"`
	Evidence          []FindingEvidence     `json:"-"`
	retained          []*findingReview
}

// ValidateFindingOptions is shared by storage and HTTP/CLI boundaries.
func ValidateFindingOptions(enabled bool, group string, minimum int) error {
	if !enabled && (group != "" || minimum != 0) {
		return fmt.Errorf("grouping and minimum samples require findings")
	}
	if minimum < 0 {
		return fmt.Errorf("min_samples must be a positive integer")
	}
	switch group {
	case "", "severity", "review-type", "agent", "model", "arm", "member":
		return nil
	}
	return fmt.Errorf("invalid findings grouping %q", group)
}

// GetFindingStats computes a consistent snapshot, normalized like GetSummary.
func GetFindingStats(ctx context.Context, db *storage.DB, opts SummaryOptions, groupBy string) (*FindingStats, error) {
	if opts.RepoPath != "" {
		opts.RepoPath = storage.NormalizeRepoPathBestEffort(opts.RepoPath)
	}
	if opts.AsOf.IsZero() {
		opts.AsOf = time.Now()
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return findingStats(ctx, tx, opts, groupBy)
}

type findingReview struct {
	id            int64
	repoID        int64
	repoPath      string
	uuid          string
	run           string
	panelName     string
	reviewUUID    string
	kind          string
	agent         string
	model         string
	reviewType    string
	source        string
	ciBase        string
	finished      time.Time
	finishRaw     string
	enqueued      string
	closed        bool
	failed        bool
	kataPolicy    string
	kataIssueUID  string
	kataSynced    bool
	document      sql.NullString
	doc           *structuredreview.Document
	executions    []findingExecutionCost
	evidence      []FindingEvidence
	localEvidence []FindingEvidence
	keys          []string
}

type findingExecutionCost struct {
	id   int64
	cost jobcost.CostAggregate
}

func (r *findingReview) isTierREligible() bool {
	if r.kind == storage.JobTypeSynthesis {
		return false
	}
	return !(storage.ReviewJob{Source: r.source, CIBaseBranch: r.ciBase}).IsCIReview()
}

func findingReviewsQuery(opts SummaryOptions) (string, []any) {
	since := opts.Since.UTC().Format(time.RFC3339Nano)
	asOf := opts.AsOf.UTC().Format(time.RFC3339Nano)
	// Seek the finished window through idx_review_jobs_analytics with whole-second
	// datetime bounds (a superset of the exact subsecond bounds checked in Go).
	conditions := `j.status='done' AND j.finished_at IS NOT NULL AND COALESCE(j.panel_role,'')!='member'
 AND ` + storage.LogicalCodeReviewJobSQL + `
 AND datetime(j.finished_at)>=datetime(?) AND datetime(j.finished_at)<=datetime(?)
 AND julianday(j.finished_at)>=julianday(?) AND julianday(j.finished_at)<=julianday(?)`
	args := []any{since, asOf, since, asOf}
	if opts.RepoPath != "" {
		clause, values := opts.repoFilter()
		conditions += " AND " + clause
		args = append(args, values...)
	}
	if opts.Branch != "" {
		conditions += " AND j.branch=?"
		args = append(args, opts.Branch)
	}
	query := `SELECT j.id, j.repo_id, r.root_path, COALESCE(j.uuid,''), COALESCE(j.panel_run_uuid,''),
 COALESCE(j.panel_name,''), COALESCE(rv.uuid,''), j.job_type, j.agent, COALESCE(j.model,''),
 COALESCE(j.review_type,''), COALESCE(j.source,''), COALESCE(j.ci_base_branch,''),
 j.finished_at, j.enqueued_at, COALESCE(rv.closed,0),
 COALESCE(rv.verdict_bool=0 AND COALESCE(j.error,'')='',0), COALESCE(rv.kata_policy,''), COALESCE(rv.kata_issue_uid,''),
 (COALESCE(rv.synced_at,'')!='' OR COALESCE(j.synced_at,'')!='' OR (COALESCE(j.source_machine_id,'')!='' AND j.source_machine_id!=COALESCE((SELECT value FROM sync_state WHERE key='machine_id'),'')) OR (COALESCE(rv.updated_by_machine_id,'')!='' AND rv.updated_by_machine_id!=COALESCE((SELECT value FROM sync_state WHERE key='machine_id'),''))),
 rv.structured_output
 FROM review_jobs j INDEXED BY idx_review_jobs_analytics JOIN repos r ON r.id=j.repo_id LEFT JOIN reviews rv ON rv.job_id=j.id WHERE ` + conditions + ` ORDER BY j.id`
	return query, args
}

func findingStats(ctx context.Context, q storage.Querier, opts SummaryOptions, groupBy string) (*FindingStats, error) {
	if err := ValidateFindingOptions(true, groupBy, opts.MinSamples); err != nil {
		return nil, err
	}
	if groupBy == "" {
		groupBy = "severity"
	}
	minimum := opts.MinSamples
	if minimum == 0 {
		minimum = DefaultFindingMinSamples
	}
	f := &FindingStats{
		AsOf: opts.AsOf, GroupBy: groupBy, MinSamples: minimum,
		Rows: []FindingStatsRow{},
	}
	query, args := findingReviewsQuery(opts)
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var reviews []*findingReview
	for rows.Next() {
		r := &findingReview{}
		var finished, enqueued string
		if err = rows.Scan(&r.id, &r.repoID, &r.repoPath, &r.uuid, &r.run, &r.panelName, &r.reviewUUID, &r.kind, &r.agent, &r.model, &r.reviewType, &r.source, &r.ciBase, &finished, &enqueued, &r.closed, &r.failed, &r.kataPolicy, &r.kataIssueUID, &r.kataSynced, &r.document); err != nil {
			rows.Close()
			return nil, err
		}
		r.finished = storage.ParseSQLiteTime(finished)
		r.finishRaw = finished
		r.enqueued = enqueued
		// SQLite date arithmetic rounds submillisecond times. Apply the exact
		// completion bounds in Go after the coarse SQL selection.
		if !r.finished.Before(opts.Since) && !r.finished.After(opts.AsOf) {
			reviews = append(reviews, r)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, r := range reviews {
		f.LogicalReviews++
		if !r.document.Valid || r.document.String == "" {
			f.MissingDocuments++
		} else {
			doc, e := structuredreview.Decode(jsontext.Value(r.document.String))
			switch {
			case e != nil:
				f.InvalidDocuments++
			case doc.Legacy != nil:
				f.LegacyDocuments++
			case doc.UnableToReview():
				f.UnableDocuments++
			default:
				r.doc = &doc
				f.StructuredReviews++
			}
		}
		if r.doc != nil {
			for i, found := range r.doc.Findings {
				r.evidence = append(r.evidence, FindingEvidence{
					JobID:       r.id,
					ReviewUUID:  r.reviewUUID,
					Index:       i,
					Finding:     found,
					Outcome:     "unlabeled",
					Reason:      "unspecified",
					ReasonState: "absent",
				})
			}
		}
	}
	if err = applyFindingLabels(q, reviews, opts.AsOf, opts.Branch, &f.Rebuttals); err != nil {
		return nil, err
	}
	if err = applyFindingCosts(ctx, q, reviews, opts.AsOf); err != nil {
		return nil, err
	}
	if groupBy == "arm" {
		if err = applyFindingArmKeys(ctx, q, reviews); err != nil {
			return nil, err
		}
	}
	for _, r := range reviews {
		if groupBy == "severity" {
			seen := map[string]bool{}
			for _, e := range r.evidence {
				seen[e.Finding.Severity] = true
			}
			for key := range seen {
				r.keys = append(r.keys, key)
			}
		} else {
			switch groupBy {
			case "agent":
				r.keys = []string{r.agent}
			case "model":
				r.keys = []string{r.model}
			case "review-type":
				key := r.reviewType
				if config.IsDefaultReviewType(key) {
					key = config.ReviewTypeDefault
				}
				r.keys = []string{key}
			}
		}
		r.localEvidence = append([]FindingEvidence(nil), r.evidence...)
	}
	f.retained = reviews
	f.aggregateFindings()
	if groupBy == "member" {
		f.Members, err = findingMemberStats(ctx, q, reviews, opts.AsOf)
		if err != nil {
			return nil, err
		}
	}
	return f, nil
}

func (f *FindingStats) aggregateFindings() {
	reviews, groupBy, minimum := f.retained, f.GroupBy, f.MinSamples
	f.EligibleFindings = 0
	f.Total = FindingOutcomeCounts{}
	f.Cost = jobcost.CostAggregate{}
	f.Rows = []FindingStatsRow{}
	f.Evidence = nil
	cells := map[string]*FindingStatsRow{}
	totalExecutions := map[int64]bool{}
	cellExecutions := map[string]map[int64]bool{}
	for _, r := range reviews {
		addDistinctFindingCost(&f.Cost, r.executions, totalExecutions)
		addReviewCounts(&f.Total, r)
		// Rebuttal labeling is available for local standalone reviews; this
		// counts their findings without promising every session is resumable.
		if r.isTierREligible() {
			f.EligibleFindings += len(r.evidence)
		}
		for _, e := range r.evidence {
			addFindingEvidence(&f.Total, e)
		}
		f.Evidence = append(f.Evidence, r.evidence...)
		for _, key := range r.keys {
			c := cells[key]
			if c == nil {
				c = &FindingStatsRow{Key: key}
				cells[key] = c
				cellExecutions[key] = map[int64]bool{}
			}
			c.Reviews++
			if r.doc != nil {
				c.StructuredReviews++
			}
			addReviewCounts(&c.FindingOutcomeCounts, r)
			addDistinctFindingCost(&c.Cost, r.executions, cellExecutions[key])
			for _, e := range r.evidence {
				if groupBy != "severity" || e.Finding.Severity == key {
					addFindingEvidence(&c.FindingOutcomeCounts, e)
				}
			}
		}
	}
	finishFindingCounts(&f.Total, minimum)
	finishFindingCost(&f.Cost)
	keys := make([]string, 0, len(cells))
	for key := range cells {
		keys = append(keys, key)
	}
	if groupBy == "severity" {
		slices.SortFunc(keys, func(a, b string) int {
			if c := cmp.Compare(config.SeverityRank(b), config.SeverityRank(a)); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
	} else {
		slices.Sort(keys)
	}
	for _, key := range keys {
		c := cells[key]
		finishFindingCounts(&c.FindingOutcomeCounts, minimum)
		finishFindingCost(&c.Cost)
		if c.Confirmed > 0 && c.Cost.HasUsableSpend() {
			v := c.Cost.TotalUSD / float64(c.Confirmed)
			c.CostPerConfirmed = &v
		}
		f.Rows = append(f.Rows, *c)
	}
}

func addReviewCounts(c *FindingOutcomeCounts, r *findingReview) {
	if r.failed {
		c.FailingReviews++
		if r.closed {
			c.ClosedReviews++
		}
	}
}

func addFindingOutcome(c *FindingOutcomeCounts, outcome string) {
	c.Findings++
	switch outcome {
	case "confirmed":
		c.Confirmed++
	case "refuted":
		c.Refuted++
	case "superseded":
		c.Superseded++
	default:
		c.Unlabeled++
	}
}

func finishFindingCounts(c *FindingOutcomeCounts, minimum int) {
	c.Labeled = c.Confirmed + c.Refuted
	c.RateState = "unavailable"
	c.ConfirmedRate = nil
	if c.Labeled > 0 {
		if c.Labeled < minimum {
			c.RateState = "below_minimum"
		} else {
			v := float64(c.Confirmed) / float64(c.Labeled)
			c.ConfirmedRate = &v
			c.RateState = "available"
		}
	}
	if c.FailingReviews > 0 {
		v := float64(c.ClosedReviews) / float64(c.FailingReviews)
		c.ResolutionRate = &v
	}
}

func addFindingCost(c *jobcost.CostAggregate, other jobcost.CostAggregate) {
	c.TotalUSD += other.TotalUSD
	c.JobsTotal += other.JobsTotal
	c.JobsWithCost += other.JobsWithCost
}

func finishFindingCost(c *jobcost.CostAggregate) {
	c.Complete = c.JobsTotal > 0 && c.JobsWithCost == c.JobsTotal
}

func addDistinctFindingCost(c *jobcost.CostAggregate, executions []findingExecutionCost, seen map[int64]bool) {
	for _, execution := range executions {
		if !seen[execution.id] {
			addFindingCost(c, execution.cost)
			seen[execution.id] = true
		}
	}
}

// applyFindingCosts attaches the retained parent and member executions of every
// review. This includes failed invoked and advisory members without charging
// rebuttal tasks. A review lists its own execution first, then its members in
// panel order.
func applyFindingCosts(ctx context.Context, q storage.Querier, reviews []*findingReview, asOf time.Time) error {
	ids := make([]int64, len(reviews))
	var runs []string
	for i, r := range reviews {
		ids[i] = r.id
		if r.run != "" {
			runs = append(runs, r.run)
		}
	}
	parentList, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	runList, err := json.Marshal(runs)
	if err != nil {
		return err
	}
	const columns = `j.id,j.finished_at,
 CASE WHEN ` + jobcost.CostComplete + ` THEN 1 ELSE 0 END,
 CASE WHEN ` + storage.HasCost + ` THEN json_extract(j.token_usage,'$.cost_usd') ELSE 0 END`
	// findingReviewsQuery excludes members, so the two halves never overlap.
	// The index hints keep the status index, which holds every finished job,
	// from displacing the primary key and the panel index.
	rows, err := q.QueryContext(ctx, `SELECT '' AS run,0 AS position,`+columns+`
 FROM review_jobs j NOT INDEXED WHERE j.id IN (SELECT value FROM json_each(?)) AND `+storage.CostEligible+`
 UNION ALL SELECT j.panel_run_uuid,j.panel_member_index,`+columns+`
 FROM review_jobs j INDEXED BY idx_review_jobs_panel WHERE j.panel_run_uuid IN (SELECT value FROM json_each(?)) AND j.panel_role='member' AND `+storage.CostEligible+`
 ORDER BY 1,2,3`, string(parentList), string(runList))
	if err != nil {
		return err
	}
	defer rows.Close()
	parents := map[int64]findingExecutionCost{}
	members := map[string][]findingExecutionCost{}
	for rows.Next() {
		var execution findingExecutionCost
		var run, finished string
		var position sql.NullInt64
		if err = rows.Scan(&run, &position, &execution.id, &finished, &execution.cost.JobsWithCost, &execution.cost.TotalUSD); err != nil {
			return err
		}
		if storage.ParseSQLiteTime(finished).After(asOf) {
			continue
		}
		execution.cost.JobsTotal = 1
		if run == "" {
			parents[execution.id] = execution
		} else {
			members[run] = append(members[run], execution)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, r := range reviews {
		if parent, ok := parents[r.id]; ok {
			r.executions = append(r.executions, parent)
		}
		r.executions = append(r.executions, members[r.run]...)
	}
	return nil
}

// applyFindingArmKeys sets each review's group keys to its experiment arms.
func applyFindingArmKeys(ctx context.Context, q storage.Querier, reviews []*findingReview) error {
	units := make([]storage.ExperimentUnit, len(reviews))
	for i, r := range reviews {
		units[i] = storage.ExperimentUnit{Kind: storage.ReviewUnitJob, UUID: r.uuid}
		if r.run != "" {
			units[i] = storage.ExperimentUnit{Kind: storage.ReviewUnitPanel, UUID: r.run}
		}
	}
	assignments, err := storage.ExperimentAssignmentsByUnit(ctx, q, units)
	if err != nil {
		return err
	}
	for i, r := range reviews {
		for _, a := range assignments[units[i]] {
			r.keys = append(r.keys, fmt.Sprintf("%s@%s/%s", a.ID, a.DefinitionHash, a.Arm))
		}
		if len(r.keys) == 0 {
			r.keys = []string{"unassigned"}
		}
	}
	return nil
}

// findingChronologyBefore compares at the precision both stored boundaries retain.
// ClaimJob and CompleteJob use fixed-width nanos, but InsertJobTx writes RFC3339
// seconds and legacy or synced rows can lack fractions; reruns can also enqueue
// with nanos. Without a fraction, events within that second cannot be ordered. Explicit fractional
// zeroes remain precise. As-of filtering and latest-label ordering stay exact.
func findingChronologyBefore(a, b string) bool {
	first, second := storage.ParseSQLiteTime(a), storage.ParseSQLiteTime(b)
	if !strings.ContainsAny(a, ".,") || !strings.ContainsAny(b, ".,") {
		first = first.Truncate(time.Second)
		second = second.Truncate(time.Second)
	}
	return first.Before(second)
}

// applyFindingLabels matches synced assessments by the version in their prompt.
// It includes identity siblings because sync can map a job to a placeholder
// when the number of local clones changes.
func applyFindingLabels(q storage.Querier, reviews []*findingReview, asOf time.Time, branch string, coverage *RebuttalCoverage) error {
	if len(reviews) == 0 {
		return nil
	}
	byParent := map[int64]*findingReview{}
	byVersion := map[string]*findingReview{}
	var parentIDs []int64
	var repoIDs []int64
	for _, r := range reviews {
		parentIDs = append(parentIDs, r.id)
		repoIDs = append(repoIDs, r.repoID)
		byParent[r.id] = r
		if r.reviewUUID != "" {
			byVersion[r.reviewUUID] = r
		}
	}
	parents, err := json.Marshal(parentIDs)
	if err != nil {
		return err
	}
	repos, err := json.Marshal(repoIDs)
	if err != nil {
		return err
	}
	rows, err := q.Query(`SELECT j.id,COALESCE(j.uuid,''),j.parent_job_id,j.repo_id,COALESCE(j.branch,''),j.status,j.enqueued_at,COALESCE(j.started_at,''),COALESCE(j.finished_at,''),jc.prompt,COALESCE(rv.output,'') FROM review_jobs j LEFT JOIN job_content jc ON jc.job_id=j.id LEFT JOIN reviews rv ON rv.job_id=j.id WHERE j.source='rebuttal' AND j.job_type='task' AND (j.parent_job_id IN (SELECT value FROM json_each(?)) OR (j.parent_job_id IS NULL AND j.repo_id IN (SELECT r2.id FROM repos r2 WHERE r2.id IN (SELECT value FROM json_each(?)) OR (COALESCE(r2.identity,'')<>'' AND r2.identity IN (SELECT identity FROM repos WHERE id IN (SELECT value FROM json_each(?))))))) ORDER BY j.id`, string(parents), string(repos), string(repos))
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := map[*FindingEvidence]time.Time{}
	for rows.Next() {
		var id, repoID int64
		var parent sql.NullInt64
		var uuid, jobBranch, status, enqueued, started, finished, output string
		var prompt []byte
		if err = rows.Scan(&id, &uuid, &parent, &repoID, &jobBranch, &status, &enqueued, &started, &finished, &prompt, &output); err != nil {
			return err
		}
		end := storage.ParseSQLiteTime(finished)
		if end.After(asOf) || storage.ParseSQLiteTime(enqueued).After(asOf) || status == "queued" || status == "running" {
			continue
		}
		// Decode eligible rows for version matching and sync-drift diagnostics.
		// Corruption outside the selected branch cannot block its summary.
		text, err := storage.SqlZstdDecompress(nil, []driver.Value{prompt})
		if err != nil {
			if !parent.Valid && branch != "" && jobBranch != "" && jobBranch != branch {
				continue
			}
			return err
		}
		promptText, _ := text.(string)
		selection, selectionErr := rebuttal.DecodeSelection(promptText)
		r := byParent[parent.Int64]
		if !parent.Valid && selectionErr == nil {
			r = byVersion[selection.ReviewUUID]
		}
		if r == nil {
			continue
		}
		if !r.isTierREligible() {
			coverage.Ineligible++
			continue
		}
		start := storage.ParseSQLiteTime(started)
		if findingChronologyBefore(r.finishRaw, r.enqueued) || status != "done" || end.IsZero() || start.IsZero() ||
			findingChronologyBefore(started, enqueued) ||
			findingChronologyBefore(finished, started) || repoID != r.repoID {
			coverage.Invalid++
			continue
		}
		if selectionErr == nil && (selection.ReviewUUID != r.reviewUUID || r.reviewUUID == "") {
			coverage.Stale++
			continue
		}
		if findingChronologyBefore(enqueued, r.finishRaw) {
			coverage.Invalid++
			continue
		}
		if selectionErr != nil {
			if errors.Is(selectionErr, rebuttal.ErrUnbound) {
				coverage.Unbound++
			} else {
				coverage.Invalid++
			}
			continue
		}
		assessment, e := rebuttal.Parse(output)
		if e != nil {
			coverage.Invalid++
			continue
		}
		if r.doc == nil {
			coverage.Invalid++
			continue
		}
		index := rebuttal.MatchFinding(selection.Finding, r.doc.Findings)
		if index < 0 {
			coverage.Ambiguous++
			continue
		}
		coverage.Valid++
		evidence := &r.evidence[index]
		recordLatestAssessment(latest, evidence, id, uuid, end, assessment)
	}
	return rows.Err()
}

// recordLatestAssessment keeps the newest valid assessment for a finding.
// Completion time wins; ties fall back to assessment UUID, then job ID.
func recordLatestAssessment(latest map[*FindingEvidence]time.Time, evidence *FindingEvidence, id int64, uuid string, end time.Time, assessment rebuttal.Assessment) {
	previous, seen := latest[evidence]
	key, previousKey := uuid, evidence.AssessmentUUID
	if key == "" {
		key = fmt.Sprintf("%020d", id)
	}
	if previousKey == "" {
		previousKey = fmt.Sprintf("%020d", evidence.AssessmentJobID)
	}
	if seen && (end.Before(previous) || (end.Equal(previous) && (key < previousKey || (key == previousKey && id <= evidence.AssessmentJobID)))) {
		return
	}
	latest[evidence] = end
	evidence.Outcome = assessment.Outcome
	evidence.Tier = "R"
	evidence.AssessmentJobID = id
	evidence.AssessmentUUID = uuid
	evidence.Explanation = assessment.Explanation
}
