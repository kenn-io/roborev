package review

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestCompactRequestIDsMatchDecisions(t *testing.T) {
	m := compactTestManifest()
	m.Sources[0].Findings[0].Problem = "issuealpha"
	m.Sources[0].Findings[1].Problem = "issuebeta"
	m.Sources = append(m.Sources, CompactSource{JobID: 13, Findings: []structuredreview.Finding{{Severity: "low", Problem: "issuegamma", Fix: "fix"}}})
	prompt, err := BuildCompactPrompt(m, "")
	require.NoError(t, err)
	var gotPrompt string
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		gotPrompt = p
		return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"valid","reason":"one","evidence":[],"target":""},{"id":"F2","status":"unresolved","reason":"two","evidence":[],"target":""},{"id":"F3","status":"valid","reason":"three","evidence":[],"target":""}]}`, nil
	}}
	result, err := RunCompactReview(t.Context(), a, t.TempDir(), "HEAD", prompt, nil, m, nil)
	require.NoError(t, err)
	// The request must say which ID belongs to which finding. Read the
	// manifest line the agent received and map each ID to its finding.
	var request struct {
		Sources []struct {
			Findings []struct {
				ID      string `json:"id"`
				Finding struct {
					Problem string `json:"problem"`
				} `json:"finding"`
			} `json:"findings"`
		} `json:"sources"`
	}
	line, _, _ := strings.Cut(strings.TrimPrefix(gotPrompt, CompactPromptPrefix), "\n")
	require.NoError(t, json.Unmarshal([]byte(line), &request))
	problems := map[string]string{}
	for _, source := range request.Sources {
		for _, f := range source.Findings {
			problems[f.ID] = f.Finding.Problem
		}
	}
	assert.Equal(t, map[string]string{"F1": "issuealpha", "F2": "issuebeta", "F3": "issuegamma"}, problems)
	require.Len(t, result.Structured.Check.Findings, 3)
	for i, reason := range []string{"one", "two", "three"} {
		assert.Contains(t, result.Structured.Check.Findings[i].Verdicts[0].Reason, reason)
	}
}

func TestCompactCheckDistinguishesDispositions(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("guard\n"), 0o600))
	m := compactTestManifest()
	var records []structuredreview.CheckedFinding
	for _, status := range []string{"valid", "unresolved", "fixed", "false_positive", "duplicate"} {
		decision := CompactDecision{ID: "F1", Status: status, Reason: "same", Evidence: []CompactEvidence{{File: "a.go", StartLine: 1, EndLine: 1, Quote: "guard"}}}
		if status == "duplicate" {
			decision.Target = "F2"
		}
		result, err := reconcileCompact(t.Context(), repo, m, compactResponse{Version: 1, Decisions: []CompactDecision{decision, {ID: "F2", Status: "valid", Reason: "target"}}})
		require.NoError(t, err)
		require.Len(t, result.Structured.Check.Findings, 2)
		records = append(records, result.Structured.Check.Findings[0])
	}
	for i := range records {
		assert.Contains(t, records[i].Verdicts[0].Reason, "same", "the agent's own reason must survive")
		for j := 0; j < i; j++ {
			assert.NotEqual(t, records[j], records[i], "dispositions %d and %d must be distinguishable in the check", j, i)
		}
	}
}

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

func TestCompactSynthesisPreservesAttribution(t *testing.T) {
	m := CompactManifest{Version: 1, Sources: []CompactSource{
		{JobID: 1, SourceLabels: []string{"reviewer alpha", "reviewer beta", "reviewer gamma"}, Findings: []structuredreview.Finding{{Severity: "low", Problem: "original", Fix: "fix", Sources: []int{2, 3}}}},
		{JobID: 2, SourceLabels: []string{"reviewer delta", "reviewer epsilon"}, Findings: []structuredreview.Finding{{Severity: "low", Problem: "other", Fix: "fix", Sources: []int{1}}}},
	}}
	prompt, err := BuildCompactPrompt(m, "")
	require.NoError(t, err)
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"valid","reason":"present","evidence":[],"target":""},{"id":"F2","status":"unresolved","reason":"present","evidence":[],"target":""}]}`, nil
	}}
	result, err := RunCompactReview(t.Context(), a, t.TempDir(), "HEAD", prompt, nil, m, nil)
	require.NoError(t, err)
	doc := result.Structured
	require.NotNil(t, doc.Check)
	require.Len(t, doc.Check.Findings, 2)
	assert.Equal(t, []string{"job 1", "reviewer beta", "reviewer gamma"}, resolvedCompactLabels(doc.SourceLabels, doc.Check.Findings[0].Finding.Sources))
	assert.Equal(t, []string{"job 2", "reviewer delta"}, resolvedCompactLabels(doc.SourceLabels, doc.Check.Findings[1].Finding.Sources))
	assert.Subset(t, doc.SourceLabels, []string{"reviewer alpha", "reviewer beta", "reviewer gamma", "reviewer delta", "reviewer epsilon"})
}
