// Package structuredreview defines the canonical JSON document that roborev
// stores for a review, and the code that reads and renders it.
//
// This package is a supported import for other Go modules:
//
//	import "go.kenn.io/roborev/pkg/structuredreview"
//
// It imports only the standard library. A consumer that receives a document,
// for example the "document" field of `roborev export reviews`, can decode and
// render it with the same code roborev uses instead of copying it.
//
//   - [Document] is one review: a summary, the agent's verdict, and a list of
//     [Finding] values. Encode it with the standard JSON encoder to get the
//     canonical form. An empty finding location encodes as JSON null.
//   - [Decode] parses and validates a JSON document. It rejects unknown
//     fields, trailing data, unsupported versions, and findings with an
//     invalid severity or kind, or without a problem or fix. It trims text and
//     lowercases the severity, kind, and verdict, so a decoded Document is
//     normalized.
//   - [Document.Markdown] renders a Document as the Markdown that roborev
//     shows and exports as review content.
//
// [SchemaVersion] versions the document, not this Go API. Every document
// roborev writes uses it, and encoding a decoded older document writes it too.
// A version 3 or later finding from a reviewing agent carries a kind, a confidence, and
// a file and line range. Producers without that data, such as goal reviews and
// converted historical reviews, leave kind and confidence null and may give a
// free-text location instead of a file. Versions 1 through 3 are only decoded, so
// stored reviews keep working: versions 1 and 2 carry a free-text location, and version 1
// has no verdict. [Schema] and [SourcedSchema] are the JSON Schemas that
// constrain agent output, and [ConversionSchema] and [ConversionSourcedSchema]
// constrain converted historical reviews. Storage-only version 0 carries original historical
// Markdown in Legacy, without extracted findings.
//
// A version 3 or later document may carry a [Check]: the record of roborev's CI checker
// trying each finding before the review was stored. Documents the checker did
// not touch omit it.
package structuredreview

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// SchemaVersion is the only version roborev writes and the version agents
// must return. Versions 1 through 3 are still decoded so stored reviews keep
// working.
const SchemaVersion = 4

// Kind values tell a proven fault apart from a suggestion. Every finding from
// a reviewing agent has one.
const (
	// KindDefect means the code behaves wrongly in a case the finding names.
	KindDefect = "defect"
	// KindImprovement means the code works, but something should still
	// change: a missing or weak test, wrong documentation, or structure,
	// duplication, or naming that will cost later work.
	KindImprovement = "improvement"
)

// Kinds lists every kind in the order the schema offers them.
var Kinds = []string{KindDefect, KindImprovement}

// Topic values name the area a finding is about, independent of its kind:
// a defect can be a security problem, and an improvement can be a missing
// test. A version 3 finding has at most one topic, and may have none.
const (
	TopicTests         = "tests"
	TopicDocumentation = "documentation"
	TopicSecurity      = "security"
	TopicPerformance   = "performance"
	TopicDesign        = "design"
)

// Topics lists every topic in the order the schema offers them.
var Topics = []string{TopicTests, TopicDocumentation, TopicSecurity, TopicPerformance, TopicDesign}

// Verdict values the agent may report. The verdict never relaxes a finding:
// a review with a finding at or above the severity threshold fails whatever
// the agent says. VerdictUnableToReview means the agent could not assess the
// change at all and is treated as an agent failure, not a clean pass.
const (
	VerdictPass           = "pass"
	VerdictFail           = "fail"
	VerdictUnableToReview = "unable_to_review"
)

// Schema constrains a single reviewer's output.
var Schema = schema(false, false)

// SourcedSchema additionally requires every finding to cite the 1-based
// numbers of the input reviews that reported it. Synthesis uses it so a
// combined finding keeps its provenance.
var SourcedSchema = schema(true, false)

// ConversionSchema constrains a historical review that an agent converts
// without reviewing the code again. Historical reviews often lack a verdict,
// a kind, a confidence, or a file, so those may be null, and a finding may
// carry a free-text location instead of a file. [Decode] accepts every
// document it allows.
var ConversionSchema = schema(false, true)

// ConversionSourcedSchema is [ConversionSchema] for a combined review, with
// the sources that [SourcedSchema] requires.
var ConversionSourcedSchema = schema(true, true)

func schema(withSources, conversion bool) jsontext.Value {
	required := `"severity", "kind", "topic", "confidence", "unlikely", "nit", "problem", "fix", "file", "start_line", "end_line"`
	// A live agent must state a verdict, a kind, and a confidence.
	verdictType, kindType, confidenceType, nullable := `"string"`, `"string"`, `"number"`, ""
	location := ""
	if conversion {
		verdictType, kindType, confidenceType, nullable = `["string", "null"]`, `["string", "null"]`, `["number", "null"]`, ", null"
		required += `, "location"`
		location = `,
          "location": {"type": ["string", "null"]}`
	}
	sources := ""
	if withSources {
		required += `, "sources"`
		sources = `,
          "sources": {
            "type": "array",
            "minItems": 1,
            "items": {"type": "integer", "minimum": 1}
          }`
	}
	return jsontext.Value(fmt.Sprintf(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["schema_version", "summary", "verdict", "findings"],
  "properties": {
    "schema_version": {"type": "integer", "const": %d},
    "summary": {"type": "string", "minLength": 1},
    "verdict": {"type": %s, "enum": [%q, %q, %q%s]},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": [%s],
        "properties": {
          "severity": {
            "type": "string",
            "enum": ["critical", "high", "medium", "low"]
          },
          "kind": {
            "type": %s,
            "enum": [%q, %q%s]
          },
          "topic": {
            "type": ["string", "null"],
            "enum": [%q, %q, %q, %q, %q, null]
          },
          "confidence": {"type": %s, "minimum": 0, "maximum": 1},
          "unlikely": {"type": "boolean"},
          "nit": {"type": "boolean"},
          "problem": {"type": "string", "minLength": 1},
          "fix": {"type": "string", "minLength": 1},
          "file": {"type": ["string", "null"]},
          "start_line": {"type": ["integer", "null"], "minimum": 1},
          "end_line": {"type": ["integer", "null"], "minimum": 1}%s%s
        }
      }
    }
  }
}`, SchemaVersion, verdictType, VerdictPass, VerdictFail, VerdictUnableToReview, nullable,
		required, kindType, KindDefect, KindImprovement, nullable,
		TopicTests, TopicDocumentation, TopicSecurity, TopicPerformance, TopicDesign,
		confidenceType, location, sources))
}

// LegacyDocument preserves historical output without claiming extracted findings.
// RecordedVerdict is nil when the historical outcome is unknown.
type LegacyDocument struct {
	Markdown        string `json:"markdown"`
	RecordedVerdict *bool  `json:"recorded_verdict"`
}

// LegacySchemaVersion is storage-only; agents must return SchemaVersion.
const LegacySchemaVersion = 0

type Document struct {
	Legacy        *LegacyDocument `json:"legacy,omitempty"`
	SchemaVersion int             `json:"schema_version"`
	Summary       string          `json:"summary"`
	// Verdict is the agent's own judgment. Empty when the review stated none,
	// as in version 1 documents and the reviews converted from them.
	Verdict  string    `json:"verdict,omitempty"`
	Findings []Finding `json:"findings"`
	// SourceLabels names the input reviews a sourced document cites, indexed
	// by review number minus one. Persist these labels with synthesized
	// documents so source attribution survives storage and sync.
	SourceLabels []string `json:"source_labels,omitempty"`
	// Check is the CI checker's record for this review, or nil when no
	// checker ran. Markdown never renders it.
	Check *Check `json:"check,omitempty"`
}

// Check status values.
const (
	// CheckCompleted means the checker returned verdicts and Findings lists
	// every finding it was given.
	CheckCompleted = "completed"
	// CheckFailed means the checker started but failed, timed out, or
	// returned unreadable verdicts, so the review was stored unchecked.
	// Findings is empty.
	CheckFailed = "failed"
)

// Checked finding outcomes.
const (
	// CheckKept means the finding stayed in the review.
	CheckKept = "kept"
	// CheckDropped means the checker refuted the finding and roborev removed
	// it from the review.
	CheckDropped = "dropped"
)

// Check records how the CI checker judged a review's findings before roborev
// stored and posted it.
type Check struct {
	Status string `json:"status"`
	// Findings has one entry per finding the checker received, in the order
	// it received them. Kept entries keep that order in the document's
	// Findings, so the nth kept entry is the nth finding.
	Findings []CheckedFinding `json:"findings"`
}

// CheckLabel records how the independent labeler classified a kept finding.
type CheckLabel struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// CheckedFinding is one finding the checker tried and what became of it.
type CheckedFinding struct {
	Outcome string `json:"outcome"`
	// Finding is the finding as the checker received it. A later rewrite can
	// change the wording of the kept copy in the document's Findings.
	Finding Finding `json:"finding"`
	// Verdicts holds every verdict the checker returned for this finding.
	// A finding drops only with exactly one verdict whose Keep is false and
	// whose Evidence and Reason are both set; it is kept otherwise, including
	// when Verdicts is empty.
	Verdicts []CheckVerdict `json:"verdicts"`
	Labels   []CheckLabel   `json:"labels,omitempty"`
}

// CheckVerdict is one verdict as the checker returned it. A member the
// checker left blank is omitted.
type CheckVerdict struct {
	// Keep is the checker's decision, or nil when it gave none.
	Keep *bool `json:"keep,omitempty"`
	// Evidence is the command the checker ran and its output, or what
	// refutes the finding.
	Evidence string `json:"evidence,omitempty"`
	// Reason is the checker's one-sentence explanation.
	Reason string `json:"reason,omitempty"`
}

// MarshalJSON writes the document in the current [SchemaVersion], whatever
// version it was decoded from, so roborev only ever writes one version. A
// legacy document keeps its storage-only version 0 form.
func (r Document) MarshalJSON() ([]byte, error) {
	type plain Document
	if r.Legacy == nil {
		r.SchemaVersion = SchemaVersion
	}
	return json.Marshal(plain(r))
}

// MarshalVersion3 encodes a version 3 document, which omits Nit and Unlikely.
func (r Document) MarshalVersion3() ([]byte, error) {
	type plain Document
	if r.Legacy == nil {
		r.SchemaVersion = 3
		r.Findings = slices.Clone(r.Findings)
		for i := range r.Findings {
			r.Findings[i].Unlikely = false
			r.Findings[i].Nit = false
		}
		if r.Check != nil {
			check := *r.Check
			check.Findings = slices.Clone(check.Findings)
			for i := range check.Findings {
				check.Findings[i].Finding.Unlikely = false
				check.Findings[i].Finding.Nit = false
			}
			r.Check = &check
		}
	}
	return json.Marshal(plain(r))
}

// Finding is one problem a review reports.
//
// A finding from a reviewing agent has a Kind, an optional Topic, a
// Confidence, and a File with an optional line range; its Location is derived
// from them by [FormatLocation]. A finding from another producer, or from a
// version 1 or 2 document, has an empty Kind, no Confidence, and may have only
// a free-text Location.
type Finding struct {
	Severity string `json:"severity"`
	Kind     string `json:"kind,omitempty"`
	// Topic is one of [Topics], or empty when no topic applies.
	Topic string `json:"topic,omitempty"`
	// Confidence is the reviewer's estimate, from 0 to 1, that the problem is
	// real. Models are poorly calibrated, so treat it as a weak signal.
	Confidence float64 `json:"confidence,omitempty"`
	Unlikely   bool    `json:"unlikely,omitzero"`
	// Nit marks a minor style or naming suggestion.
	Nit     bool   `json:"nit,omitzero"`
	Problem string `json:"problem"`
	Fix     string `json:"fix"`
	// File is a path relative to the repository root. StartLine and EndLine
	// are 1-based and inclusive, or zero when the finding covers the whole
	// file or has no file.
	File      string `json:"file,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	// Location is a display form of where the problem is, or empty.
	Location string `json:"location,omitempty"`
	// Sources holds 1-based input review numbers for a sourced document.
	Sources []int `json:"sources,omitempty"`
}

// FormatLocation renders a file and line range as "path", "path:12", or
// "path:12-20". It returns "" when file is empty.
func FormatLocation(file string, startLine, endLine int) string {
	switch {
	case file == "":
		return ""
	case startLine <= 0:
		return file
	case endLine <= startLine:
		return fmt.Sprintf("%s:%d", file, startLine)
	default:
		return fmt.Sprintf("%s:%d-%d", file, startLine, endLine)
	}
}

// SetLocation sets a version 3 finding's file and line range and the
// Location derived from them. A zero startLine clears the range; an endLine
// before startLine becomes startLine.
func (f *Finding) SetLocation(file string, startLine, endLine int) {
	if file == "" || startLine <= 0 {
		startLine, endLine = 0, 0
	} else if endLine < startLine {
		endLine = startLine
	}
	f.File, f.StartLine, f.EndLine = file, startLine, endLine
	f.Location = FormatLocation(file, startLine, endLine)
}

// MarshalJSON writes the current shape. Fields without values use null, except
// unlikely and nit, which are omitted when false. A finding without a kind has no confidence.
func (f Finding) MarshalJSON() ([]byte, error) {
	var location *string
	if f.Location != "" {
		location = &f.Location
	}
	type wire struct {
		Severity   string   `json:"severity"`
		Kind       *string  `json:"kind"`
		Topic      *string  `json:"topic"`
		Confidence *float64 `json:"confidence"`
		Unlikely   bool     `json:"unlikely,omitzero"`
		Nit        bool     `json:"nit,omitzero"`
		Problem    string   `json:"problem"`
		Fix        string   `json:"fix"`
		File       *string  `json:"file"`
		StartLine  *int     `json:"start_line"`
		EndLine    *int     `json:"end_line"`
		Location   *string  `json:"location"`
		Sources    []int    `json:"sources,omitempty"`
	}
	w := wire{
		Severity: f.Severity, Problem: f.Problem, Fix: f.Fix, Unlikely: f.Unlikely, Nit: f.Nit,
		Location: location, Sources: f.Sources,
	}
	if f.Kind != "" {
		w.Kind, w.Confidence = &f.Kind, &f.Confidence
	}
	if f.Topic != "" {
		w.Topic = &f.Topic
	}
	if f.File != "" {
		w.File = &f.File
		if f.StartLine > 0 {
			w.StartLine, w.EndLine = &f.StartLine, &f.EndLine
		}
	}
	return json.Marshal(w)
}

type documentWire struct {
	Legacy        *LegacyDocument `json:"legacy,omitempty"`
	SchemaVersion int             `json:"schema_version"`
	Summary       string          `json:"summary"`
	Verdict       string          `json:"verdict"`
	Findings      []findingWire   `json:"findings"`
	SourceLabels  []string        `json:"source_labels,omitempty"`
	Check         *checkWire      `json:"check,omitempty"`
}

type checkWire struct {
	Status   string               `json:"status"`
	Findings []checkedFindingWire `json:"findings"`
}

type checkedFindingWire struct {
	Outcome  string         `json:"outcome"`
	Finding  *findingWire   `json:"finding"`
	Verdicts []CheckVerdict `json:"verdicts"`
	Labels   []CheckLabel   `json:"labels,omitempty"`
}

type findingWire struct {
	Severity   string         `json:"severity"`
	Kind       *string        `json:"kind"`
	Topic      *string        `json:"topic"`
	Confidence *float64       `json:"confidence"`
	Unlikely   jsontext.Value `json:"unlikely"`
	Nit        jsontext.Value `json:"nit"`
	Problem    string         `json:"problem"`
	Fix        string         `json:"fix"`
	File       *string        `json:"file"`
	StartLine  *int           `json:"start_line"`
	EndLine    *int           `json:"end_line"`
	Location   jsontext.Value `json:"location"`
	Sources    []int          `json:"sources"`
}

func Decode(raw jsontext.Value) (Document, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	var wire documentWire
	if err := json.UnmarshalDecode(dec, &wire, json.RejectUnknownMembers(true)); err != nil {
		return Document{}, fmt.Errorf("decode structured review: %w", err)
	}
	if err := ensureEOF(dec); err != nil {
		return Document{}, err
	}
	if wire.Legacy != nil {
		if wire.SchemaVersion != LegacySchemaVersion || wire.Summary != "" || wire.Verdict != "" || len(wire.Findings) != 0 || len(wire.SourceLabels) != 0 || wire.Check != nil {
			return Document{}, fmt.Errorf("legacy document cannot contain structured review fields")
		}
		return Document{SchemaVersion: LegacySchemaVersion, Legacy: wire.Legacy}, nil
	}
	if wire.Findings == nil {
		return Document{}, fmt.Errorf("structured review findings is required")
	}
	result := Document{
		SchemaVersion: wire.SchemaVersion,
		SourceLabels:  wire.SourceLabels,
		Summary:       wire.Summary,
		Verdict:       strings.ToLower(strings.TrimSpace(wire.Verdict)),
		Findings:      make([]Finding, len(wire.Findings)),
	}
	for i, finding := range wire.Findings {
		var err error
		if wire.SchemaVersion >= 3 {
			result.Findings[i], err = decodeLocatedFinding(finding, wire.SchemaVersion)
		} else {
			result.Findings[i], err = decodeTextLocatedFinding(finding)
		}
		if err != nil {
			return Document{}, fmt.Errorf("structured review finding %d %w", i+1, err)
		}
	}
	switch result.SchemaVersion {
	case 1:
		if result.Verdict != "" {
			return Document{}, fmt.Errorf(
				"structured review schema_version 1 does not carry a verdict",
			)
		}
	case 2, 3, SchemaVersion:
		switch result.Verdict {
		case VerdictPass, VerdictFail, VerdictUnableToReview:
		case "":
			// Version 3 has no verdict when the review stated none, as in
			// a converted version 1 review. Version 2 always has one.
			if result.SchemaVersion == 2 {
				return Document{}, fmt.Errorf("structured review schema_version 2 requires a verdict")
			}
		default:
			return Document{}, fmt.Errorf(
				"structured review has invalid verdict %q", wire.Verdict,
			)
		}
	default:
		return Document{}, fmt.Errorf(
			"unsupported structured review schema_version %d",
			result.SchemaVersion,
		)
	}
	result.Summary = strings.TrimSpace(result.Summary)
	if result.Summary == "" {
		return Document{}, fmt.Errorf("structured review summary is required")
	}
	for i := range result.Findings {
		if err := normalizeFinding(&result.Findings[i]); err != nil {
			return Document{}, fmt.Errorf("structured review finding %d %w", i+1, err)
		}
	}
	if wire.Check != nil {
		if result.SchemaVersion < 3 {
			return Document{}, fmt.Errorf("structured review check needs schema_version 3")
		}
		check, err := decodeCheck(*wire.Check, wire.SchemaVersion)
		if err != nil {
			return Document{}, fmt.Errorf("structured review check %w", err)
		}
		result.Check = &check
	}
	return result, nil
}

// normalizeFinding lowercases the severity and trims the text. It rejects a
// finding without a valid severity, a problem, or a fix.
func normalizeFinding(finding *Finding) error {
	finding.Severity = strings.ToLower(strings.TrimSpace(finding.Severity))
	finding.Problem = strings.TrimSpace(finding.Problem)
	finding.Fix = strings.TrimSpace(finding.Fix)
	switch {
	case severityRank(finding.Severity) == 0:
		return fmt.Errorf("has invalid severity %q", finding.Severity)
	case finding.Problem == "":
		return errors.New("has no problem")
	case finding.Fix == "":
		return errors.New("has no fix")
	}
	return nil
}

// decodeCheck validates the shape of a checker record. It does not re-apply
// the drop rule, so a reader keeps working if roborev changes that rule.
// Empty finding and verdict lists decode as nil.
func decodeCheck(wire checkWire, version int) (Check, error) {
	check := Check{Status: strings.ToLower(strings.TrimSpace(wire.Status))}
	switch check.Status {
	case CheckCompleted:
	case CheckFailed:
		if len(wire.Findings) != 0 {
			return Check{}, fmt.Errorf("status %q cannot list findings", check.Status)
		}
	default:
		return Check{}, fmt.Errorf("has invalid status %q", wire.Status)
	}
	if len(wire.Findings) > 0 {
		check.Findings = make([]CheckedFinding, len(wire.Findings))
	}
	for i, entry := range wire.Findings {
		checked := &check.Findings[i]
		checked.Labels = entry.Labels
		checked.Outcome = strings.ToLower(strings.TrimSpace(entry.Outcome))
		if checked.Outcome != CheckKept && checked.Outcome != CheckDropped {
			return Check{}, fmt.Errorf("finding %d has invalid outcome %q", i+1, entry.Outcome)
		}
		if entry.Finding == nil {
			return Check{}, fmt.Errorf("finding %d has no finding", i+1)
		}
		finding, err := decodeLocatedFinding(*entry.Finding, version)
		if err == nil {
			err = normalizeFinding(&finding)
		}
		if err != nil {
			return Check{}, fmt.Errorf("finding %d %w", i+1, err)
		}
		checked.Finding = finding
		if len(entry.Verdicts) > 0 {
			checked.Verdicts = make([]CheckVerdict, len(entry.Verdicts))
		}
		for j, verdict := range entry.Verdicts {
			verdict.Evidence = strings.TrimSpace(verdict.Evidence)
			verdict.Reason = strings.TrimSpace(verdict.Reason)
			checked.Verdicts[j] = verdict
		}
	}
	return check, nil
}

// decodeTextLocatedFinding reads a version 1 or 2 finding, which must carry a
// location field and none of the version 3 fields.
func decodeTextLocatedFinding(wire findingWire) (Finding, error) {
	if len(wire.Nit) > 0 {
		return Finding{}, fmt.Errorf("has nit, which needs schema_version 4")
	}
	if len(wire.Unlikely) > 0 {
		return Finding{}, fmt.Errorf("has unlikely, which needs schema_version 4")
	}
	if wire.Kind != nil || wire.Topic != nil || wire.Confidence != nil || wire.File != nil || wire.StartLine != nil || wire.EndLine != nil {
		return Finding{}, fmt.Errorf("has kind, topic, confidence, file, or line fields, which need schema_version 3")
	}
	if len(wire.Location) == 0 {
		return Finding{}, fmt.Errorf("has no location field")
	}
	var location string
	if !bytes.Equal(wire.Location, []byte("null")) {
		if err := json.Unmarshal(wire.Location, &location); err != nil {
			return Finding{}, fmt.Errorf("has invalid location: %w", err)
		}
	}
	return Finding{
		Severity: wire.Severity,
		Problem:  wire.Problem,
		Fix:      wire.Fix,
		Location: strings.TrimSpace(location),
		Sources:  wire.Sources,
	}, nil
}

// decodeLocatedFinding reads a version 3 or later finding. Kind and confidence are
// both set or both null. A missing topic, file, or line is read as null. A
// stored location is derived from the file and lines when there is a file,
// and is kept as free text when there is not.
func decodeLocatedFinding(wire findingWire, version int) (Finding, error) {
	if len(wire.Nit) > 0 && version < 4 {
		return Finding{}, fmt.Errorf("has nit, which needs schema_version 4")
	}
	if len(wire.Nit) > 0 && !bytes.Equal(wire.Nit, []byte("true")) && !bytes.Equal(wire.Nit, []byte("false")) {
		return Finding{}, fmt.Errorf("has invalid nit: expected a boolean")
	}
	if len(wire.Unlikely) > 0 && version < 4 {
		return Finding{}, fmt.Errorf("has unlikely, which needs schema_version 4")
	}
	if len(wire.Unlikely) > 0 && !bytes.Equal(wire.Unlikely, []byte("true")) && !bytes.Equal(wire.Unlikely, []byte("false")) {
		return Finding{}, fmt.Errorf("has invalid unlikely: expected a boolean")
	}
	if (wire.Kind == nil) != (wire.Confidence == nil) {
		return Finding{}, fmt.Errorf("has a kind without a confidence, or a confidence without a kind")
	}
	var kind string
	if wire.Kind != nil {
		kind = strings.ToLower(strings.TrimSpace(*wire.Kind))
		if !slices.Contains(Kinds, kind) {
			return Finding{}, fmt.Errorf("has invalid kind %q", *wire.Kind)
		}
	}
	var topic string
	if wire.Topic != nil {
		topic = strings.ToLower(strings.TrimSpace(*wire.Topic))
		if topic != "" && !slices.Contains(Topics, topic) {
			return Finding{}, fmt.Errorf("has invalid topic %q", *wire.Topic)
		}
	}
	var confidence float64
	if wire.Confidence != nil {
		confidence = *wire.Confidence
		if confidence < 0 || confidence > 1 {
			return Finding{}, fmt.Errorf("has confidence %v outside 0 to 1", confidence)
		}
	}
	var location string
	if len(wire.Location) > 0 && !bytes.Equal(wire.Location, []byte("null")) {
		if err := json.Unmarshal(wire.Location, &location); err != nil {
			return Finding{}, fmt.Errorf("has invalid location: %w", err)
		}
	}
	finding := Finding{
		Severity:   wire.Severity,
		Kind:       kind,
		Topic:      topic,
		Confidence: confidence,
		Unlikely:   bytes.Equal(wire.Unlikely, []byte("true")),
		Nit:        bytes.Equal(wire.Nit, []byte("true")),
		Problem:    wire.Problem,
		Fix:        wire.Fix,
		Sources:    wire.Sources,
	}
	var file string
	if wire.File != nil {
		file = strings.TrimSpace(*wire.File)
	}
	start, end := 0, 0
	if wire.StartLine != nil {
		start = *wire.StartLine
	}
	if wire.EndLine != nil {
		end = *wire.EndLine
	}
	if start < 0 || end < 0 {
		return Finding{}, fmt.Errorf("has a negative line number")
	}
	if start == 0 {
		// An end line alone still names a line.
		start = end
	}
	if file == "" {
		// A line number without a file names nothing, as in SetLocation.
		finding.Location = strings.TrimSpace(location)
		return finding, nil
	}
	finding.SetLocation(file, start, end)
	return finding, nil
}

// RequireSources validates a sourced document: every finding must cite at
// least one input review, and every citation must fall within the count of
// input reviews.
func (r Document) RequireSources(reviewCount int) error {
	for i, finding := range r.Findings {
		if len(finding.Sources) == 0 {
			return fmt.Errorf("structured review finding %d cites no source review", i+1)
		}
		for _, n := range finding.Sources {
			if n < 1 || n > reviewCount {
				return fmt.Errorf(
					"structured review finding %d cites review %d, but only %d reviews were provided",
					i+1, n, reviewCount,
				)
			}
		}
	}
	return nil
}

func ensureEOF(dec *jsontext.Decoder) error {
	var extra any
	err := json.UnmarshalDecode(dec, &extra, json.RejectUnknownMembers(true))
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("decode trailing structured review data: %w", err)
	}
	return fmt.Errorf("structured review contains trailing JSON")
}

// thresholdRank converts a minimum severity into the rank a finding must
// reach to count against the verdict. Empty and unknown values mean every
// finding counts, the same as "low".
func thresholdRank(minSeverity string) int {
	threshold := severityRank(strings.ToLower(strings.TrimSpace(minSeverity)))
	if threshold == 0 {
		threshold = severityRank("low")
	}
	return threshold
}

// UnableToReview reports whether the agent declared it could not assess the
// change. Callers treat that as an agent failure rather than a verdict.
func (r Document) UnableToReview() bool {
	return r.Verdict == VerdictUnableToReview
}

// Passed reports whether no finding reaches minSeverity. Findings below the
// threshold are kept in the document and rendered, but do not fail the review.
// The agent's own verdict is recorded but does not change the outcome; the
// findings are the source of truth. Legacy documents return their
// recorded outcome; an unknown historical outcome returns false.
func (r Document) Passed(minSeverity string) bool {
	if r.Legacy != nil {
		return r.Legacy.RecordedVerdict != nil && *r.Legacy.RecordedVerdict
	}
	threshold := thresholdRank(minSeverity)
	for _, finding := range r.Findings {
		if severityRank(finding.Severity) >= threshold {
			return false
		}
	}
	return true
}

// Folds classifies findings hidden in compact review displays.
func (f Finding) Folds() (nit, unlikely bool) {
	if f.Severity == "high" || f.Severity == "critical" || f.Topic == TopicSecurity {
		return false, false
	}
	return f.Nit, !f.Nit && f.Unlikely
}

// FoldLabel describes the hidden findings.
func FoldLabel(nits, unlikely int) string {
	var labels []string
	for _, group := range []struct {
		n         int
		one, many string
	}{{nits, "nit", "nits"}, {unlikely, "unlikely finding", "unlikely findings"}} {
		if group.n == 1 {
			labels = append(labels, "1 "+group.one)
		} else if group.n > 1 {
			labels = append(labels, fmt.Sprintf("%d %s", group.n, group.many))
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return strings.Join(labels, " and ") + " hidden"
}

// Markdown renders the summary and every finding. When minSeverity is set and
// no finding reaches it, the rendering says so before listing the findings so
// a reader can see why the review passed without losing the content. The
// agent's pass or fail verdict is left out, since roborev decides the outcome
// from the findings and the two can disagree; an unable-to-review verdict is
// shown because it explains why there are no findings.
func (r Document) Markdown(minSeverity string) string { return r.markdown(minSeverity, false) }

// FoldedMarkdown hides nits and unlikely findings while preserving their numbers.
func (r Document) FoldedMarkdown(minSeverity string) string { return r.markdown(minSeverity, true) }

func (r Document) markdown(minSeverity string, fold bool) string {
	if r.Legacy != nil {
		return "**Unstructured historical review.** Finding counts are unavailable.\n\n" + r.Legacy.Markdown
	}
	var out strings.Builder
	out.WriteString("## Summary\n\n")
	out.WriteString(strings.TrimSpace(r.Summary))
	if r.UnableToReview() {
		fmt.Fprintf(&out, "\n\n**Agent assessment:** %s\n", verdictLabel(r.Verdict))
		return out.String()
	}
	if len(r.Findings) == 0 {
		out.WriteString(noFindingsFooter(r.Summary))
		return out.String()
	}
	minSeverity = strings.ToLower(strings.TrimSpace(minSeverity))
	if severityRank(minSeverity) > severityRank("low") && r.Passed(minSeverity) {
		fmt.Fprintf(&out, "\n\nNo findings at or above %s severity.", minSeverity)
	}
	nits, unlikely, shown := 0, 0, 0
	for _, finding := range r.Findings {
		nit, rare := finding.Folds()
		if fold && nit {
			nits++
		} else if fold && rare {
			unlikely++
		} else {
			shown++
		}
	}
	if shown > 0 {
		out.WriteString("\n\n## Findings\n")
	}
	for i, finding := range r.Findings {
		nit, rare := finding.Folds()
		if fold && (nit || rare) {
			continue
		}
		out.WriteString("\n")
		out.WriteString(finding.Markdown(i + 1))
		if labels := r.sourceLabels(finding); len(labels) > 0 {
			fmt.Fprintf(&out, "\n**Reported by:** %s\n", strings.Join(labels, ", "))
		}
	}
	if label := FoldLabel(nits, unlikely); label != "" {
		if shown > 0 {
			out.WriteString("\n")
		} else {
			out.WriteString("\n\n")
		}
		out.WriteString(label + "\n")
	}
	return out.String()
}

// noFindingsFooter ends a review without findings. A summary that already is
// the footer's sentence only needs the final newline.
func noFindingsFooter(summary string) string {
	if strings.TrimSpace(summary) == renderedNoIssues {
		return "\n"
	}
	return "\n\n" + renderedNoIssues + "\n"
}

// Markdown renders a finding at its 1-based position within a review.
// The containing document adds any source attribution labels.
func (f Finding) Markdown(number int) string {
	// Kind, topic, and confidence are data only. Rendered Markdown is
	// posted to pull requests and never labels a finding with them.
	var out strings.Builder
	fmt.Fprintf(&out, "### %d. %s\n\n", number, titleSeverity(f.Severity))
	if f.Location != "" {
		fmt.Fprintf(&out, "**Location:** %s\n\n", f.Location)
	}
	fmt.Fprintf(&out, "**Problem:** %s\n\n", f.Problem)
	fmt.Fprintf(&out, "**Fix:** %s\n", f.Fix)
	return out.String()
}

// sourceLabels resolves a finding's review numbers to caller-provided labels,
// in citation order without duplicates. Numbers without a label are skipped.
func (r Document) sourceLabels(finding Finding) []string {
	labels := make([]string, 0, len(finding.Sources))
	for _, n := range finding.Sources {
		if n < 1 || n > len(r.SourceLabels) {
			continue
		}
		label := r.SourceLabels[n-1]
		if label == "" || slices.Contains(labels, label) {
			continue
		}
		labels = append(labels, label)
	}
	return labels
}

func severityRank(severity string) int {
	switch severity {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func verdictLabel(verdict string) string {
	switch verdict {
	case VerdictPass:
		return "Pass"
	case VerdictFail:
		return "Fail"
	case VerdictUnableToReview:
		return "Unable to review"
	default:
		return verdict
	}
}

func titleSeverity(severity string) string {
	if severity == "" {
		return "Finding"
	}
	return strings.ToUpper(severity[:1]) + severity[1:]
}
