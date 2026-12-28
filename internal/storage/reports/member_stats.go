package reports

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// MemberStats summarizes voting panel-member citations and spend for completed
// synthesis runs. Whole-panel spend (including synthesis and non-voting
// members) remains in FindingStats.Cost.
type MemberStats struct {
	SkippedPanelRuns int                   `json:"skipped_panel_runs"`
	Cost             jobcost.CostAggregate `json:"cost"`
	Rows             []MemberStatsRow      `json:"rows"`
}

// MemberStatsRow aggregates voting executions by repository, panel, and member
// name. Runs = AttributedRuns + SkippedRuns. StructuredRuns is the denominator
// for FindingsRaised. Cited counts synthesis findings citing this member;
// Agreed and Solo are populated only for multi-input runs (>=2 succeeded voting
// members) so single-member passthroughs do not inflate solo counts.
type MemberStatsRow struct {
	RepoPath       string                `json:"repo_path"`
	PanelName      string                `json:"panel_name"`
	MemberName     string                `json:"member_name"`
	Runs           int                   `json:"runs"`
	AttributedRuns int                   `json:"attributed_runs"`
	SkippedRuns    int                   `json:"skipped_runs"`
	StructuredRuns int                   `json:"structured_runs"`
	FindingsRaised int                   `json:"findings_raised"`
	Cited          int                   `json:"cited"`
	Agreed         int                   `json:"agreed"`
	Solo           int                   `json:"solo"`
	Cost           jobcost.CostAggregate `json:"cost"`
	CostPerCited   *float64              `json:"cost_per_cited"`
}

type memberExecution struct {
	id         int64
	name       string
	agent      string
	reviewType string
	status     string
	config     string
	doc        *structuredreview.Document
}

type memberContribution struct {
	cited  int
	agreed int
	solo   int
}

// memberAttribution mirrors getPanelMemberReviews, toReviewResults,
// filterSucceeded, and SynthesisSourceLabels. Because getPanelMemberReviews
// leaves Output empty unless structured_output is valid, a member without a
// decoded structured document is never treated as succeeded; keep this aligned
// if getPanelMemberReviews ever hydrates prose output.
//
// The entire ordered source-label list and every finding citation are validated
// before crediting any member, because duplicate display labels are valid and
// source indices refer to 1-based positions in the succeeded voting inputs.
func memberAttribution(doc *structuredreview.Document, members []memberExecution) ([]memberContribution, bool) {
	if doc == nil || len(members) == 0 {
		return nil, false
	}
	var positions []int
	var labels []string
	clean := true
	for i, m := range members {
		var frozen struct {
			AllowFailure bool `json:"allow_failure"`
		}
		if m.config != "" {
			_ = json.Unmarshal([]byte(m.config), &frozen)
		}
		usable := m.status == string(storage.JobStatusDone) && m.doc != nil && !m.doc.UnableToReview()
		if !usable {
			if !frozen.AllowFailure || (m.status != string(storage.JobStatusFailed) && m.status != string(storage.JobStatusCanceled)) {
				clean = false
			}
			continue
		}
		positions = append(positions, i)
		label := strings.TrimSpace(m.agent)
		if label == "" {
			label = fmt.Sprintf("review %d", len(positions))
		}
		if rt := strings.TrimSpace(m.reviewType); rt != "" && !config.IsDefaultReviewType(rt) {
			label += " (" + rt + ")"
		}
		labels = append(labels, label)
		if m.doc.Legacy != nil || len(m.doc.Findings) > 0 {
			clean = false
		}
	}
	if len(positions) == 0 {
		return nil, false
	}
	// Only the all-clean shortcut omits SourceLabels. A passthrough or agent
	// synthesis retains the full ordered label list even with zero findings.
	if len(doc.Findings) == 0 && len(doc.SourceLabels) == 0 {
		if !clean {
			return nil, false
		}
	} else if !slices.Equal(labels, doc.SourceLabels) || doc.RequireSources(len(positions)) != nil {
		return nil, false
	}
	result := make([]memberContribution, len(members))
	multiInput := len(positions) >= 2
	for _, finding := range doc.Findings {
		sources := map[int]bool{}
		for _, source := range finding.Sources {
			sources[source] = true
		}
		for source := range sources {
			c := &result[positions[source-1]]
			c.cited++
			if multiInput {
				if len(sources) > 1 {
					c.agreed++
				} else {
					c.solo++
				}
			}
		}
	}
	return result, true
}

// memberRunBatch is how many panel runs one member query covers. Member rows
// carry whole review documents, so reading a long window at once would hold
// every member document in memory together.
const memberRunBatch = 200

// panelExecutions holds one panel run's voting members.
type panelExecutions struct {
	members []memberExecution
	invalid bool
}

// loadMemberExecutions queries the voting members of each panel run in the same
// persisted order as getPanelMemberReviews. Invalid member documents or
// post-asOf completions mark the panel run unattributable instead of failing
// the whole summary.
func loadMemberExecutions(ctx context.Context, q storage.Querier, reviews []*findingReview, asOf time.Time) (map[string]panelExecutions, error) {
	runs := make([]string, len(reviews))
	for i, r := range reviews {
		runs[i] = r.run
	}
	list, err := json.Marshal(runs)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT j.panel_run_uuid, j.id, COALESCE(j.panel_member_name,''), j.agent, COALESCE(j.review_type,''),
 j.status, COALESCE(j.panel_member_config_json,''), COALESCE(j.finished_at,''), rv.structured_output
 FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id=j.id
 WHERE j.panel_run_uuid IN (SELECT value FROM json_each(?) WHERE value!='')
 AND j.panel_role='member' AND COALESCE(j.non_voting,0)=0
 ORDER BY j.panel_run_uuid, j.panel_member_index, j.id`, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	panels := map[string]panelExecutions{}
	for rows.Next() {
		var m memberExecution
		var run, finished string
		var raw sql.NullString
		if err = rows.Scan(&run, &m.id, &m.name, &m.agent, &m.reviewType, &m.status, &m.config, &finished, &raw); err != nil {
			return nil, err
		}
		panel := panels[run]
		if raw.Valid {
			doc, decodeErr := structuredreview.Decode(jsontext.Value(raw.String))
			if decodeErr != nil {
				panel.invalid = true
			} else {
				m.doc = &doc
			}
		}
		if storage.ParseSQLiteTime(finished).After(asOf) {
			panel.invalid = true
		}
		panel.members = append(panel.members, m)
		panels[run] = panel
	}
	return panels, rows.Err()
}

func findingMemberStats(ctx context.Context, q storage.Querier, reviews []*findingReview, asOf time.Time) (*MemberStats, error) {
	stats := &MemberStats{Rows: []MemberStatsRow{}}
	type memberKey struct{ repo, panel, member string }
	cells := map[memberKey]*MemberStatsRow{}
	syntheses := slices.DeleteFunc(slices.Clone(reviews), func(r *findingReview) bool {
		return r.kind != storage.JobTypeSynthesis
	})
	for batch := range slices.Chunk(syntheses, memberRunBatch) {
		panels, err := loadMemberExecutions(ctx, q, batch, asOf)
		if err != nil {
			return nil, err
		}
		for _, r := range batch {
			members, valid := panels[r.run].members, !panels[r.run].invalid
			contributions, attributed := memberAttribution(r.doc, members)
			attributed = attributed && valid && r.run != ""
			if !attributed {
				stats.SkippedPanelRuns++
			}
			costs := make(map[int64]jobcost.CostAggregate, len(r.executions))
			for _, execution := range r.executions {
				costs[execution.id] = execution.cost
			}
			for i, m := range members {
				k := memberKey{r.repoPath, r.panelName, m.name}
				row := cells[k]
				if row == nil {
					row = &MemberStatsRow{RepoPath: r.repoPath, PanelName: r.panelName, MemberName: m.name}
					cells[k] = row
				}
				row.Runs++
				if !attributed {
					row.SkippedRuns++
					continue
				}
				row.AttributedRuns++
				if m.status == string(storage.JobStatusDone) && m.doc != nil && m.doc.Legacy == nil && !m.doc.UnableToReview() {
					row.StructuredRuns++
					row.FindingsRaised += len(m.doc.Findings)
				}
				row.Cited += contributions[i].cited
				row.Agreed += contributions[i].agreed
				row.Solo += contributions[i].solo
				addFindingCost(&row.Cost, costs[m.id])
				addFindingCost(&stats.Cost, costs[m.id])
			}
		}
	}
	keys := make([]memberKey, 0, len(cells))
	for k := range cells {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b memberKey) int {
		if c := cmp.Compare(a.repo, b.repo); c != 0 {
			return c
		}
		if c := cmp.Compare(a.panel, b.panel); c != 0 {
			return c
		}
		return cmp.Compare(a.member, b.member)
	})
	for _, k := range keys {
		row := cells[k]
		finishFindingCost(&row.Cost)
		if row.Cited > 0 && row.Cost.HasUsableSpend() {
			row.CostPerCited = new(row.Cost.TotalUSD / float64(row.Cited))
		}
		stats.Rows = append(stats.Rows, *row)
	}
	finishFindingCost(&stats.Cost)
	return stats, nil
}
