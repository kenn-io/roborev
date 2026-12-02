package structuredreview

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeIdentifiesNewerDocuments(t *testing.T) {
	t.Run("unknown member", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":4,"summary":"s","verdict":"pass","findings":[],"risk_score":0.7}`))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUnknownMember)
	})
	t.Run("newer schema version", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":5,"summary":"s","verdict":"pass","findings":[]}`))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNewerSchemaVersion)
	})
	t.Run("newer schema with unknown topic", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":5,"summary":"s","verdict":"pass","findings":[{"severity":"low","kind":"improvement","topic":"reliability","confidence":0.5,"problem":"p","fix":"f"}]}`))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNewerSchemaVersion)
	})
	t.Run("newer schema with changed summary type", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":5,"summary":{"text":"s"},"verdict":"pass","findings":[]}`))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNewerSchemaVersion)
	})
	t.Run("supported schema still validates summary type", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":4,"summary":{"text":"s"},"verdict":"pass","findings":[]}`))
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrNewerSchemaVersion)
	})
	t.Run("current schema still validates topics", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":4,"summary":"s","verdict":"pass","findings":[{"severity":"low","kind":"improvement","topic":"reliability","confidence":0.5,"problem":"p","fix":"f"}]}`))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNewerSchemaVersion)
		assert.Contains(t, err.Error(), "invalid topic")
	})
	t.Run("ordinary invalid document", func(t *testing.T) {
		_, err := Decode(jsontext.Value(`{"schema_version":4,"summary":"s","verdict":"perhaps","findings":[]}`))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUnknownMember)
		require.NotErrorIs(t, err, ErrNewerSchemaVersion)
	})
}

func TestDecodeReadsVersion3Findings(t *testing.T) {
	doc, err := Decode(jsontext.Value(`{
  "schema_version": 3,
  "summary": "Three findings.",
  "verdict": "fail",
  "findings": [
    {"severity":"High","kind":"Defect","topic":"Security","confidence":0.9,"problem":"p1","fix":"f1","file":" a.go ","start_line":12,"end_line":14},
    {"severity":"low","kind":"improvement","topic":null,"confidence":0,"problem":"p2","fix":"f2","file":"b.go","start_line":null,"end_line":null},
    {"severity":"low","kind":"improvement","confidence":1,"problem":"p3","fix":"f3"}
  ]
}`))
	require.NoError(t, err)
	require.Len(t, doc.Findings, 3)

	assert := assert.New(t)
	first := doc.Findings[0]
	assert.Equal("high", first.Severity)
	assert.Equal(KindDefect, first.Kind)
	assert.Equal(TopicSecurity, first.Topic)
	assert.Empty(doc.Findings[1].Topic, "a null topic reads as none")
	assert.Empty(doc.Findings[2].Topic, "a missing topic reads as none")
	assert.InDelta(0.9, first.Confidence, 1e-9)
	assert.Equal("a.go", first.File)
	assert.Equal(12, first.StartLine)
	assert.Equal(14, first.EndLine)
	assert.Equal("a.go:12-14", first.Location)
	assert.Equal("b.go", doc.Findings[1].Location, "a file without lines covers the whole file")
	assert.Empty(doc.Findings[2].Location, "missing file fields read as null")
}

func TestDecodeNormalizesVersion3LineRanges(t *testing.T) {
	tests := []struct {
		name string
		file string
		want string
	}{
		{name: "single line", file: `"file":"a.go","start_line":7,"end_line":7`, want: "a.go:7"},
		{name: "end before start", file: `"file":"a.go","start_line":9,"end_line":4`, want: "a.go:9"},
		{name: "end line only", file: `"file":"a.go","start_line":null,"end_line":5`, want: "a.go:5"},
		{name: "lines without a file", file: `"file":null,"start_line":3,"end_line":4`, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Decode(jsontext.Value(`{"schema_version":3,"summary":"s","verdict":"fail","findings":[` +
				`{"severity":"low","kind":"defect","confidence":0.5,"problem":"p","fix":"f",` + tc.file + `}]}`))
			require.NoError(t, err)
			assert.Equal(t, tc.want, doc.Findings[0].Location)
		})
	}
}

func TestDecodeRejectsInvalidVersion3Findings(t *testing.T) {
	tests := []struct {
		name    string
		finding string
		want    string
	}{
		{name: "confidence without kind", finding: `"confidence":0.5`, want: "kind without a confidence"},
		{name: "unknown kind", finding: `"kind":"nit","confidence":0.5`, want: `invalid kind "nit"`},
		{name: "unknown topic", finding: `"kind":"defect","topic":"style","confidence":0.5`, want: `invalid topic "style"`},
		{name: "kind without confidence", finding: `"kind":"defect"`, want: "kind without a confidence"},
		{name: "confidence above 1", finding: `"kind":"defect","confidence":1.5`, want: "outside 0 to 1"},
		{name: "negative line", finding: `"kind":"defect","confidence":0.5,"file":"a.go","start_line":-1`, want: "negative line"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode(jsontext.Value(`{"schema_version":3,"summary":"s","verdict":"fail","findings":[` +
				`{"severity":"low","problem":"p","fix":"f",` + tc.finding + `}]}`))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestDecodeRejectsVersion3FieldsInOlderDocuments(t *testing.T) {
	_, err := Decode(jsontext.Value(`{"schema_version":2,"summary":"s","verdict":"fail","findings":[` +
		`{"severity":"low","kind":"defect","problem":"p","fix":"f","location":"a.go:1"}]}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "need schema_version 3")
}

func TestDecodeRejectsInvalidClassifications(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"version 2 false", `{"schema_version":2,"summary":"s","verdict":"fail","findings":[{"severity":"low","problem":"p","fix":"f","location":null,"unlikely":false}]}`, "unlikely, which needs schema_version 4"},
		{"version 3 false", `{"schema_version":3,"summary":"s","verdict":"fail","findings":[{"severity":"low","problem":"p","fix":"f","unlikely":false}]}`, "unlikely, which needs schema_version 4"},
		{"version 3 checked finding", `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"kept","finding":{"severity":"low","problem":"p","fix":"f","unlikely":true},"verdicts":[]}]}}`, "unlikely, which needs schema_version 4"},
		{"version 4", `{"schema_version":4,"summary":"s","verdict":"fail","findings":[{"severity":"low","problem":"p","fix":"f","unlikely":null}]}`, "invalid unlikely"},
		{"version 4 string", `{"schema_version":4,"summary":"s","verdict":"fail","findings":[{"severity":"low","problem":"p","fix":"f","unlikely":"yes"}]}`, "invalid unlikely"},
	} {
		for _, field := range []string{"unlikely", "nit"} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				_, err := Decode(jsontext.Value(strings.ReplaceAll(tc.raw, "unlikely", field)))
				require.ErrorContains(t, err, strings.ReplaceAll(tc.want, "unlikely", field))
			})
		}
	}
}

func TestEncodedDocumentsDecodeToTheSameDocument(t *testing.T) {
	located := Finding{Severity: "high", Kind: KindDefect, Confidence: 0.75, Problem: "p", Fix: "f", Sources: []int{2}}
	located.SetLocation("a.go", 3, 8)
	unlocated := Finding{Severity: "low", Kind: KindImprovement, Topic: TopicTests, Confidence: 0, Problem: "p2", Fix: "f2"}
	tests := []struct {
		name string
		doc  Document
	}{
		{name: "current version", doc: Document{SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail, Findings: []Finding{located, unlocated}}},
		{name: "classifications", doc: Document{SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail, Findings: []Finding{{Severity: "high", Problem: "p", Fix: "f", Unlikely: true, Nit: true}, {Severity: "low", Problem: "q", Fix: "f"}}}},
		{name: "free-text location without kind", doc: Document{SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail, Findings: []Finding{{Severity: "low", Problem: "p", Fix: "f", Location: "Kata abc"}}}},
		{name: "no verdict", doc: Document{SchemaVersion: SchemaVersion, Summary: "s", Findings: []Finding{{Severity: "low", Problem: "p", Fix: "f"}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.doc)
			require.NoError(t, err)
			got, err := Decode(raw)
			require.NoError(t, err)
			assert.Equal(t, tc.doc, got)
		})
	}
}

func TestEncodingAnOlderDocumentWritesTheCurrentVersion(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want Document
	}{
		{
			name: "version 1",
			raw:  `{"schema_version":1,"summary":"s","findings":[{"severity":"low","problem":"p","fix":"f","location":"a.go:3"}]}`,
			want: Document{SchemaVersion: SchemaVersion, Summary: "s", Findings: []Finding{{Severity: "low", Problem: "p", Fix: "f", Location: "a.go:3"}}},
		},
		{
			name: "version 2",
			raw:  `{"schema_version":2,"summary":"s","verdict":"fail","findings":[{"severity":"low","problem":"p","fix":"f","location":null}]}`,
			want: Document{SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail, Findings: []Finding{{Severity: "low", Problem: "p", Fix: "f"}}},
		},
		{
			name: "version 3 with check",
			raw:  `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"kept","finding":{"severity":"low","problem":"p","fix":"f"},"verdicts":[{"keep":true,"evidence":"e"}]}]}}`,
			want: Document{SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail, Findings: []Finding{}, Check: &Check{Status: CheckCompleted, Findings: []CheckedFinding{{Outcome: CheckKept, Finding: Finding{Severity: "low", Problem: "p", Fix: "f"}, Verdicts: []CheckVerdict{{Keep: new(true), Evidence: "e"}}}}}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old, err := Decode(jsontext.Value(tc.raw))
			require.NoError(t, err)
			raw, err := json.Marshal(old)
			require.NoError(t, err)
			got, err := Decode(raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestVersion3FindingsKeepALocationForOlderReaders(t *testing.T) {
	finding := Finding{Severity: "high", Kind: KindDefect, Confidence: 0.5, Problem: "p", Fix: "f"}
	finding.SetLocation("a.go", 3, 8)
	raw, err := json.Marshal(Document{SchemaVersion: 3, Summary: "s", Verdict: VerdictFail, Findings: []Finding{finding}})
	require.NoError(t, err)

	var reader struct {
		Findings []struct {
			Location *string `json:"location"`
		} `json:"findings"`
	}
	require.NoError(t, json.Unmarshal(raw, &reader, json.RejectUnknownMembers(false)))
	require.Len(t, reader.Findings, 1)
	require.NotNil(t, reader.Findings[0].Location)
	assert.Equal(t, "a.go:3-8", *reader.Findings[0].Location)
}

func TestMarkdownLeavesKindTopicAndConfidenceOut(t *testing.T) {
	defect := Finding{Severity: "high", Kind: KindDefect, Topic: TopicSecurity, Confidence: 0.9, Problem: "p1", Fix: "f1"}
	defect.SetLocation("a.go", 4, 4)
	improvement := Finding{Severity: "low", Kind: KindImprovement, Topic: TopicTests, Confidence: 0.4, Problem: "p2", Fix: "f2"}
	got := Document{SchemaVersion: 3, Summary: "s", Verdict: VerdictFail, Findings: []Finding{defect, improvement}}.Markdown("")

	assert := assert.New(t)
	assert.Contains(got, "### 1. High\n\n**Location:** a.go:4\n")
	assert.Contains(got, "### 2. Low\n")
	for _, word := range []string{"security", "tests", "defect", "improvement", "0.9", "0.4"} {
		assert.NotContains(got, word, "rendered reviews are posted to pull requests and must not carry kind, topic, or confidence")
	}
}

func checkedTestDocument() Document {
	keep, drop := true, false
	kept := Finding{Severity: "high", Kind: KindDefect, Confidence: 0.9, Problem: "Saves lose data.", Fix: "Flush before rename.", Sources: []int{1}}
	kept.SetLocation("save.go", 10, 12)
	dropped := Finding{Severity: "medium", Kind: KindDefect, Confidence: 0.6, Problem: "Build breaks.", Fix: "Add the import.", Sources: []int{1}}
	unjudged := Finding{Severity: "low", Kind: KindImprovement, Confidence: 0.4, Problem: "Name is unclear.", Fix: "Rename it.", Sources: []int{1}}
	return Document{
		SchemaVersion: SchemaVersion, Summary: "2 findings.", Verdict: VerdictFail,
		SourceLabels: []string{"codex"}, Findings: []Finding{kept, unjudged},
		Check: &Check{Status: CheckCompleted, Findings: []CheckedFinding{
			{Outcome: CheckKept, Finding: kept, Verdicts: []CheckVerdict{{Keep: &keep, Evidence: "go test ./save: FAIL", Reason: "The test loses the file."}}},
			{Outcome: CheckDropped, Finding: dropped, Verdicts: []CheckVerdict{{Keep: &drop, Evidence: "go build ./...: ok", Reason: "The import exists."}}},
			{Outcome: CheckKept, Finding: unjudged},
		}},
	}
}

func TestCheckRecordWireShape(t *testing.T) {
	raw, err := json.Marshal(checkedTestDocument())
	require.NoError(t, err)
	var wire struct {
		Check struct {
			Status   string `json:"status"`
			Findings []struct {
				Outcome  string           `json:"outcome"`
				Finding  map[string]any   `json:"finding"`
				Verdicts []map[string]any `json:"verdicts"`
			} `json:"findings"`
		} `json:"check"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))

	assert := assert.New(t)
	assert.Equal(CheckCompleted, wire.Check.Status)
	require.Len(t, wire.Check.Findings, 3)
	dropped := wire.Check.Findings[1]
	assert.Equal(CheckDropped, dropped.Outcome)
	assert.Equal("Build breaks.", dropped.Finding["problem"], "a dropped finding keeps its content")
	assert.Contains(dropped.Finding, "location", "checked findings use the finding wire shape")
	assert.Nil(dropped.Finding["location"])
	assert.Equal([]map[string]any{{"keep": false, "evidence": "go build ./...: ok", "reason": "The import exists."}}, dropped.Verdicts)
	assert.Equal("save.go:10-12", wire.Check.Findings[0].Finding["location"])
	assert.NotNil(wire.Check.Findings[2].Verdicts, "a finding without verdicts encodes an empty list")
	assert.Empty(wire.Check.Findings[2].Verdicts)
}

func TestCheckRecordRoundTrips(t *testing.T) {
	blank := checkedTestDocument()
	blank.Check.Findings[2].Verdicts = []CheckVerdict{{}}
	failed := Document{
		SchemaVersion: SchemaVersion, Summary: "s", Verdict: VerdictFail,
		Findings: []Finding{{Severity: "low", Kind: KindDefect, Confidence: 1, Problem: "p", Fix: "f"}},
		Check:    &Check{Status: CheckFailed},
	}
	for name, doc := range map[string]Document{"completed": checkedTestDocument(), "blank verdict": blank, "failed": failed} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(doc)
			require.NoError(t, err)
			got, err := Decode(raw)
			require.NoError(t, err)
			assert.Equal(t, doc, got)
		})
	}
}

func TestDecodeRejectsInvalidCheckRecords(t *testing.T) {
	const finding = `{"severity":"low","kind":"defect","confidence":1,"problem":"p","fix":"f"}`
	tests := []struct {
		name, doc, want string
	}{
		{name: "unknown status", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"skipped","findings":[]}}`, want: `invalid status "skipped"`},
		{name: "failed with findings", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"failed","findings":[{"outcome":"kept","finding":` + finding + `,"verdicts":[]}]}}`, want: "cannot list findings"},
		{name: "unknown outcome", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"refuted","finding":` + finding + `,"verdicts":[]}]}}`, want: `invalid outcome "refuted"`},
		{name: "missing finding", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"kept","verdicts":[]}]}}`, want: "has no finding"},
		{name: "invalid finding", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"kept","finding":{"severity":"urgent","problem":"p","fix":"f"},"verdicts":[]}]}}`, want: `invalid severity "urgent"`},
		{name: "unknown verdict member", doc: `{"schema_version":3,"summary":"s","verdict":"fail","findings":[],"check":{"status":"completed","findings":[{"outcome":"kept","finding":` + finding + `,"verdicts":[{"keep":true,"score":1}]}]}}`, want: "score"},
		{name: "older version", doc: `{"schema_version":2,"summary":"s","verdict":"fail","findings":[],"check":{"status":"failed","findings":[]}}`, want: "check needs schema_version 3"},
		{name: "legacy document", doc: `{"schema_version":0,"legacy":{"markdown":"m","recorded_verdict":null},"check":{"status":"failed","findings":[]}}`, want: "legacy document cannot contain"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode(jsontext.Value(tc.doc))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestMarkdownLeavesTheCheckRecordOut(t *testing.T) {
	checked := checkedTestDocument()
	unchecked := checked
	unchecked.Check = nil
	assert.Equal(t, unchecked.Markdown("medium"), checked.Markdown("medium"),
		"rendered reviews are posted to pull requests and must not change when a checker ran")
}

func TestSchemaClassifications(t *testing.T) {
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(Schema, &schema))
	validator, err := schema.Resolve(nil)
	require.NoError(t, err)
	finding := map[string]any{"severity": "low", "kind": "defect", "topic": nil, "confidence": .5, "problem": "p", "fix": "f", "file": nil, "start_line": nil, "end_line": nil}
	doc := map[string]any{"schema_version": float64(4), "summary": "s", "verdict": "fail", "findings": []any{finding}}
	finding["unlikely"] = false
	finding["nit"] = false
	require.NoError(t, validator.Validate(doc))
	delete(finding, "unlikely")
	require.Error(t, validator.Validate(doc))
	finding["unlikely"] = false
	delete(finding, "nit")
	require.Error(t, validator.Validate(doc))
}

func TestNitVersionAndRoundTrip(t *testing.T) {
	finding := Finding{Severity: "medium", Problem: "p", Fix: "f", Nit: true, Unlikely: true}
	doc := Document{Summary: "s", Verdict: VerdictFail, Findings: []Finding{finding}, Check: &Check{Status: CheckCompleted, Findings: []CheckedFinding{{Outcome: CheckKept, Finding: finding, Verdicts: []CheckVerdict{}}}}}
	old, err := doc.MarshalVersion3()
	require.NoError(t, err)
	assert.Contains(t, string(old), `"schema_version":3`)
	assert.NotContains(t, string(old), `"nit"`)
	assert.NotContains(t, string(old), `"unlikely"`)
	decoded, err := Decode(old)
	require.NoError(t, err)
	require.Len(t, decoded.Findings, 1)
	require.NotNil(t, decoded.Check)
	require.Len(t, decoded.Check.Findings, 1)
}

func TestFoldedMarkdown(t *testing.T) {
	doc := Document{Summary: "Summary", Findings: []Finding{
		{Severity: "high", Problem: "visible", Fix: "fix"},
		{Severity: "low", Nit: true, Problem: "nit", Fix: "fix"},
		{Severity: "medium", Problem: "also visible", Fix: "fix"},
		{Severity: "medium", Unlikely: true, Problem: "rare", Fix: "fix"},
	}}
	got := doc.FoldedMarkdown("")
	assert.Contains(t, got, "### 1. High")
	assert.Contains(t, got, "### 3. Medium")
	assert.NotContains(t, got, "**Problem:** nit")
	assert.NotContains(t, got, "**Problem:** rare")
	assert.Contains(t, got, "1 nit and 1 unlikely finding hidden")
	doc.Findings = doc.Findings[1:2]
	got = doc.FoldedMarkdown("")
	assert.NotContains(t, got, "## Findings")
	assert.NotContains(t, got, "No issues found")
	assert.Contains(t, got, "1 nit hidden")
	doc.Findings = nil
	assert.Equal(t, doc.Markdown(""), doc.FoldedMarkdown(""))
	doc.Legacy = &LegacyDocument{Markdown: "old"}
	assert.Equal(t, doc.Markdown(""), doc.FoldedMarkdown(""))
}

func TestFindingFoldsExceptions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		finding       Finding
		nit, unlikely bool
	}{
		{"critical", Finding{Severity: "critical", Nit: true, Unlikely: true}, false, false},
		{"high", Finding{Severity: "high", Nit: true, Unlikely: true}, false, false},
		{"security low", Finding{Severity: "low", Topic: TopicSecurity, Nit: true, Unlikely: true}, false, false},
		{"security medium", Finding{Severity: "medium", Topic: TopicSecurity, Nit: true, Unlikely: true}, false, false},
		{"real low", Finding{Severity: "low"}, false, false},
		{"medium nit", Finding{Severity: "medium", Nit: true}, true, false},
		{"nit and unlikely", Finding{Severity: "low", Nit: true, Unlikely: true}, true, false},
		{"unlikely low", Finding{Severity: "low", Unlikely: true}, false, true},
		{"unlikely medium", Finding{Severity: "medium", Unlikely: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nit, unlikely := tc.finding.Folds()
			assert.Equal(t, tc.nit, nit)
			assert.Equal(t, tc.unlikely, unlikely)
		})
	}
}
