package review

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests protect the evaluation's accounting, not model quality. Model
// findings are externally adjudicated under testdata/quality/rubric.json.
func TestQualityScorePlannedAndFailedControls(t *testing.T) {
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	for _, row := range rows {
		for _, state := range []string{"planned", "failed"} {
			t.Run(row.ID+"/"+state, func(t *testing.T) {
				row.State = state
				if state == "failed" {
					row.Error = "synthetic failure"
				}
				got, err := qualityScore(row, nil)
				require.NoError(t, err)
				controls := 0
				for _, target := range row.Targets {
					if !slices.Contains(row.Expected, target) {
						controls++
					}
				}
				assert.Len(t, row.Expected, got.UnknownExpected)
				assert.Equal(t, controls, got.UnknownControls)
			})
		}
	}
}

func TestQualityScoreOneFindingCannotEarnTwoBugs(t *testing.T) {
	got, err := qualityScore(qualityObservation{
		Expected: []string{"invoice", "cursor"}, Targets: []string{"invoice", "cursor"}, Findings: make([]StructuredFinding, 1),
	}, []qualityJudgment{{Finding: 1, Mechanisms: []string{"invoice", "cursor"}, Reason: "Combined allegation is ambiguous."}})
	require.NoError(t, err)
	assert.Equal(t, 0, got.Detected)
	assert.Equal(t, 2, got.UnknownExpected)
	assert.Equal(t, 1, got.UnjudgedFindings)
}

func TestQualityScoreDuplicatesCannotIncreaseRecall(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"invoice", "cursor"}
		labels := make([]string, len(input))
		for i, value := range input {
			labels[i] = choices[int(value)%len(choices)]
		}
		row := qualityObservation{Expected: []string{"invoice", "cursor"}, Targets: []string{"invoice", "cursor"}}
		var judgments []qualityJudgment
		for i, label := range labels {
			row.Findings = append(row.Findings, StructuredFinding{})
			judgments = append(judgments, qualityJudgment{Finding: i + 1, Mechanisms: []string{label}, Reason: "Source-grounded mechanism."})
		}
		got, err := qualityScore(row, judgments)
		require.NoError(t, err)
		want := 0
		if slices.Contains(labels, "invoice") {
			want++
		}
		if slices.Contains(labels, "cursor") {
			want++
		}
		assert.Equal(t, want, got.Detected)
		assert.Equal(t, len(labels)-want, got.Duplicates)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityScorePermutationDoesNotChangeCounts(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"invoice", "cursor", ""}
		labels := make([]string, len(input))
		for i, value := range input {
			labels[i] = choices[int(value)%len(choices)]
		}
		row := qualityObservation{Expected: []string{"invoice", "cursor"}, Targets: []string{"invoice", "cursor"}}
		var judgments []qualityJudgment
		for i, label := range labels {
			row.Findings = append(row.Findings, StructuredFinding{})
			if label != "" {
				judgments = append(judgments, qualityJudgment{Finding: i + 1, Mechanisms: []string{label}, Reason: "Mechanism."})
			}
		}
		before, err := qualityScore(row, judgments)
		require.NoError(t, err)
		for i := range judgments {
			judgments[i].Finding = len(labels) + 1 - judgments[i].Finding
		}
		slices.Reverse(row.Findings)
		slices.Reverse(judgments)
		after, err := qualityScore(row, judgments)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityScoreSeparatesControlFPAndExtras(t *testing.T) {
	for _, variant := range []string{"fixed", "safe"} {
		t.Run(variant, func(t *testing.T) {
			row := qualityObservation{ID: variant, Variant: variant, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 3)}
			got, err := qualitySummarize([]qualityObservation{row}, map[string][]qualityJudgment{variant: {
				{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "Reflags the guarded read."},
				{Finding: 2, Category: "legitimate_extra", Reason: "Unrelated grounded improvement."},
				{Finding: 3, Category: "other_false_positive", Reason: "Other claim is disproved."},
			}})
			require.NoError(t, err)
			assert.Equal(t, 1, got.LegitimateExtras)
			assert.Equal(t, 1, got.OtherFalsePositives)
			rates := map[string]qualityRate{"fixed": got.FixedFP, "safe": got.SafeFP}
			assert.Equal(t, 1, rates[variant].Numerator)
			assert.Equal(t, 1, rates[variant].Denominator)
		})
	}
}

func TestQualityScoreRejectsInvalidAdjudication(t *testing.T) {
	for _, judgments := range [][]qualityJudgment{
		{{Finding: 0, Category: "legitimate_extra", Reason: "Invalid index."}},
		{{Finding: 2, Category: "legitimate_extra", Reason: "Invalid index."}},
		{{Finding: 1, Category: "legitimate_extra", Reason: ""}},
		{{Finding: 1, Mechanisms: []string{"unknown"}, Reason: "Unknown mechanism."}},
		{{Finding: 1, Category: "clean", Reason: "Unknown category."}},
		{{Finding: 1, Category: "legitimate_extra", Mechanisms: []string{"invoice"}, Reason: "Conflicting labels."}},
		{{Finding: 1, Category: "legitimate_extra", Reason: "One."}, {Finding: 1, Category: "unjudged", Reason: "Two."}},
	} {
		_, err := qualityScore(qualityObservation{Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 1)}, judgments)
		require.Error(t, err)
	}
}

func TestQualityRateWilsonKnownEndpoints(t *testing.T) {
	zero := qualityMeasure(0, 10, 0)
	all := qualityMeasure(10, 10, 0)
	require.NotNil(t, zero.WilsonHigh)
	require.NotNil(t, all.WilsonLow)
	assert.InDelta(t, 0.2775328, *zero.WilsonHigh, 0.0000001)
	assert.InDelta(t, 0.7224672, *all.WilsonLow, 0.0000001)
}

func TestQualityRateBoundsIncludeUnknown(t *testing.T) {
	property := func(input []byte) bool {
		// Values are counts materialized from a full-domain list of trial outcomes.
		choices := []int{0, 1, 2}
		trials := make([]int, len(input))
		for i, value := range input {
			trials[i] = choices[int(value)%len(choices)]
		}
		successes, unknown := 0, 0
		for _, outcome := range trials {
			if outcome == 1 {
				successes++
			}
			if outcome == 2 {
				unknown++
			}
		}
		got := qualityMeasure(successes, len(trials), unknown)
		if len(trials) == 0 {
			assert.Equal(t, qualityRate{}, got)
			return !t.Failed()
		}
		require.NotNil(t, got.Estimate)
		require.NotNil(t, got.Upper)
		assert.InDelta(t, float64(successes)/float64(len(trials)), *got.Estimate, 0)
		assert.InDelta(t, float64(successes+unknown)/float64(len(trials)), *got.Upper, 0)
		assert.GreaterOrEqual(t, *got.WilsonHigh, *got.Upper)
		assert.LessOrEqual(t, *got.WilsonLow, *got.Estimate)
		assert.False(t, math.IsNaN(*got.WilsonLow))
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityScoreAllTrialStatesConservePlannedDenominator(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"complete", "failed", "unjudged", "planned"}
		states := make([]string, len(input))
		for i, value := range input {
			states[i] = choices[int(value)%len(choices)]
		}
		var rows []qualityObservation
		unknown, completed, failed, pending, unjudged, missed := 0, 0, 0, 0, 0, 0
		for i, state := range states {
			row := qualityObservation{ID: fmt.Sprint(i), State: "completed", Expected: []string{"invoice"}, Case: fmt.Sprint(i)}
			switch state {
			case "failed":
				row.State = "failed"
				row.Error = "failure"
				failed++
				unknown++
			case "unjudged":
				unjudged++
				row.Findings = make([]StructuredFinding, 1)
				completed++
				unknown++
			case "planned":
				row.State = "planned"
				pending++
				unknown++
			default:
				completed++
				missed++
			}
			rows = append(rows, row)
		}
		got, err := qualitySummarize(rows, nil)
		require.NoError(t, err)
		assert.Equal(t, len(states), got.Planned)
		assert.Equal(t, len(states), got.Recall.Denominator)
		assert.Equal(t, unknown, got.Recall.Unknown)
		assert.Equal(t, completed, got.Completed)
		assert.Equal(t, failed, got.Failed)
		assert.Equal(t, pending, got.Pending)
		assert.Equal(t, unjudged, got.UnjudgedCases)
		assert.Equal(t, missed, got.ReviewMissed)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityControlStabilityReportsReflags(t *testing.T) {
	rows := []qualityObservation{
		{ID: "reflag", Case: "control", Variant: "fixed", State: "completed", Repeat: 1, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 1)},
		{ID: "clean", Case: "control", Variant: "fixed", State: "completed", Repeat: 2, Targets: []string{"invoice"}},
		{ID: "unjudged", Case: "control", Variant: "fixed", State: "completed", Repeat: 3, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 1)},
		{ID: "failed", Case: "control", Variant: "fixed", State: "failed", Repeat: 4, Targets: []string{"invoice"}, Error: "provider failure"},
		{ID: "pending", Case: "control", Variant: "fixed", Repeat: 5, Targets: []string{"invoice"}, State: "planned"},
	}
	summary, err := qualitySummarize(rows, map[string][]qualityJudgment{"reflag": {{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "Control reflags the mechanism."}}})
	require.NoError(t, err)
	assert.Equal(t, map[int][]string{1: {"invoice"}, 2: {}, 3: {}, 4: nil, 5: nil}, summary.Stability["control"].Matches)
	assert.Equal(t, map[int]string{1: "judged", 2: "judged", 3: "unjudged", 4: "failed", 5: "planned"}, summary.Stability["control"].States)
}

func TestQualityScoreConservesEveryFinding(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"invoice", "cursor", "ambiguous", "legitimate_extra", "other_false_positive", "unjudged", "unassigned"}
		labels := make([]string, len(input))
		for i, value := range input {
			labels[i] = choices[int(value)%len(choices)]
		}
		row := qualityObservation{State: "completed", Expected: []string{"invoice"}, Targets: []string{"invoice", "cursor"}, Findings: make([]StructuredFinding, len(labels))}
		var judgments []qualityJudgment
		for i, label := range labels {
			judgment := qualityJudgment{Finding: i + 1, Reason: "External source adjudication."}
			switch label {
			case "unassigned":
				continue
			case "invoice", "cursor":
				judgment.Mechanisms = []string{label}
			case "ambiguous":
				judgment.Mechanisms = []string{"invoice", "cursor"}
			default:
				judgment.Category = label
			}
			judgments = append(judgments, judgment)
		}
		got, err := qualityScore(row, judgments)
		require.NoError(t, err)
		assert.Equal(t, len(labels), got.Detected+got.MechanismFP+got.Duplicates+got.LegitimateExtras+got.OtherFalsePositives+got.UnjudgedFindings)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityPlanConservesRepeatDenominators(t *testing.T) {
	property := func(input []byte) bool {
		// Input length supplies positive repeat counts without an application limit.
		repeat := len(input) + 1
		rows, err := qualityPlan(repeat)
		require.NoError(t, err)
		ids := map[string]bool{}
		for i := range rows {
			ids[rows[i].ID] = true
			rows[i].State = "planned"
		}
		summary, err := qualitySummarize(rows, nil)
		require.NoError(t, err)
		assert.Len(t, ids, 8*repeat)
		assert.Equal(t, 2*repeat, summary.Recall.Denominator)
		assert.Equal(t, 2*repeat, summary.FixedFP.Denominator)
		assert.Equal(t, 2*repeat, summary.FixedFP.Unknown)
		assert.Equal(t, 2*repeat, summary.SafeFP.Denominator)
		assert.Equal(t, 2*repeat, summary.SafeFP.Unknown)
		assert.Equal(t, 3*repeat, summary.SynthesisLoss.Denominator)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualitySummaryRowPermutation(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"invoice", "cursor", "unjudged", "failed", "planned", "clean"}
		labels := make([]string, len(input))
		for i, value := range input {
			labels[i] = choices[int(value)%len(choices)]
		}
		var rows []qualityObservation
		judgments := map[string][]qualityJudgment{}
		for i, label := range labels {
			row := qualityObservation{ID: fmt.Sprint(i), Case: "repeats", Repeat: i + 1, Expected: []string{"invoice"}, Targets: []string{"invoice", "cursor"}}
			switch label {
			case "failed":
				row.Error = "provider failure"
			case "planned":
				row.State = "planned"
			case "unjudged":
				row.Findings = make([]StructuredFinding, 1)
			case "invoice", "cursor":
				row.Findings = make([]StructuredFinding, 1)
				judgments[row.ID] = []qualityJudgment{{Finding: 1, Mechanisms: []string{label}, Reason: "External source attribution."}}
			}
			rows = append(rows, row)
		}
		before, err := qualitySummarize(rows, judgments)
		require.NoError(t, err)
		slices.Reverse(rows)
		after, err := qualitySummarize(rows, judgments)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualitySummarySeparatesReviewMissesAndSynthesisLoss(t *testing.T) {
	rows := []qualityObservation{
		{ID: "review", Kind: "review", Expected: []string{"invoice"}, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 2)},
		{ID: "miss", Kind: "review", Expected: []string{"cursor"}, Targets: []string{"cursor"}},
		{ID: "synthesis", Kind: "synthesis", Expected: []string{"invoice", "cursor"}, Targets: []string{"invoice", "cursor"}, Findings: make([]StructuredFinding, 3)},
	}
	j := func(n int) []qualityJudgment {
		var out []qualityJudgment
		for i := 1; i <= n; i++ {
			out = append(out, qualityJudgment{Finding: i, Mechanisms: []string{"invoice"}, Reason: "same"})
		}
		return out
	}
	summary, err := qualitySummarize(rows, map[string][]qualityJudgment{"review": j(2), "synthesis": j(3)})
	require.NoError(t, err)
	assert.Equal(t, 1, summary.ReviewMissed)
	assert.Equal(t, 1, summary.Duplicates)
	assert.Equal(t, 2, summary.SynthesisDuplicates)
	assert.Equal(t, 1, summary.SynthesisLost)
	assert.Equal(t, 1, summary.SynthesisLoss.Numerator)
	assert.Equal(t, 2, summary.SynthesisLoss.Denominator)
	assert.Equal(t, []string{"cursor"}, summary.Cases["synthesis"].Missed)
}

func qualityPlannedTestRun(t *testing.T) qualityRun {
	t.Helper()
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	for i := range rows {
		rows[i].State = "planned"
	}
	return qualityRun{Manifest: qualityManifest{Version: qualityManifestVersion, Repeats: 1, PlannedInvocations: len(rows)}, Summary: qualitySummary{ScoringVersion: qualityScoringVersion}, Rows: rows}
}

func TestQualityLoadRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		alter     func(*qualityRun, string, []byte) []byte
		wantError bool
		completed bool
	}{
		{"planned and failed", func(r *qualityRun, _ string, doc []byte) []byte {
			r.Rows[3].State, r.Rows[3].Error = "failed", "provider error"
			return doc
		}, false, false},
		{"completed", nil, false, true},
		{"stripped", func(r *qualityRun, _ string, d []byte) []byte {
			r.Rows[0].Expected, r.Rows[0].Targets = nil, nil
			return d
		}, true, true},
		{"dropped", func(r *qualityRun, _ string, d []byte) []byte { r.Rows = r.Rows[1:]; return d }, true, true},
		{"count", func(r *qualityRun, _ string, d []byte) []byte { r.Manifest.PlannedInvocations++; return d }, true, true},
		{"relabelled", func(r *qualityRun, _ string, d []byte) []byte { r.Rows[0].Case = "other"; return d }, true, true},
		{"manifest version", func(r *qualityRun, _ string, d []byte) []byte { r.Manifest.Version++; return d }, true, true},
		{"scoring version", func(r *qualityRun, _ string, d []byte) []byte { r.Summary.ScoringVersion++; return d }, true, true},
		{"altered document", func(_ *qualityRun, _ string, _ []byte) []byte { return []byte("altered") }, true, true},
		{"missing document", func(_ *qualityRun, _ string, _ []byte) []byte { return nil }, true, true},
		{"schema version", func(r *qualityRun, _ string, _ []byte) []byte {
			d := []byte(`{"schema_version":999,"summary":"review","verdict":"pass","findings":[]}`)
			r.Rows[0].OutputHash = qualityHash(d)
			return d
		}, true, true},
		{"unknown state", func(r *qualityRun, _ string, d []byte) []byte { r.Rows[0].State = "typo"; return d }, true, true},
		{"empty state", func(r *qualityRun, _ string, d []byte) []byte { r.Rows[0].State = ""; return d }, true, true},
		{"failed without error", func(r *qualityRun, _ string, d []byte) []byte { r.Rows[0].State = "failed"; return d }, true, true},
		{"planned with error", func(r *qualityRun, _ string, d []byte) []byte {
			r.Rows[0].State, r.Rows[0].Error = "planned", "failure"
			return d
		}, true, true},
		{"completed with error", func(r *qualityRun, _ string, d []byte) []byte { r.Rows[0].Error = "failure"; return d }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			doc := StructuredReview{Summary: "review", Verdict: "fail", Findings: []StructuredFinding{{Severity: "high", Problem: "first", Fix: "fix first"}, {Severity: "high", Problem: "second", Fix: "fix second"}}}
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			run := qualityPlannedTestRun(t)
			if tc.completed {
				run.Rows[0].State, run.Rows[0].OutputHash = "completed", qualityHash(data)
				run.Rows[0].Findings = []StructuredFinding{{Problem: "second"}, {Problem: "first"}}
			}
			if tc.alter != nil {
				data = tc.alter(&run, dir, data)
			}
			if data != nil {
				require.NoError(t, os.WriteFile(filepath.Join(dir, run.Rows[0].ID+".document.json"), data, 0o600))
			}
			saved, err := json.Marshal(run)
			require.NoError(t, err)
			path := filepath.Join(dir, "run.json")
			require.NoError(t, os.WriteFile(path, saved, 0o600))
			got, err := qualityLoadRun(path)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.completed {
				assert.Equal(t, qualityHash(saved), got.Hash)
				assert.Equal(t, doc.Findings, got.Rows[0].Findings)
			}
		})
	}
}

func TestQualityRubricValidatesMechanisms(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "quality", "rubric.json"))
	require.NoError(t, err)
	require.NoError(t, qualityValidateRubric(data))
	for _, tc := range []struct{ name, old, replacement string }{
		{"missing", `"id": "cursor"`, `"id": ""`},
		{"extra", `"id": "cursor"`, `"id": "other"`},
		{"duplicate", `"id": "cursor"`, `"id": "invoice"`},
		{"empty trigger", `"trigger": "Tenant B requests an existing invoice owned by tenant A."`, `"trigger": ""`},
		{"unknown field", `"version": 1`, `"version": 1, "extra": true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(string(data), tc.old, tc.replacement, 1)
			require.NotEqual(t, string(data), changed)
			assert.Error(t, qualityValidateRubric([]byte(changed)))
		})
	}
	assert.NoError(t, qualityValidateRubric(append(slices.Clone(data), []byte("  \n\t")...)))
	require.Error(t, qualityValidateRubric(append(slices.Clone(data), []byte(" {}")...)))
	assert.Error(t, qualityValidateRubric(append(slices.Clone(data), []byte(" junk")...)))
}

func TestQualityAdjudicationPreservesExistingResults(t *testing.T) {
	dir := t.TempDir()
	first, err := qualitySaveAdjudication(dir, []byte("first"), []byte("result one"))
	require.NoError(t, err)
	again, err := qualitySaveAdjudication(dir, []byte("first"), []byte("result one"))
	require.NoError(t, err)
	assert.Equal(t, first, again)
	_, err = qualitySaveAdjudication(dir, []byte("first"), []byte("replacement"))
	require.Error(t, err)
	second, err := qualitySaveAdjudication(dir, []byte("second"), []byte("result two"))
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
	data, err := os.ReadFile(first)
	require.NoError(t, err)
	assert.Equal(t, "result one", string(data))
	data, err = os.ReadFile(second)
	require.NoError(t, err)
	assert.Equal(t, "result two", string(data))
}

func TestQualityAdjudicationBindsOutputAndActor(t *testing.T) {
	rows := []qualityObservation{{ID: "invoice-1", OutputHash: "current", State: "completed", Expected: []string{"invoice"}, Findings: make([]StructuredFinding, 1)}}
	input := qualityAdjudication{Actor: "independent-source-reviewer", Method: "external agent source review", Entries: map[string]qualityJudgedRow{"invoice-1": {OutputHash: "stale", Judgments: []qualityJudgment{{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "Ownership omitted."}}}}}
	_, err := qualityApplyJudgments(rows, input)
	require.Error(t, err)
	current := input.Entries["invoice-1"]
	current.OutputHash = "current"
	input.Entries["invoice-1"] = current
	got, err := qualityApplyJudgments(rows, input)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Recall.Numerator)
	input.Actor = ""
	_, err = qualityApplyJudgments(rows, input)
	require.Error(t, err)
	input.Actor = "reviewer"
	input.Method = " \u2003 "
	_, err = qualityApplyJudgments(rows, input)
	require.Error(t, err)
}
