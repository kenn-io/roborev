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
		{ID: "F1", Finding: structuredreview.Finding{Severity: "high", Kind: "defect", Topic: "security", Confidence: 0.9, Problem: "first", Fix: "first fix", File: "a.go", StartLine: 1, EndLine: 1, Location: "a.go:1"}},
		{ID: "F2", Finding: structuredreview.Finding{Severity: "low", Kind: "defect", Confidence: 0.5, Nit: true, Unlikely: true, Problem: "second", Fix: "second fix"}},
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
		require.Error(t, err)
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
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outer, "a.go"), []byte("one\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("one\r\ntwo\r\n"), 0o600))
	assert.NoError(t, validateCompactEvidence(t.Context(), repo, []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 2, Quote: "one\ntwo"}}))
	for _, evidence := range [][]CompactEvidence{
		nil,
		{{File: "../a.go", StartLine: 1, EndLine: 1, Quote: "one"}},
		{{File: filepath.ToSlash(filepath.Join(outer, "a.go")), StartLine: 1, EndLine: 1, Quote: "one"}},
		{{File: "a.go", StartLine: 1, EndLine: 3, Quote: "one"}},
		{{File: "a.go", StartLine: 1, EndLine: 1, Quote: "other"}},
	} {
		require.Error(t, validateCompactEvidence(t.Context(), repo, evidence))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, "guard.go"), []byte("guard\n"), 0o600))
	evidence := []CompactEvidence{{File: "a/guard.go", StartLine: 1, EndLine: 1, Quote: "guard"}}
	require.Error(t, validateCompactEvidence(t.Context(), repo, evidence))
	require.NoError(t, os.Mkdir(filepath.Join(repo, "a"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a", "guard.go"), []byte("guard\n"), 0o600))
	for _, name := range []string{"a/guard.go", "./guard.go", "a/../guard.go"} {
		evidence[0].File = name
		assert.NoError(t, validateCompactEvidence(t.Context(), repo, evidence), name)
	}
}

func TestCompactDuplicateTextOnlyOnce(t *testing.T) {
	for _, tc := range []struct{ name, problem, fix, wantProblem, wantFix string }{
		{"original", "base", "base fix", "base\n\nAlso reported (job 12):\nother", "base fix\n\nAlso reported (job 12):\nother fix"},
		{"earlier", "other", "other fix", "base\n\nAlso reported (job 12):\nother", "base fix\n\nAlso reported (job 12):\nother fix"},
		{"short distinct", "oth", "other", "base\n\nAlso reported (job 12):\nother\n\nAlso reported (job 12):\noth", "base fix\n\nAlso reported (job 12):\nother fix\n\nAlso reported (job 12):\nother"},
		{"independent fields", "other fix", "other", "base\n\nAlso reported (job 12):\nother\n\nAlso reported (job 12):\nother fix", "base fix\n\nAlso reported (job 12):\nother fix\n\nAlso reported (job 12):\nother"},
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
			assert.Equal(t, tc.wantProblem, f.Problem)
			assert.Equal(t, tc.wantFix, f.Fix)
			assert.Equal(t, "high", f.Severity)
			assert.Equal(t, []int{1}, f.Sources)
			require.NotNil(t, result.Structured.Check)
			assert.Len(t, result.Structured.Check.Findings, 3)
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
	assert.Zero(t, strings.Compare(raw, result.RawOutput))
}
