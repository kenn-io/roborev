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
				assert.Equal(t, len(row.Expected), got.UnknownExpected)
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

func TestQualityScoreFailuresAndUnjudgedRemainInDenominator(t *testing.T) {
	rows := []qualityObservation{
		{ID: "failed", Expected: []string{"invoice"}, Error: "provider failure"},
		{ID: "unjudged", Expected: []string{"invoice"}, Findings: make([]StructuredFinding, 1)},
		{ID: "missed", Expected: []string{"invoice"}},
	}
	got, err := qualitySummarize(rows, nil)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal(3, got.Planned)
	assert.Equal(2, got.Completed)
	assert.Equal(1, got.Failed)
	assert.Equal(1, got.UnjudgedCases)
	assert.Equal(qualityRate{Numerator: 0, Denominator: 3, Unknown: 2, Estimate: new(0.0), Upper: new(2.0 / 3), WilsonLow: new(0.0), WilsonHigh: got.Recall.WilsonHigh}, got.Recall)
	assert.Equal(1, got.ReviewMissed)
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

func TestQualityRateEmptyUnavailable(t *testing.T) {
	assert.Equal(t, qualityRate{}, qualityMeasure(0, 0, 0))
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
			assert.Nil(t, got.Estimate)
			return !t.Failed()
		}
		require.NotNil(t, got.Estimate)
		require.NotNil(t, got.Upper)
		assert.InDelta(t, float64(successes)/float64(len(trials)), *got.Estimate, 0)
		assert.InDelta(t, float64(successes+unknown)/float64(len(trials)), *got.Upper, 0)
		assert.False(t, math.IsNaN(*got.WilsonLow))
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityScoreSynthesisCannotHideDistinctBug(t *testing.T) {
	row := qualityObservation{ID: "merge", Kind: "synthesis", Expected: []string{"invoice", "cursor"}, Targets: []string{"invoice", "cursor"}, Findings: make([]StructuredFinding, 1)}
	summary, err := qualitySummarize([]qualityObservation{row}, map[string][]qualityJudgment{"merge": {{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "Only the ownership mechanism remains."}}})
	require.NoError(t, err)
	assert.Equal(t, 1, summary.SynthesisLoss.Numerator)
	assert.Equal(t, 2, summary.SynthesisLoss.Denominator)
	assert.Equal(t, []string{"cursor"}, summary.Cases["merge"].Missed)
}

func TestQualityScoreAllTrialStatesConservePlannedDenominator(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"complete", "failed", "unjudged", "planned"}
		states := make([]string, len(input))
		for i, value := range input {
			states[i] = choices[int(value)%len(choices)]
		}
		var rows []qualityObservation
		unknown, completed, failed, pending := 0, 0, 0, 0
		for i, state := range states {
			row := qualityObservation{ID: fmt.Sprint(i), Expected: []string{"invoice"}, Case: fmt.Sprint(i)}
			switch state {
			case "failed":
				row.Error = "failure"
				failed++
				unknown++
			case "unjudged":
				row.Findings = make([]StructuredFinding, 1)
				completed++
				unknown++
			case "planned":
				row.State = "planned"
				pending++
				unknown++
			default:
				completed++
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
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityControlStabilityReportsReflags(t *testing.T) {
	for _, variant := range []string{"fixed", "safe"} {
		rows := []qualityObservation{
			{ID: "reflag", Case: "invoice/" + variant, Variant: variant, Repeat: 1, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 1)},
			{ID: "clean", Case: "invoice/" + variant, Variant: variant, Repeat: 2, Targets: []string{"invoice"}},
		}
		summary, err := qualitySummarize(rows, map[string][]qualityJudgment{"reflag": {{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "The control reflags the ownership mechanism."}}})
		require.NoError(t, err)
		assert.Equal(t, map[int][]string{1: {"invoice"}, 2: {}}, summary.Stability["invoice/"+variant].Matches)
	}
}

func TestQualityStabilityDistinguishesUnknownFromJudgedEmpty(t *testing.T) {
	rows := []qualityObservation{
		{ID: "clean", Case: "control", Repeat: 1, Targets: []string{"invoice"}},
		{ID: "unjudged", Case: "control", Repeat: 2, Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 1)},
		{ID: "failed", Case: "control", Repeat: 3, Targets: []string{"invoice"}, Error: "provider failure"},
		{ID: "pending", Case: "control", Repeat: 4, Targets: []string{"invoice"}, State: "planned"},
	}
	summary, err := qualitySummarize(rows, nil)
	require.NoError(t, err)
	assert.Equal(t, map[int]string{1: "judged", 2: "unjudged", 3: "failed", 4: "planned"}, summary.Stability["control"].States)
}

func TestQualityScoreConservesEveryFinding(t *testing.T) {
	property := func(input []byte) bool {
		choices := []string{"invoice", "cursor", "ambiguous", "legitimate_extra", "other_false_positive", "unjudged", "unassigned"}
		labels := make([]string, len(input))
		for i, value := range input {
			labels[i] = choices[int(value)%len(choices)]
		}
		row := qualityObservation{Expected: []string{"invoice"}, Targets: []string{"invoice", "cursor"}, Findings: make([]StructuredFinding, len(labels))}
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
		assert.Equal(t, 2*repeat, summary.SafeFP.Denominator)
		assert.Equal(t, 3*repeat, summary.SynthesisLoss.Denominator)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualityFailedControlRemainsUnknown(t *testing.T) {
	for _, variant := range []string{"fixed", "safe"} {
		summary, err := qualitySummarize([]qualityObservation{{ID: variant, Variant: variant, Targets: []string{"invoice"}, Error: "provider failure"}}, nil)
		require.NoError(t, err)
		rate := summary.FixedFP
		if variant == "safe" {
			rate = summary.SafeFP
		}
		assert.Equal(t, 0, rate.Numerator)
		assert.Equal(t, 1, rate.Denominator)
		assert.Equal(t, 1, rate.Unknown)
		require.NotNil(t, rate.Estimate)
		require.NotNil(t, rate.Upper)
		assert.Zero(t, *rate.Estimate)
		assert.InDelta(t, 1, *rate.Upper, 0)
	}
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

func TestQualityPlanRejectsNonpositiveRepeats(t *testing.T) {
	property := func(count int) bool {
		if count > 0 {
			count = -count
		}
		_, err := qualityPlan(count)
		require.Error(t, err)
		return !t.Failed()
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 2000}))
}

func TestQualitySummarySeparatesReviewMissesAndSynthesisLoss(t *testing.T) {
	rows := []qualityObservation{
		{ID: "review", Kind: "review", Expected: []string{"invoice"}},
		{ID: "synthesis", Kind: "synthesis", Expected: []string{"invoice", "cursor"}},
	}
	summary, err := qualitySummarize(rows, nil)
	require.NoError(t, err)
	data, err := json.Marshal(summary)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.Equal(t, float64(1), fields["ReviewMissed"])
	assert.Equal(t, float64(2), fields["SynthesisLost"])
}

func TestQualityLoadRunRejectsAlteredPlan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*qualityRun)
	}{
		{"stripped", func(r *qualityRun) { r.Rows[0].Expected, r.Rows[0].Targets = nil, nil }},
		{"dropped", func(r *qualityRun) { r.Rows = r.Rows[1:] }},
		{"count", func(r *qualityRun) { r.Manifest.PlannedInvocations++ }},
		{"relabelled", func(r *qualityRun) { r.Rows[0].Case = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := qualityPlannedTestRun(t)
			tc.alter(&run)
			data, err := json.Marshal(run)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "run.json")
			require.NoError(t, os.WriteFile(path, data, 0600))
			_, err = qualityLoadRun(path)
			assert.Error(t, err)
		})
	}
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

func TestQualityLoadRunVerifiesDocumentAndVersions(t *testing.T) {
	dir := t.TempDir()
	doc := StructuredReview{Summary: "review", Verdict: "fail", Findings: []StructuredFinding{{Severity: "high", Problem: "first", Fix: "fix first"}, {Severity: "high", Problem: "second", Fix: "fix second"}}}
	bytes, err := json.Marshal(doc)
	require.NoError(t, err)
	run := qualityPlannedTestRun(t)
	docpath := filepath.Join(dir, run.Rows[0].ID+".document.json")
	require.NoError(t, os.WriteFile(docpath, bytes, 0600))
	run.Rows[0].State, run.Rows[0].OutputHash = "completed", qualityHash(bytes)
	run.Rows[0].Findings = []StructuredFinding{{Problem: "second"}, {Problem: "first"}}
	path := filepath.Join(dir, "run.json")
	save := func() {
		data, err := json.Marshal(run)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
	save()
	got, err := qualityLoadRun(path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, qualityHash(data), got.Hash)
	assert.Equal(t, doc.Findings, got.Rows[0].Findings)
	summary, err := qualityApplyJudgments(got.Rows, qualityAdjudication{Actor: "reviewer", Method: "source review", Entries: map[string]qualityJudgedRow{got.Rows[0].ID: {OutputHash: qualityHash(bytes), Judgments: []qualityJudgment{{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "first finding"}}}}})
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Recall.Numerator)

	run.Manifest.Version++
	save()
	_, err = qualityLoadRun(path)
	assert.Error(t, err)
	run.Manifest.Version--
	run.Summary.ScoringVersion++
	save()
	_, err = qualityLoadRun(path)
	assert.Error(t, err)
	run.Summary.ScoringVersion--
	save()
	require.NoError(t, os.WriteFile(docpath, []byte("altered"), 0600))
	_, err = qualityLoadRun(path)
	assert.Error(t, err)
	require.NoError(t, os.Remove(docpath))
	_, err = qualityLoadRun(path)
	assert.Error(t, err)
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

func TestQualityRejectsInvalidSavedStatesAndDocumentSchema(t *testing.T) {
	dir := t.TempDir()
	doc := []byte(`{"schema_version":999,"summary":"review","verdict":"pass","findings":[]}`)
	run := qualityPlannedTestRun(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, run.Rows[0].ID+".document.json"), doc, 0600))
	run.Rows[0].OutputHash = qualityHash(doc)
	path := filepath.Join(dir, "run.json")
	for _, tc := range []struct{ state, failure string }{{"completed", ""}, {"typo", ""}, {"", ""}, {"failed", ""}, {"planned", "failure"}, {"completed", "failure"}} {
		t.Run(tc.state+tc.failure, func(t *testing.T) {
			run.Rows[0].State, run.Rows[0].Error = tc.state, tc.failure
			data, err := json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0600))
			_, err = qualityLoadRun(path)
			assert.Error(t, err)
		})
	}
}

func TestQualityRubricRejectsTrailingData(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "quality", "rubric.json"))
	require.NoError(t, err)
	assert.NoError(t, qualityValidateRubric(append(slices.Clone(data), []byte("  \n\t")...)))
	assert.Error(t, qualityValidateRubric(append(slices.Clone(data), []byte(" {}")...)))
	assert.Error(t, qualityValidateRubric(append(slices.Clone(data), []byte(" junk")...)))
}

func TestQualitySummarySeparatesDuplicateKinds(t *testing.T) {
	rows := []qualityObservation{{ID: "review", Kind: "review", Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 2)}, {ID: "synthesis", Kind: "synthesis", Targets: []string{"invoice"}, Findings: make([]StructuredFinding, 3)}}
	j := func(n int) []qualityJudgment {
		var out []qualityJudgment
		for i := 1; i <= n; i++ {
			out = append(out, qualityJudgment{Finding: i, Mechanisms: []string{"invoice"}, Reason: "same"})
		}
		return out
	}
	summary, err := qualitySummarize(rows, map[string][]qualityJudgment{"review": j(2), "synthesis": j(3)})
	require.NoError(t, err)
	data, err := json.Marshal(summary)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.Equal(t, float64(1), fields["Duplicates"])
	assert.Equal(t, float64(2), fields["SynthesisDuplicates"])
}

func TestQualityLoadRunAcceptsPlannedAndFailed(t *testing.T) {
	run := qualityPlannedTestRun(t)
	run.Rows[3].State, run.Rows[3].Error = "failed", "provider error"
	data, err := json.Marshal(run)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "run.json")
	require.NoError(t, os.WriteFile(path, data, 0600))
	loaded, err := qualityLoadRun(path)
	require.NoError(t, err)
	summary, err := qualitySummarize(loaded.Rows, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.Recall.Denominator)
	assert.Equal(t, 2, summary.Recall.Unknown)
	assert.Equal(t, len(run.Rows)-1, summary.Pending)
	assert.Equal(t, 1, summary.Failed)
}
