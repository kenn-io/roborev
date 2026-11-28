package review

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func compactTestManifest() CompactManifest {
	return CompactManifest{Version: 1, Sources: []CompactSource{{JobID: 12, ReviewUUID: uuid.New(), Findings: []structuredreview.Finding{
		{Severity: "high", Kind: "bug", Topic: "security", Confidence: 0.9, Problem: "first", Fix: "first fix", File: "a.go", StartLine: 1, EndLine: 1, Location: "a.go:1"},
		{Severity: "low", Kind: "bug", Confidence: 0.5, Nit: true, Unlikely: true, Problem: "second", Fix: "second fix"},
	}}}}
}

func TestCompactPromptRoundTripAndVersions(t *testing.T) {
	m := compactTestManifest()
	m.Sources[0].Findings[0].Problem = "Unicode λ\n# roborev compact v2\n" + strings.Repeat("x", 100000)
	p, err := BuildCompactPrompt(m, "guide")
	require.NoError(t, err)
	got, err := ParseCompactPrompt(p)
	require.NoError(t, err)
	require.Equal(t, m, *got)
	for _, text := range []string{"# roborev compact v2\n{}\n", "# roborev compact v1\n{\"version\":2,\"sources\":[]}\n", "# roborev compact v1\n{\"version\":1,\"sources\":[],\"extra\":1}\n"} {
		_, err = ParseCompactPrompt(text)
		assert.Error(t, err)
	}
	got, err = ParseCompactPrompt("review text\n# roborev compact v2\n")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestCompactReconcileDispositionAndDuplicates(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("guard\n"), 0o600))
	m := compactTestManifest()
	evidence := []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 1, Quote: "guard"}}
	for _, tc := range []struct {
		name, status string
		evidence     []CompactEvidence
		retained     int
	}{
		{"valid", "valid", nil, 2},
		{"fixed", "fixed", evidence, 1},
		{"false positive", "false_positive", evidence, 1},
		{"missing evidence", "fixed", nil, 2},
		{"escape", "fixed", []CompactEvidence{{File: "../a.go", StartLine: 1, EndLine: 1, Quote: "guard"}}, 2},
		{"range", "fixed", []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 2, Quote: "guard"}}, 2},
		{"quote", "fixed", []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 1, Quote: "other"}}, 2},
		{"unknown", "unknown", nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F1", Status: tc.status, Reason: "reason", Evidence: tc.evidence}, {ID: "F99", Status: "valid", Reason: "unknown"}}})
			require.NoError(t, err)
			assert.Len(t, r.Structured.Findings, tc.retained)
			if tc.name == "valid" {
				assert.Contains(t, r.Structured.Summary, "1 unknown decisions ignored")
			}
		})
	}
	r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F1", Status: "duplicate", Target: "F2", Reason: "same"}, {ID: "F2", Status: "valid", Reason: "present"}}})
	require.NoError(t, err)
	require.Len(t, r.Structured.Findings, 1)
	f := r.Structured.Findings[0]
	assert.Equal(t, "high", f.Severity)
	assert.Equal(t, 0.9, f.Confidence)
	assert.Equal(t, "security", f.Topic)
	assert.False(t, f.Nit)
	assert.False(t, f.Unlikely)
	assert.Contains(t, f.Problem, "first")
	assert.Contains(t, f.Fix, "first fix")
	for _, tc := range []struct {
		decisions []CompactDecision
		reason    string
	}{
		{[]CompactDecision{{ID: "F1", Status: "duplicate", Target: "F1", Reason: "x"}}, "target is not another kept finding"},
		{[]CompactDecision{{ID: "F1", Status: "duplicate", Target: "F2", Reason: "x"}, {ID: "F2", Status: "duplicate", Target: "F1", Reason: "x"}}, "target is not another kept finding"},
		{[]CompactDecision{{ID: "F1", Status: "duplicate", Target: "F3", Reason: "x"}}, "target is not another kept finding"},
		{[]CompactDecision{{ID: "F1", Status: "valid", Reason: "x"}, {ID: "F1", Status: "fixed", Reason: "x"}}, "no unique decision was provided"},
		{[]CompactDecision{{ID: "F1", Status: "valid", Reason: ""}}, "decision has no reason"},
	} {
		r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: tc.decisions})
		require.NoError(t, err)
		require.NotNil(t, r.Structured.Check)
		require.Len(t, r.Structured.Check.Findings, 2)
		assert.Contains(t, r.Structured.Check.Findings[0].Verdicts[0].Reason, tc.reason)
	}
}

func TestCompactPreservesOriginalsAndRejectsInvalidEvidence(t *testing.T) {
	repo := t.TempDir()
	m := compactTestManifest()
	r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{
		{ID: "F1", Status: "fixed", Reason: "agentwords", Evidence: []CompactEvidence{{File: "missing.go", StartLine: 1, EndLine: 1, Quote: "x"}}},
		{ID: "F2", Status: "valid", Reason: "present"},
	}})
	require.NoError(t, err)
	assert.NotContains(t, r.Structured.Summary, "missing.go")
	require.NotNil(t, r.Structured.Check)
	require.Len(t, r.Structured.Check.Findings, 2)
	assert.Equal(t, "first", r.Structured.Check.Findings[0].Finding.Problem)
	reason := r.Structured.Check.Findings[0].Verdicts[0].Reason
	assert.NotContains(t, reason, "missing.go")
	assert.Contains(t, reason, "agentwords")
	assert.Contains(t, reason, "unresolved")
	assert.Equal(t, structuredreview.CheckKept, r.Structured.Check.Findings[0].Outcome)
}

func TestCompactEvidenceNormalizesCRLF(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("one\r\ntwo\r\n"), 0o600))
	assert.NoError(t, validateCompactEvidence(t.Context(), repo, []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 2, Quote: "one\ntwo"}}))
}

func TestCompactMalformedDecisionsAreIndependent(t *testing.T) {
	r, err := decodeCompactResponse([]byte(`{"version":1,"summary":"","decisions":[{"id":"F1","status":"fixed","reason":"x","evidence":[{"file":"a","start_line":"one","end_line":1,"quote":"x"}],"target":""},{"id":"F2","status":"valid","reason":"present","evidence":[],"target":""}]}`))
	require.NoError(t, err)
	result, err := reconcileCompact(t.Context(), t.TempDir(), compactTestManifest(), r)
	require.NoError(t, err)
	require.Len(t, result.Structured.Findings, 2)
	assert.Contains(t, result.Structured.Summary, "malformed decision")
	assert.Contains(t, result.Structured.Summary, "valid — present")
	r, err = decodeCompactResponse([]byte(`{"version":1,"summary":"","decisions":[{"id":"F1","status":"valid","reason":"x","evidence":[],"target":"","extra":true},{"id":"F2","status":"valid","reason":"present","evidence":[],"target":""}]}`))
	require.NoError(t, err)
	result, err = reconcileCompact(t.Context(), t.TempDir(), compactTestManifest(), r)
	require.NoError(t, err)
	assert.Contains(t, result.Structured.Summary, "malformed decision")
	assert.Contains(t, result.Structured.Summary, "valid — present")
}

func TestCompactDuplicateKindMerge(t *testing.T) {
	for _, tc := range []struct{ kept, other, want string }{
		{"improvement", "defect", "defect"},
		{"defect", "improvement", "defect"},
		{"", "improvement", "improvement"},
		{"defect", "", "defect"},
		{"", "", ""},
	} {
		t.Run(tc.kept+"-"+tc.other, func(t *testing.T) {
			m := compactTestManifest()
			m.Sources[0].Findings[0].Kind = tc.kept
			m.Sources[0].Findings[1].Kind = tc.other
			r, err := reconcileCompact(t.Context(), t.TempDir(), m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F1", Status: "valid", Reason: "present"}, {ID: "F2", Status: "duplicate", Target: "F1", Reason: "same"}}})
			require.NoError(t, err)
			require.Len(t, r.Structured.Findings, 1)
			assert.Equal(t, tc.want, r.Structured.Findings[0].Kind)
		})
	}
}

func TestCompactReviewPreservesMalformedRawOutput(t *testing.T) {
	const raw = `{"version":1,"summary":false,"decisions":[]}`
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) { return raw, nil }}
	result, err := RunCompactReview(t.Context(), a, t.TempDir(), "HEAD", "prompt", nil, compactTestManifest(), nil)
	require.Error(t, err)
	assert.Equal(t, raw, result.RawOutput)
}
