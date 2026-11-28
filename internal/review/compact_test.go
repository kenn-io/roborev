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
	return CompactManifest{Version: 1, Sources: []CompactSource{{JobID: 12, ReviewUUID: uuid.New(), Findings: []CompactFinding{
		{ID: "F1", Finding: structuredreview.Finding{Severity: "high", Kind: "bug", Topic: "security", Confidence: 0.9, Problem: "first", Fix: "first fix", File: "a.go", StartLine: 1, EndLine: 1, Location: "a.go:1"}},
		{ID: "F2", Finding: structuredreview.Finding{Severity: "low", Kind: "bug", Confidence: 0.5, Nit: true, Unlikely: true, Problem: "second", Fix: "second fix"}},
	}}}}
}

func TestCompactPromptRoundTripAndVersions(t *testing.T) {
	m := compactTestManifest()
	m.Sources[0].Findings[0].Finding.Problem = "Unicode λ\n# roborev compact v2\n" + strings.Repeat("x", 100000)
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
		status, prefix, outcome string
		evidence                []CompactEvidence
		retained                int
	}{
		{"valid", "valid: ", structuredreview.CheckKept, nil, 2},
		{"unresolved", "unresolved: ", structuredreview.CheckKept, nil, 2},
		{"fixed", "fixed: ", structuredreview.CheckDropped, evidence, 1},
		{"false_positive", "false positive: ", structuredreview.CheckDropped, evidence, 1},
		{"duplicate", "duplicate of F2: ", structuredreview.CheckDropped, nil, 1},
		{"unknown", "unresolved: ", structuredreview.CheckKept, nil, 2},
		{"fixed", "unresolved: ", structuredreview.CheckKept, []CompactEvidence{{File: "missing.go", StartLine: 1, EndLine: 1, Quote: "x"}}, 2},
	} {
		t.Run(tc.prefix+tc.status, func(t *testing.T) {
			r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F1", Status: tc.status, Target: "F2", Reason: "agentwords", Evidence: tc.evidence}, {ID: "F2", Status: "valid", Reason: "target"}, {ID: "F99", Status: "valid", Reason: "unknown"}}})
			require.NoError(t, err)
			assert.Len(t, r.Structured.Findings, tc.retained)
			assert.Contains(t, r.Structured.Summary, "1 unknown decisions ignored")
			require.NotNil(t, r.Structured.Check)
			require.Len(t, r.Structured.Check.Findings, 2)
			check := r.Structured.Check.Findings[0]
			assert.Equal(t, tc.outcome, check.Outcome)
			assert.Equal(t, "first", check.Finding.Problem)
			assert.Contains(t, check.Verdicts[0].Reason, tc.prefix)
			assert.Contains(t, check.Verdicts[0].Reason, "agentwords")
			if tc.status == "fixed" && tc.retained == 2 {
				assert.Contains(t, check.Verdicts[0].Reason, "unresolved")
				assert.Contains(t, check.Verdicts[0].Reason, "evidence file is unreadable")
				assert.NotContains(t, check.Verdicts[0].Reason, "missing.go")
				assert.NotContains(t, r.Structured.Summary, "missing.go")
			}
		})
	}
	m.Sources[0].Findings[0].Finding.Kind = "defect"
	m.Sources[0].Findings[1].Finding.Kind = "improvement"
	r, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F1", Status: "duplicate", Target: "F2", Reason: "same"}, {ID: "F2", Status: "valid", Reason: "present"}}})
	require.NoError(t, err)
	require.Len(t, r.Structured.Findings, 1)
	assert.Equal(t, "defect", r.Structured.Findings[0].Kind)
	assert.Contains(t, r.Structured.Findings[0].Problem, "first")
	assert.Contains(t, r.Structured.Findings[0].Fix, "first fix")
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

func TestCompactEvidenceValidation(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("one\r\ntwo\r\n"), 0o600))
	assert.NoError(t, validateCompactEvidence(t.Context(), repo, []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 2, Quote: "one\ntwo"}}))
	for _, evidence := range [][]CompactEvidence{nil, {{File: "../a.go", StartLine: 1, EndLine: 1, Quote: "one"}}, {{File: "a.go", StartLine: 1, EndLine: 3, Quote: "one"}}, {{File: "a.go", StartLine: 1, EndLine: 1, Quote: "other"}}} {
		assert.Error(t, validateCompactEvidence(t.Context(), repo, evidence))
	}
}

func TestCompactEvidenceExactPath(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "guard.go"), []byte("guard\n"), 0o600))
	m := compactTestManifest()
	decision := CompactDecision{ID: "F1", Status: "fixed", Reason: "fixed", Evidence: []CompactEvidence{{File: "a/guard.go", StartLine: 1, EndLine: 1, Quote: "guard"}}}
	result, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{decision, {ID: "F2", Status: "valid", Reason: "present"}}})
	require.NoError(t, err)
	require.Len(t, result.Structured.Findings, 2)
	require.NotNil(t, result.Structured.Check)
	assert.Contains(t, result.Structured.Check.Findings[0].Verdicts[0].Reason, "unresolved")
	require.NoError(t, os.Mkdir(filepath.Join(repo, "a"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a", "guard.go"), []byte("guard\n"), 0o600))
	for _, name := range []string{"a/guard.go", "./guard.go", "a/../guard.go"} {
		decision.Evidence[0].File = name
		assert.NoError(t, validateCompactEvidence(t.Context(), repo, decision.Evidence), name)
	}
}

func TestCompactDuplicateTextOnlyOnce(t *testing.T) {
	for _, tc := range []struct{ name, problem, fix string }{
		{"original", "base", "base fix"},
		{"earlier", "other", "other fix"},
		{"short distinct", "oth", "other"},
		{"independent fields", "other fix", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compactTestManifest()
			m.Sources[0].Findings = []CompactFinding{
				{ID: "F1", Finding: structuredreview.Finding{Problem: "base", Fix: "base fix", Severity: "low"}},
				{ID: "F2", Finding: structuredreview.Finding{Problem: "other", Fix: "other fix", Severity: "high", Kind: "defect", Confidence: 0.9}},
				{ID: "F3", Finding: structuredreview.Finding{Problem: tc.problem, Fix: tc.fix}},
			}
			result, err := reconcileCompact(t.Context(), t.TempDir(), m, compactResponse{Version: 1, Decisions: []CompactDecision{
				{ID: "F1", Status: "valid", Reason: "kept"}, {ID: "F2", Status: "duplicate", Target: "F1", Reason: "duplicate"}, {ID: "F3", Status: "duplicate", Target: "F1", Reason: "duplicate"},
			}})
			require.NoError(t, err)
			require.Len(t, result.Structured.Findings, 1)
			f := result.Structured.Findings[0]
			problem, fix := "base\n\nAlso reported (job 12):\nother", "base fix\n\nAlso reported (job 12):\nother fix"
			if tc.problem != "base" && tc.problem != "other" {
				problem += "\n\nAlso reported (job 12):\n" + tc.problem
			}
			if tc.fix != "base fix" && tc.fix != "other fix" {
				fix += "\n\nAlso reported (job 12):\n" + tc.fix
			}
			assert.Equal(t, problem, f.Problem)
			assert.Equal(t, fix, f.Fix)
			assert.Equal(t, "high", f.Severity)
			assert.Equal(t, "defect", f.Kind)
			assert.Equal(t, 0.9, f.Confidence)
			assert.Equal(t, []int{1}, f.Sources)
			require.NotNil(t, result.Structured.Check)
			assert.Len(t, result.Structured.Check.Findings, 3)
			assert.Contains(t, result.Structured.Summary, "F3")
		})
	}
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

func TestCompactReviewPreservesMalformedRawOutput(t *testing.T) {
	const raw = `{"version":1,"summary":false,"decisions":[]}`
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) { return raw, nil }}
	result, err := RunCompactReview(t.Context(), a, t.TempDir(), "HEAD", "prompt", nil, compactTestManifest(), nil)
	require.Error(t, err)
	assert.Equal(t, raw, result.RawOutput)
}
