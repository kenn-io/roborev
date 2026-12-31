package reports

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// RefuteReasonCounts partitions effective refuted findings into four reasons:
// FalsePositive + Spurious + RiskAccepted + Unspecified == Refuted.
// Absent, Invalid, and Conflicting report reason coverage and anomaly counts
// (Invalid and Conflicting also include incoherent unlabeled K findings).
type RefuteReasonCounts struct {
	FalsePositive int `json:"false_positive"`
	Spurious      int `json:"spurious"`
	RiskAccepted  int `json:"risk_accepted"`
	Unspecified   int `json:"unspecified"`
	Absent        int `json:"absent"`
	Invalid       int `json:"invalid"`
	Conflicting   int `json:"conflicting"`
}

// Total returns the sum of the four mutually exclusive refute reason buckets.
func (r RefuteReasonCounts) Total() int {
	return r.FalsePositive + r.Spurious + r.RiskAccepted + r.Unspecified
}

// FindingKataSource identifies an eligible local failing review for Kata lookup.
type FindingKataSource struct {
	JobID        int64
	ReviewUUID   string
	FindingCount int
	KataPolicy   string
	KataIssueUID string
	Synced       bool
	AsOf         time.Time
}

// FindingKataReply carries a reply already decoded and evidence-validated by
// internal/kata.DecodeCommentBody.
type FindingKataReply struct {
	UID           string
	TargetUID     string
	Author        string
	Teammate      string
	Kind          string
	CreatedAt     time.Time
	EditedAt      *time.Time
	Reason        string
	ReasonState   string
	Evidence      string
	EvidenceValid bool
}

// FindingKataFinding carries validated finding-root identity and replies from Kata.
type FindingKataFinding struct {
	Index        int
	RootUID      string
	CreatedAt    time.Time
	EditedAt     *time.Time
	VersionValid bool
	Replies      []FindingKataReply
}

// FindingKataReview is the read outcome for one eligible local review in Kata.
type FindingKataReview struct {
	Source      FindingKataSource
	Complete    bool
	Unavailable bool
	Stale       bool
	Findings    []FindingKataFinding
}

// FindingKataCoverage reports Kata reply coverage when Kata is enabled for a
// local summary or insights query. Nil when Kata is disabled or skipped.
type FindingKataCoverage struct {
	State           string `json:"state" enum:"available,partial,unavailable"`
	Eligible        int    `json:"eligible"`
	Mapped          int    `json:"mapped"`
	Readable        int    `json:"readable"`
	Labeled         int    `json:"labeled"`
	Refutes         int    `json:"refutes"`
	ExplicitReasons int    `json:"explicit_reasons"`
	Unmapped        int    `json:"unmapped"`
	Unavailable     int    `json:"unavailable"`
	Incomplete      int    `json:"incomplete"`
	Stale           int    `json:"stale"`
	Invalid         int    `json:"invalid"`
	Conflicting     int    `json:"conflicting"`
	Excluded        int    `json:"excluded"`
	Edited          int    `json:"edited"`
}

func kataEligible(r *findingReview) bool {
	if r.doc == nil || !r.failed || r.reviewUUID == "" {
		return false
	}
	return !(storage.ReviewJob{Source: r.source, CIBaseBranch: r.ciBase}).IsCIReview()
}

// KataSources returns the local failing reviews eligible for Kata reply lookup.
func (f *FindingStats) KataSources() []FindingKataSource {
	var sources []FindingKataSource
	for _, r := range f.retained {
		if kataEligible(r) {
			sources = append(sources, FindingKataSource{
				JobID:        r.id,
				ReviewUUID:   r.reviewUUID,
				FindingCount: len(r.doc.Findings),
				KataPolicy:   r.kataPolicy,
				KataIssueUID: r.kataIssueUID,
				Synced:       r.kataSynced,
				AsOf:         f.AsOf,
			})
		}
	}
	return sources
}

func (f *FindingStats) resetKataCoverage() {
	cov := &FindingKataCoverage{State: "unavailable"}
	for _, r := range f.retained {
		if kataEligible(r) {
			cov.Eligible += len(r.evidence)
		}
	}
	cov.Unavailable = cov.Eligible
	f.Kata = cov
}

// ApplyKata folds decoded Kata finding replies into the retained snapshot and
// recomputes all aggregates. Unavailable, incomplete, stale, or unmapped reviews
// retain their local rebuttal outcomes.
func (f *FindingStats) ApplyKata(inputs []FindingKataReview) {
	f.resetKataCoverage()
	byUUID := make(map[string]FindingKataReview, len(inputs))
	for _, input := range inputs {
		byUUID[input.Source.ReviewUUID] = input
	}
	for _, r := range f.retained {
		r.evidence = append([]FindingEvidence(nil), r.localEvidence...)
		if !kataEligible(r) {
			continue
		}
		input, ok := byUUID[r.reviewUUID]
		if !ok || input.Unavailable {
			continue
		}
		n := len(r.evidence)
		if input.Stale || input.Source.ReviewUUID != r.reviewUUID {
			f.Kata.Stale += n
			continue
		}
		if !input.Complete {
			f.Kata.Incomplete += n
			continue
		}
		f.Kata.Unavailable -= n
		f.Kata.State = "available"
		matches := make(map[int][]FindingKataFinding, len(input.Findings))
		for _, found := range input.Findings {
			if !f.AsOf.IsZero() && !found.CreatedAt.IsZero() && found.CreatedAt.After(f.AsOf) {
				continue
			}
			matches[found.Index] = append(matches[found.Index], found)
		}
		for i := range r.evidence {
			candidates := matches[i]
			if len(candidates) == 0 {
				f.Kata.Unmapped++
				continue
			}
			if len(candidates) == 1 && !f.AsOf.IsZero() && candidates[0].EditedAt != nil && candidates[0].EditedAt.After(f.AsOf) {
				f.Kata.Edited++
				f.Kata.Unavailable++
				continue
			}
			if len(candidates) != 1 || !candidates[0].VersionValid || candidates[0].RootUID == "" {
				f.Kata.Stale++
				f.Kata.Unavailable++
				continue
			}
			f.Kata.Mapped++
			reduced := reduceKataFinding(candidates[0], f.AsOf)
			if reduced.edited {
				f.Kata.Edited++
			}
			if reduced.unavailable {
				f.Kata.Unavailable++
				continue
			}
			f.Kata.Readable++
			label := reduced.evidence
			r.evidence[i].KataRootUID = label.KataRootUID
			if label.Tier == "" {
				continue
			}
			old := r.evidence[i]
			label.JobID = old.JobID
			label.ReviewUUID = old.ReviewUUID
			label.Index = old.Index
			label.Finding = old.Finding
			label.AssessmentJobID = old.AssessmentJobID
			label.AssessmentUUID = old.AssessmentUUID
			label.RExplanation = old.Explanation
			if old.Tier == "R" {
				label.ROutcome = old.Outcome
			}
			r.evidence[i] = label
			switch label.ReasonState {
			case "invalid":
				f.Kata.Invalid++
			case "conflicting":
				f.Kata.Conflicting++
			}
			switch label.Outcome {
			case "confirmed":
				f.Kata.Labeled++
			case "refuted":
				f.Kata.Labeled++
				f.Kata.Refutes++
				if label.ReasonState == "explicit" {
					f.Kata.ExplicitReasons++
				}
			case "superseded":
				f.Kata.Excluded++
			}
		}
	}
	if f.Kata.Unavailable > 0 && f.Kata.State == "available" {
		f.Kata.State = "partial"
		if f.Kata.Unavailable == f.Kata.Eligible {
			f.Kata.State = "unavailable"
		}
	}
	f.aggregateFindings()
}

type kataFindingReduction struct {
	evidence    FindingEvidence
	unavailable bool
	edited      bool
}

func reduceKataFinding(input FindingKataFinding, asOf time.Time) kataFindingReduction {
	if !asOf.IsZero() && input.EditedAt != nil && input.EditedAt.After(asOf) {
		return kataFindingReduction{unavailable: true, edited: true}
	}
	result := FindingEvidence{
		Outcome:     "unlabeled",
		Reason:      "unspecified",
		ReasonState: "absent",
		KataRootUID: input.RootUID,
	}
	type actor struct{ author, teammate string }
	withdrawn := map[actor]map[string]bool{}
	withdrawnPostCutoffEdit := map[actor]map[string]bool{}
	editedBeforeCutoff := input.EditedAt != nil && (asOf.IsZero() || !input.EditedAt.After(asOf))
	for _, r := range input.Replies {
		if !asOf.IsZero() && r.CreatedAt.After(asOf) {
			continue
		}
		if r.EditedAt != nil && (asOf.IsZero() || !r.EditedAt.After(asOf)) {
			editedBeforeCutoff = true
		}
		if r.Kind != "supersede" || r.TargetUID == "" || strings.EqualFold(r.TargetUID, input.RootUID) {
			continue
		}
		if r.UID == "" || r.Author == "" || r.CreatedAt.IsZero() {
			continue
		}
		key := actor{r.Author, r.Teammate}
		target := strings.ToLower(r.TargetUID)
		if !asOf.IsZero() && r.EditedAt != nil && r.EditedAt.After(asOf) {
			if withdrawnPostCutoffEdit[key] == nil {
				withdrawnPostCutoffEdit[key] = map[string]bool{}
			}
			withdrawnPostCutoffEdit[key][target] = true
			continue
		}
		if !r.EvidenceValid {
			continue
		}
		if withdrawn[key] == nil {
			withdrawn[key] = map[string]bool{}
		}
		withdrawn[key][target] = true
	}
	latest := map[actor]FindingKataReply{}
	for _, r := range input.Replies {
		if !asOf.IsZero() && r.CreatedAt.After(asOf) {
			continue
		}
		if !strings.EqualFold(r.TargetUID, input.RootUID) || (r.Kind != "confirm" && r.Kind != "refute" && r.Kind != "supersede") {
			continue
		}
		key := actor{r.Author, r.Teammate}
		uidKey := strings.ToLower(r.UID)
		if withdrawn[key][uidKey] {
			continue
		}
		prev, ok := latest[key]
		if !ok || r.CreatedAt.After(prev.CreatedAt) || (r.CreatedAt.Equal(prev.CreatedAt) && r.UID > prev.UID) {
			latest[key] = r
		}
	}
	for _, r := range latest {
		result.KataReplies = append(result.KataReplies, r)
	}
	slices.SortFunc(result.KataReplies, func(a, b FindingKataReply) int { return cmp.Compare(a.UID, b.UID) })
	if len(latest) == 0 {
		return kataFindingReduction{evidence: result, edited: editedBeforeCutoff}
	}
	if !asOf.IsZero() {
		for _, r := range result.KataReplies {
			key := actor{r.Author, r.Teammate}
			if (r.EditedAt != nil && r.EditedAt.After(asOf)) || withdrawnPostCutoffEdit[key][strings.ToLower(r.UID)] {
				// Kata stores only the current body after an edit; evidence or
				// withdrawal validity as of asOf cannot be recovered afterward.
				return kataFindingReduction{unavailable: true, edited: true}
			}
		}
	}
	result.Tier = "K"
	kind, reason, state := "", "", ""
	invalid, conflicting, reasonConflict := false, false, false
	for _, r := range result.KataReplies {
		validReason := r.ReasonState == "absent" || (r.Kind == "refute" && r.ReasonState == "explicit" && r.Reason != "")
		if r.UID == "" || r.Author == "" || r.CreatedAt.IsZero() || !validReason || !r.EvidenceValid {
			invalid = true
		}
		if kind != "" && kind != r.Kind {
			conflicting = true
		}
		kind = r.Kind
		current := r.Reason
		if r.ReasonState == "absent" {
			current = "unspecified"
		}
		if reason != "" && (reason != current || state != r.ReasonState) {
			reasonConflict = true
		}
		reason, state = current, r.ReasonState
	}
	if invalid {
		result.ReasonState = "invalid"
		return kataFindingReduction{evidence: result, edited: editedBeforeCutoff}
	}
	if conflicting {
		result.ReasonState = "conflicting"
		return kataFindingReduction{evidence: result, edited: editedBeforeCutoff}
	}
	switch kind {
	case "confirm":
		result.Outcome = "confirmed"
	case "refute":
		result.Outcome = "refuted"
		result.Reason = reason
		result.ReasonState = state
	case "supersede":
		result.Outcome = "superseded"
	}
	if kind == "refute" && reasonConflict {
		result.Reason = "unspecified"
		result.ReasonState = "conflicting"
	}
	return kataFindingReduction{evidence: result, edited: editedBeforeCutoff}
}

func addFindingEvidence(c *FindingOutcomeCounts, e FindingEvidence) {
	addFindingOutcome(c, e.Outcome)
	switch e.ReasonState {
	case "invalid":
		c.RefuteReasons.Invalid++
	case "conflicting":
		c.RefuteReasons.Conflicting++
	}
	if e.Outcome != "refuted" {
		return
	}
	switch e.Reason {
	case "false-positive":
		c.RefuteReasons.FalsePositive++
	case "spurious":
		c.RefuteReasons.Spurious++
	case "risk-accepted":
		c.RefuteReasons.RiskAccepted++
	default:
		c.RefuteReasons.Unspecified++
	}
	switch e.ReasonState {
	case "invalid", "conflicting", "explicit":
	default:
		c.RefuteReasons.Absent++
	}
}
