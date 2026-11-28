package review

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// resolvedCompactLabels makes the assertion independent of source numbering.
func resolvedCompactLabels(labels []string, sources []int) []string {
	var names []string
	for _, n := range sources {
		if n >= 1 && n <= len(labels) {
			names = append(names, labels[n-1])
		}
	}
	return names
}

func TestCompactPreservesAttribution(t *testing.T) {
	m := CompactManifest{Version: 1, Sources: []CompactSource{
		{JobID: 1, SourceLabels: []string{"reviewer alpha", "reviewer beta", "reviewer gamma"}, Findings: []CompactFinding{{ID: "F1", Finding: structuredreview.Finding{Severity: "low", Problem: "original", Fix: "fix", Sources: []int{2, 3}}}}},
		{JobID: 2, SourceLabels: []string{"reviewer delta", "reviewer epsilon"}, Findings: []CompactFinding{{ID: "F2", Finding: structuredreview.Finding{Severity: "low", Problem: "other", Fix: "fix", Sources: []int{1}}}}},
	}}
	result, err := reconcileCompact(t.Context(), t.TempDir(), m, compactResponse{Version: 1, Decisions: []CompactDecision{{ID: "F2", Status: "unresolved", Reason: "second"}, {ID: "F1", Status: "valid", Reason: "first"}}})
	require.NoError(t, err)
	doc := result.Structured
	require.NotNil(t, doc.Check)
	require.Len(t, doc.Check.Findings, 2)
	assert.Contains(t, doc.Check.Findings[0].Verdicts[0].Reason, "first")
	assert.Contains(t, doc.Check.Findings[1].Verdicts[0].Reason, "second")
	assert.Equal(t, []string{"job 1", "reviewer beta", "reviewer gamma"}, resolvedCompactLabels(doc.SourceLabels, doc.Check.Findings[0].Finding.Sources))
	assert.Equal(t, []string{"job 2", "reviewer delta"}, resolvedCompactLabels(doc.SourceLabels, doc.Check.Findings[1].Finding.Sources))
	assert.Subset(t, doc.SourceLabels, []string{"reviewer alpha", "reviewer beta", "reviewer gamma", "reviewer delta", "reviewer epsilon"})
}
