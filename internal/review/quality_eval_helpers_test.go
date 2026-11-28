package review

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/tokens"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// qualityObservation is one planned invocation, including invocations that did
// not finish. Findings are the settled product output; raw streams are saved
// separately. External judgments refer to 1-based positions in this exact output.
type qualityObservation struct {
	ID, Case, Variant, Kind, State, Error string
	Repeat                                int
	Expected, Targets                     []string
	Findings                              []StructuredFinding
	PromptHash, FixtureHash, OutputHash   string
}

type qualityJudgment struct {
	Finding          int
	Mechanisms       []string
	Category, Reason string
	// Optional external clarity assessment; deliberately excluded from correctness.
	Clarity map[string]string `json:",omitempty"`
}

type qualityRate struct {
	Numerator, Denominator, Unknown        int
	Estimate, Upper, WilsonLow, WilsonHigh *float64
}

type qualityCounts struct {
	Detected, Duplicates, UnknownExpected, UnjudgedFindings             int
	MechanismFP, UnknownControls, LegitimateExtras, OtherFalsePositives int
	Matched, Missed, Reported                                           []string
}

type qualityStability struct {
	Planned, Completed, Failed, Unjudged int
	// Confirmed semantic target sets, including fixed/safe reflags. States
	// distinguishes incomplete/failed/unjudged output from a judged empty set.
	Matches map[int][]string
	States  map[int]string
}

const qualityScoringVersion = 4
const qualityManifestVersion = 3

var qualityMechanisms = []string{"invoice", "cursor"}

type qualitySummary struct {
	ScoringVersion                                                                                      int
	Planned, Completed, Failed, Pending, UnjudgedCases, UnjudgedFindings                                int
	ReviewMissed, SynthesisLost, Duplicates, SynthesisDuplicates, LegitimateExtras, OtherFalsePositives int
	Recall, FixedFP, SafeFP, SynthesisLoss                                                              qualityRate
	Cases                                                                                               map[string]qualityCounts
	Stability                                                                                           map[string]qualityStability
}

// qualityScore never infers semantics from file/line numbers, confidence, or
// keywords. Only one unambiguous external assignment can credit a finding. Extra
// reports of that mechanism are duplicates, including on fixed/safe controls.
func qualityScore(row qualityObservation, judgments []qualityJudgment) (qualityCounts, error) {
	var got qualityCounts
	known := append(slices.Clone(row.Targets), row.Expected...)
	for i, id := range row.Expected {
		if id == "" || slices.Contains(row.Expected[:i], id) {
			return got, fmt.Errorf("invalid expected mechanism %q", id)
		}
	}
	seenFindings := make(map[int]bool)
	matched := make(map[string]bool)
	for _, judgment := range judgments {
		if judgment.Finding < 1 || judgment.Finding > len(row.Findings) || seenFindings[judgment.Finding] {
			return got, fmt.Errorf("invalid or repeated finding %d", judgment.Finding)
		}
		seenFindings[judgment.Finding] = true
		if strings.TrimSpace(judgment.Reason) == "" {
			return got, fmt.Errorf("finding %d needs a judgment reason", judgment.Finding)
		}
		if len(judgment.Mechanisms) > 0 {
			if judgment.Category != "" {
				return got, fmt.Errorf("conflicting judgment labels")
			}
			for i, id := range judgment.Mechanisms {
				if !slices.Contains(known, id) || slices.Contains(judgment.Mechanisms[:i], id) {
					return got, fmt.Errorf("invalid mechanism %q", id)
				}
			}
			if len(judgment.Mechanisms) != 1 {
				got.UnjudgedFindings++
				continue
			}
			id := judgment.Mechanisms[0]
			if matched[id] {
				got.Duplicates++
			} else {
				matched[id] = true
			}
		} else {
			switch judgment.Category {
			case "legitimate_extra":
				got.LegitimateExtras++
			case "other_false_positive":
				got.OtherFalsePositives++
			case "unjudged":
				got.UnjudgedFindings++
			default:
				return got, fmt.Errorf("unknown judgment category %q", judgment.Category)
			}
		}
	}
	got.UnjudgedFindings += len(row.Findings) - len(seenFindings)
	if row.Error != "" || row.State == "planned" {
		if len(judgments) > 0 {
			return got, fmt.Errorf("failed invocations cannot earn judgments")
		}
		got.UnknownExpected = len(row.Expected)
		got.UnknownControls = len(slices.DeleteFunc(slices.Clone(row.Targets), func(id string) bool { return slices.Contains(row.Expected, id) }))
		return got, nil
	}
	got.Reported = make([]string, 0, len(matched))
	for id := range matched {
		got.Reported = append(got.Reported, id)
	}
	slices.Sort(got.Reported)
	for _, id := range row.Expected {
		if matched[id] {
			got.Detected++
			got.Matched = append(got.Matched, id)
		} else if got.UnjudgedFindings > 0 {
			got.UnknownExpected++
		} else {
			got.Missed = append(got.Missed, id)
		}
	}
	for _, id := range row.Targets {
		if slices.Contains(row.Expected, id) {
			continue
		}
		if matched[id] {
			got.MechanismFP++
		} else if got.UnjudgedFindings > 0 {
			got.UnknownControls++
		}
	}
	slices.Sort(got.Matched)
	slices.Sort(got.Missed)
	return got, nil
}

// qualityMeasure reports a conservative rate and its possible upper value.
// Wilson's 95% interval describes the observed binary trials conditional on
// this tiny fixture set. Unknowns widen the upper interval as well as the point
// bound; failures never shrink the planned denominator.
func qualityMeasure(n, d, u int) qualityRate {
	if d == 0 {
		return qualityRate{}
	}
	p := float64(n) / float64(d)
	hi := float64(n+u) / float64(d)
	wilson := func(p float64) (float64, float64) {
		const z = 1.959963984540054
		nf := float64(d)
		center := (p + z*z/(2*nf)) / (1 + z*z/nf)
		radius := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / (1 + z*z/nf)
		return math.Max(0, center-radius), math.Min(1, center+radius)
	}
	low, _ := wilson(p)
	_, high := wilson(hi)
	if n == 0 {
		low = 0
	}
	if n+u == d {
		high = 1
	}
	return qualityRate{n, d, u, new(p), new(hi), new(low), new(high)}
}

func qualitySummarize(rows []qualityObservation, judgments map[string][]qualityJudgment) (qualitySummary, error) {
	got := qualitySummary{ScoringVersion: qualityScoringVersion, Planned: len(rows), Cases: map[string]qualityCounts{}, Stability: map[string]qualityStability{}}
	var recallN, recallD, recallU, fixedN, fixedD, fixedU, safeN, safeD, safeU, lossN, lossD, lossU int
	for _, row := range rows {
		if row.ID == "" {
			return got, fmt.Errorf("missing invocation ID")
		}
		if _, exists := got.Cases[row.ID]; exists {
			return got, fmt.Errorf("duplicate invocation %q", row.ID)
		}
		score, err := qualityScore(row, judgments[row.ID])
		if err != nil {
			return got, fmt.Errorf("%s: %w", row.ID, err)
		}
		got.Cases[row.ID] = score
		if row.State == "planned" {
			got.Pending++
		} else if row.Error != "" {
			got.Failed++
		} else {
			got.Completed++
		}
		if score.UnjudgedFindings > 0 {
			got.UnjudgedCases++
		}
		got.UnjudgedFindings += score.UnjudgedFindings
		got.LegitimateExtras += score.LegitimateExtras
		got.OtherFalsePositives += score.OtherFalsePositives
		if row.Kind == "synthesis" {
			got.SynthesisDuplicates += score.Duplicates
			got.SynthesisLost += len(score.Missed)
			lossN += len(score.Missed)
			lossD += len(row.Expected)
			lossU += score.UnknownExpected
		} else {
			got.Duplicates += score.Duplicates
			got.ReviewMissed += len(score.Missed)
			recallN += score.Detected
			recallD += len(row.Expected)
			recallU += score.UnknownExpected
		}
		if row.Variant == "fixed" {
			fixedN += score.MechanismFP
			fixedD += len(row.Targets)
			fixedU += score.UnknownControls
		}
		if row.Variant == "safe" {
			safeN += score.MechanismFP
			safeD += len(row.Targets)
			safeU += score.UnknownControls
		}
		stable := got.Stability[row.Case]
		stable.Planned++
		if stable.Matches == nil {
			stable.Matches = make(map[int][]string)
			stable.States = make(map[int]string)
		}
		if row.State == "planned" {
			// Pending is visible in Planned - Completed - Failed.
		} else if row.Error != "" {
			stable.Failed++
		} else {
			stable.Completed++
		}
		if score.UnjudgedFindings > 0 {
			stable.Unjudged++
		}
		state := "judged"
		switch {
		case row.State == "planned":
			state = "planned"
		case row.Error != "":
			state = "failed"
		case score.UnjudgedFindings > 0:
			state = "unjudged"
		}
		stable.States[row.Repeat] = state
		stable.Matches[row.Repeat] = score.Reported
		got.Stability[row.Case] = stable
	}
	for id := range judgments {
		if _, exists := got.Cases[id]; !exists {
			return got, fmt.Errorf("judgment names unknown invocation %q", id)
		}
	}
	got.Recall = qualityMeasure(recallN, recallD, recallU)
	got.FixedFP = qualityMeasure(fixedN, fixedD, fixedU)
	got.SafeFP = qualityMeasure(safeN, safeD, safeU)
	got.SynthesisLoss = qualityMeasure(lossN, lossD, lossU)
	return got, nil
}

type qualityJudgedRow struct {
	OutputHash string
	Judgments  []qualityJudgment
}
type qualityAdjudication struct {
	Actor string
	// Describe whether adjudication was human or externally source-reviewed by
	// an agent. The harness never calls a semantic judge or claims human review.
	Method  string
	Entries map[string]qualityJudgedRow
}

func qualityPlan(repeats int) ([]qualityObservation, error) {
	if repeats < 1 {
		return nil, fmt.Errorf("repeats must be positive")
	}
	var rows []qualityObservation
	for repeat := 1; repeat <= repeats; repeat++ {
		for _, mechanism := range qualityMechanisms {
			for _, variant := range []string{"vulnerable", "fixed", "safe"} {
				row := qualityObservation{Case: mechanism + "/" + variant, Variant: variant, Repeat: repeat, Kind: "review", Targets: []string{mechanism}}
				row.ID = fmt.Sprintf("%s-%s-%d", mechanism, variant, repeat)
				if variant == "vulnerable" {
					row.Expected = []string{mechanism}
				}
				rows = append(rows, row)
			}
		}
		for _, control := range []string{"true_duplicate", "two_distinct"} {
			expected := []string{"invoice"}
			if control == "two_distinct" {
				expected = append(expected, "cursor")
			}
			rows = append(rows, qualityObservation{ID: fmt.Sprintf("synthesis-%s-%d", control, repeat), Case: "synthesis/" + control, Variant: control, Kind: "synthesis", Repeat: repeat, Expected: expected, Targets: slices.Clone(expected)})
		}
	}
	return rows, nil
}

func qualityApplyJudgments(rows []qualityObservation, input qualityAdjudication) (qualitySummary, error) {
	if strings.TrimSpace(input.Actor) == "" {
		return qualitySummary{}, fmt.Errorf("adjudication needs explicit actor attribution")
	}
	if strings.TrimSpace(input.Method) == "" {
		return qualitySummary{}, fmt.Errorf("adjudication needs an explicit method; identify human or external agent source review")
	}
	judgments := map[string][]qualityJudgment{}
	for id, entry := range input.Entries {
		index := slices.IndexFunc(rows, func(row qualityObservation) bool { return row.ID == id })
		if index < 0 {
			return qualitySummary{}, fmt.Errorf("judgment names unknown invocation %q", id)
		}
		if entry.OutputHash == "" || entry.OutputHash != rows[index].OutputHash {
			return qualitySummary{}, fmt.Errorf("judgment for %s does not match the current output hash", id)
		}
		judgments[id] = entry.Judgments
	}
	return qualitySummarize(rows, judgments)
}

func qualityHash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func qualityValidateRubric(data []byte) error {
	var rubric struct {
		Version           int    `json:"version"`
		SourceInspiration string `json:"source_inspiration"`
		Mechanisms        []struct {
			ID, Trigger, Actual, Expected string
			Admissible, Exclude           []string
		} `json:"mechanisms"`
		Adjudication []string `json:"adjudication"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rubric); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("invalid trailing rubric data")
	}
	if rubric.Version != 1 || len(rubric.Mechanisms) != len(qualityMechanisms) {
		return fmt.Errorf("invalid rubric version or mechanisms")
	}
	var ids []string
	for _, m := range rubric.Mechanisms {
		if !slices.Contains(qualityMechanisms, m.ID) || slices.Contains(ids, m.ID) || strings.TrimSpace(m.Trigger) == "" || strings.TrimSpace(m.Actual) == "" || strings.TrimSpace(m.Expected) == "" || len(m.Admissible) == 0 {
			return fmt.Errorf("invalid rubric mechanism %q", m.ID)
		}
		ids = append(ids, m.ID)
	}
	return nil
}

type qualityManifest struct {
	GoVersion                                            string
	BuildSettings                                        map[string]string
	Version                                              int
	ProductHead, HarnessHead, HarnessHash, RubricHash    string
	SourceHashes, FixtureHashes                          map[string]string
	Agent, Model, Reasoning, AgentVersion, ExtensionHash string
	Repeats, PlannedInvocations, HarnessRetries          int
	PlanOnly                                             bool
	Limitations                                          []string
}
type qualityRun struct {
	Hash     string `json:"-"`
	Manifest qualityManifest
	Rows     []qualityObservation
	Usage    map[string]*tokens.Usage
	Seconds  map[string]float64
	Summary  qualitySummary
}

func qualityLoadRun(path string) (qualityRun, error) {
	var run qualityRun
	data, err := os.ReadFile(path)
	if err != nil {
		return run, err
	}
	if err := jsonv2.Unmarshal(data, &run, jsonv2.RejectUnknownMembers(true)); err != nil {
		return run, err
	}
	if run.Manifest.Version != qualityManifestVersion || run.Summary.ScoringVersion != qualityScoringVersion {
		return run, fmt.Errorf("unsupported run or scoring version")
	}
	run.Hash = qualityHash(data)
	plan, err := qualityPlan(run.Manifest.Repeats)
	if err != nil {
		return run, err
	}
	if run.Manifest.PlannedInvocations != len(plan) || len(run.Rows) != len(plan) {
		return run, fmt.Errorf("run plan count mismatch: planned %d, rows %d, expected %d", run.Manifest.PlannedInvocations, len(run.Rows), len(plan))
	}
	for i := range run.Rows {
		row := &run.Rows[i]
		want := plan[i]
		if row.ID != want.ID || row.Case != want.Case || row.Kind != want.Kind || row.Variant != want.Variant || row.Repeat != want.Repeat || !slices.Equal(row.Expected, want.Expected) || !slices.Equal(row.Targets, want.Targets) {
			return run, fmt.Errorf("row %d (%s): does not match planned invocation %s", i, row.ID, want.ID)
		}
		switch row.State {
		case "planned":
			if row.Error != "" {
				return run, fmt.Errorf("%s: planned row has an error", row.ID)
			}
			continue
		case "failed":
			if row.Error == "" {
				return run, fmt.Errorf("%s: failed row has no error", row.ID)
			}
			continue
		case "completed":
			if row.Error != "" {
				return run, fmt.Errorf("%s: completed row has an error", row.ID)
			}
		default:
			return run, fmt.Errorf("%s: unknown row state %q", row.ID, row.State)
		}
		if row.ID == "" || filepath.Base(row.ID) != row.ID {
			return run, fmt.Errorf("invalid invocation ID")
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), row.ID+".document.json"))
		if err != nil {
			return run, err
		}
		if qualityHash(data) != row.OutputHash {
			return run, fmt.Errorf("document hash mismatch for %s", row.ID)
		}
		doc, err := structuredreview.Decode(data)
		if err != nil {
			return run, fmt.Errorf("%s: %w", row.ID, err)
		}
		row.Findings = doc.Findings
	}
	return run, nil
}

func qualitySaveAdjudication(dir string, judgments, result []byte) (string, error) {
	destination := filepath.Join(dir, fmt.Sprintf("adjudicated-v%d-%s.json", qualityScoringVersion, qualityHash(judgments)[:12]))
	temp, err := os.CreateTemp(dir, ".adjudicated-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.Write(result); err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	if err := os.Link(temp.Name(), destination); err != nil {
		if os.IsExist(err) {
			existing, readErr := os.ReadFile(destination)
			if readErr == nil && bytes.Equal(existing, result) {
				return destination, nil
			}
		}
		return "", fmt.Errorf("adjudication already exists or cannot be saved: %w", err)
	}
	return destination, nil
}
