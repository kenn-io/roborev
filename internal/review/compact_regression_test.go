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

func TestR3CompactRequestIDsMatchDecisions(t *testing.T) {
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

func TestR3CompactCheckDistinguishesDispositions(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("guard\n"), 0600))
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

func TestR3CompactRejectedDecisionKeepsAgentReason(t *testing.T) {
	m := compactTestManifest()
	decision := CompactDecision{ID: "F1", Status: "fixed", Reason: "agentwords", Evidence: []CompactEvidence{{File: "missing.go", StartLine: 1, EndLine: 1, Quote: "x"}}}
	result, err := reconcileCompact(t.Context(), t.TempDir(), m, compactResponse{Version: 1, Decisions: []CompactDecision{decision}})
	require.NoError(t, err)
	reason := result.Structured.Check.Findings[0].Verdicts[0].Reason
	assert.Contains(t, reason, "agentwords")
	assert.Contains(t, reason, "unresolved")
	assert.Equal(t, structuredreview.CheckKept, result.Structured.Check.Findings[0].Outcome)
}
