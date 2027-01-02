package review

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

const validSynthesisJSON = `{"schema_version":4,"summary":"synthesized output","verdict":"pass","findings":[{"severity":"medium","kind":"defect","confidence":0.8,"problem":"combined","fix":"fix","file":"file.go","start_line":1,"end_line":1,"sources":[1]}]}`

func TestRunSynthesisAgentPrefersSchemaReviewOverPlainReview(t *testing.T) {
	var (
		reviewCalled bool
		gotSchema    jsontext.Value
		gotRepoPath  string
	)
	a := &structuredBatchAgent{
		name: "structured-synthesis",
		reviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			reviewCalled = true
			return "", errors.New("plain review must not be used when ReviewWithSchema exists")
		},
		schemaFn: func(_ context.Context, repoPath, _, _ string, schema jsontext.Value, _ io.Writer) (jsontext.Value, error) {
			gotSchema = schema
			gotRepoPath = repoPath
			return jsontext.Value(validSynthesisJSON), nil
		},
	}
	reviews := []ReviewResult{{Agent: "codex", Status: ResultDone, Output: "Found issue A"}}
	cleaned := false

	doc, _, err := RunSynthesisAgent(t.Context(), a, reviews, "prompt", "", nil, SynthesisHooks{
		Checkout: func() (SynthesisCheckout, error) {
			return SynthesisCheckout{RepoPath: "/repo", GitRef: "HEAD", Cleanup: func() { cleaned = true }}, nil
		},
	})
	require.NoError(t, err)
	assert := assert.New(t)
	assert.False(reviewCalled)
	assert.JSONEq(string(SynthesisSchema), string(gotSchema))
	assert.Equal("/repo", gotRepoPath, "schema review runs against the reviewed checkout")
	assert.True(cleaned, "checkout cleanup must run after the agent")
	assert.Equal([]int{1}, doc.Findings[0].Sources)
}

func TestSynthesize_Formatting(t *testing.T) {
	tests := []struct {
		name          string
		results       []ReviewResult
		expectedErr   error
		expectedTexts []string
	}{
		{
			name: "AllFailed",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     "failed",
					Error:      "agent crashed",
				},
			},
			expectedErr: ErrAllFailed,
			expectedTexts: []string{
				"Review Failed",
			},
		},
		{
			name: "SingleSuccess",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     "done",
					Output:     "No issues found.",
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Passed",
				"No issues found.",
			},
		},
		{
			name: "SingleStructuredSuccess",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "custom",
					Status:     "done",
					Output:     "High: no actionable findings.",
					Verdict:    storage.VerdictPass,
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Passed",
				"High: no actionable findings.",
			},
		},
		{
			name: "SingleStructuredFailure",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "custom",
					Status:     "done",
					Output:     "No issues found.",
					Verdict:    storage.VerdictFail,
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Complete",
				"No issues found.",
			},
		},
		{
			name: "SingleSeverityThresholdMet",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "review",
					Status:     "done",
					Output:     "SEVERITY_THRESHOLD_MET",
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Passed",
			},
		},
		{
			name: "ThresholdMetWithFindings",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "review",
					Status:     "done",
					Output:     "SEVERITY_THRESHOLD_MET\n\n- High: critical bug found",
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Complete",
			},
		},
		{
			name: "AllQuota",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     "failed",
					Error:      QuotaErrorPrefix + "exhausted",
				},
			},
			expectedErr: nil,
			expectedTexts: []string{
				"Review Skipped",
			},
		},
		{
			name: "EmptyOnly",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     ResultDone,
					Output:     "No review output generated",
				},
			},
			expectedTexts: []string{
				"Review Skipped",
			},
		},
		{
			name: "OutageAndQuota",
			results: []ReviewResult{
				{Agent: "codex", Status: ResultFailed, Error: OutageErrorPrefix + "overloaded"},
				{Agent: "gemini", Status: ResultFailed, Error: QuotaErrorPrefix + "exhausted"},
			},
			expectedTexts: []string{
				"Review Skipped",
			},
		},
		{
			name: "SkippedAndOutage",
			results: []ReviewResult{
				{ReviewType: "review", Status: ResultSkipped, Skipped: true, SkipReason: "all files excluded"},
				{ReviewType: "security", Status: ResultFailed, Error: OutageErrorPrefix + "overloaded"},
			},
			expectedTexts: []string{"Review Skipped", "skipped (provider unavailable)"},
		},
		{
			name: "SkippedAndFailure",
			results: []ReviewResult{
				{ReviewType: "review", Status: ResultSkipped, Skipped: true},
				{ReviewType: "security", Status: ResultFailed, Error: "agent crashed"},
			},
			expectedErr:   ErrAllFailed,
			expectedTexts: []string{"Review Failed"},
		},
		{
			name: "PlaceholderAndFailure",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     ResultDone,
					Output:     "No review output generated",
				},
				{
					Agent:      "gemini",
					ReviewType: "security",
					Status:     ResultFailed,
					Error:      "agent crashed",
				},
			},
			expectedErr: ErrAllFailed,
			expectedTexts: []string{
				"Review Failed",
			},
		},
		{
			name: "WhitespaceAndFailure",
			results: []ReviewResult{
				{
					Agent:      "codex",
					ReviewType: "security",
					Status:     ResultDone,
					Output:     " \n\t",
				},
				{
					Agent:      "gemini",
					ReviewType: "security",
					Status:     ResultFailed,
					Error:      "agent crashed",
				},
			},
			expectedErr: ErrAllFailed,
			expectedTexts: []string{
				"Review Failed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synthesis, err := Synthesize(
				t.Context(), tt.results, SynthesizeOpts{
					HeadSHA: "abc123456789",
				})
			comment := synthesis.GitHubComment
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
			}
			for _, text := range tt.expectedTexts {
				assert.Contains(t, comment, text)
			}
			assert.NotContains(t, comment, "Agent:")
			assert.NotContains(t, comment, "Type:")
		})
	}
}

func TestSynthesize_FallsBackToRaw(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		agent          *mockAgent
		agentName      string
		results        []ReviewResult
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:      "agent error",
			agent:     &mockAgent{name: "failing-synth", err: errors.New("agent exploded")},
			agentName: "failing-synth",
			results: []ReviewResult{
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "Found issue A"},
				{Agent: "codex", ReviewType: "design", Status: "done", Output: "Design looks good"},
			},
			wantContains:   []string{"Synthesis unavailable", "Found issue A", "Design looks good"},
			wantNotContain: []string{"codex —", "security", "design"},
		},
		{
			name: "invalid JSON",
			agent: &mockAgent{
				name: "invalid-synthesis",
				reviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
					return "Markdown without structured synthesis JSON.", nil
				},
			},
			agentName: "invalid-synthesis",
			results: []ReviewResult{
				{Status: ResultDone, Output: "Finding A"},
				{Status: ResultDone, Output: "Finding B"},
			},
			wantContains: []string{"Synthesis unavailable", "Finding A", "Finding B"},
		},
		{
			name:      "missing agent with mixed success and failure",
			agentName: "nonexistent-synthesis-agent",
			results: []ReviewResult{
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "Found vulnerability"},
				{Agent: "gemini", ReviewType: "security", Status: "failed", Error: "agent crashed"},
			},
			wantContains: []string{"Combined Review"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.agent != nil {
				agent.RegisterForTest(t, tt.agent)
			}
			synthesis, err := Synthesize(t.Context(), tt.results, SynthesizeOpts{
				Agent:   tt.agentName,
				HeadSHA: "def456789012",
			})
			require.NoError(t, err)
			for _, want := range tt.wantContains {
				assert.Contains(t, synthesis.GitHubComment, want)
			}
			for _, unwanted := range tt.wantNotContain {
				assert.NotContains(t, synthesis.GitHubComment, unwanted)
			}
		})
	}
}

func TestSynthesize_PassesGitRefToAgent(t *testing.T) {
	t.Parallel()
	var capturedGitRef string
	cap := &mockAgent{
		name: "capture",
		reviewFn: func(_ context.Context, _, gitRef, _ string, _ io.Writer) (string, error) {
			capturedGitRef = gitRef
			return validSynthesisJSON, nil
		},
	}
	agent.RegisterForTest(t, cap)

	results := []ReviewResult{
		{Agent: "codex", ReviewType: "security", Status: "done", Output: "Found issue A"},
		{Agent: "codex", ReviewType: "design", Status: "done", Output: "Design looks good"},
	}

	_, err := Synthesize(t.Context(), results, SynthesizeOpts{
		Agent: "capture", GitRef: "aaa111..bbb222", HeadSHA: "bbb222",
	})
	require.NoError(t, err)
	assert.Equal(t, "aaa111..bbb222", capturedGitRef, "gitRef")
}

func TestSynthesize_UsesReviewEntrypoint(t *testing.T) {
	t.Parallel()
	var (
		reviewCalled bool
		synthPrompt  string
	)
	synth := &mockAgent{
		name: "synthesis-entrypoint",
		reviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
			reviewCalled = true
			synthPrompt = prompt
			return validSynthesisJSON, nil
		},
	}
	agent.RegisterForTest(t, synth)

	results := []ReviewResult{
		{Agent: "codex", ReviewType: "default", Status: "done", Output: "Found issue A"},
		{Agent: "codex", ReviewType: "security", Status: "done", Output: "Found issue B"},
	}

	synthesis, err := Synthesize(t.Context(), results, SynthesizeOpts{
		Agent: "synthesis-entrypoint", GitRef: "aaa111..bbb222", HeadSHA: "bbb222",
	})
	require.NoError(t, err)
	assert.Contains(t, synthesis.GitHubComment, "`file.go:1`: combined\n\n  **Fix:** fix")
	assert.True(t, reviewCalled, "synthesis uses the ordinary review entrypoint")
	assert.Contains(t, synthPrompt, "Found issue A")
	assert.NotContains(t, synthPrompt, "Review the code changes in commit")
}

func TestSynthesizeFiltersStructuredResultWithoutReparsingSummary(t *testing.T) {
	structured := StructuredReview{
		SchemaVersion: storage.StructuredReviewSchemaVersion,
		Summary:       "High: no actionable findings.",
		Findings: []StructuredFinding{{
			Severity: "low",
			Problem:  "Name is vague.",
			Fix:      "Rename it.",
		}},
	}
	result := ReviewResult{
		Agent:      "codex",
		ReviewType: "custom",
		Status:     ResultDone,
		Structured: &structured,
	}.ApplyMinSeverity("low")

	synthesis, err := Synthesize(t.Context(), []ReviewResult{result}, SynthesizeOpts{
		MinSeverity: "high",
		HeadSHA:     "abc123",
	})
	comment := synthesis.GitHubComment

	require.NoError(t, err)
	assert.Contains(t, comment, "Review Passed")
	assert.Contains(t, comment, "No findings at or above high severity.")
	assert.NotContains(t, comment, "Name is vague", "CI comments hide findings below the threshold")
}

func TestSynthesizeCommentsInheritReviewThreshold(t *testing.T) {
	doc := StructuredReview{SchemaVersion: 2, Summary: "Complete review.", Findings: []StructuredFinding{
		{Severity: "low", Problem: "Minor naming issue.", Fix: "Rename it."},
	}}
	for _, structured := range []bool{false, true} {
		for _, fallback := range []bool{false, true} {
			for _, ciSeverity := range []string{"", "low"} {
				result := ReviewResult{Status: ResultDone, Output: "### Low\nMinor naming issue."}
				if structured {
					result.Structured = &doc
				}
				result = result.ApplyMinSeverity("medium")
				results := []ReviewResult{result}
				if fallback {
					results = append(results, result)
				}
				synthesis, err := Synthesize(t.Context(), results, SynthesizeOpts{
					Agent: "nonexistent-synthesis-agent", MinSeverity: ciSeverity,
				})
				require.NoError(t, err)
				if ciSeverity == "" {
					assert.NotContains(t, synthesis.GitHubComment, "Minor naming issue.", "empty CI threshold inherits medium")
				} else {
					assert.Contains(t, synthesis.GitHubComment, "Minor naming issue.", "explicit low overrides medium")
				}
				assert.Contains(t, synthesis.Output, "Minor naming issue.")
			}
		}
	}
}

func TestSynthesizeGroupsVisibleFindings(t *testing.T) {
	t.Parallel()
	doc := StructuredReview{
		SchemaVersion: 2,
		Summary:       "Review summary includes a minor naming issue.",
		Verdict:       "fail",
		Findings: []StructuredFinding{
			{Severity: "low", Problem: "Minor naming issue.", Fix: "Rename it."},
			{Severity: "medium", Location: "worker.go:20", Problem: "Missing cleanup.", Fix: "Close the resource."},
			{Severity: "high", Location: "worker.go:10", Problem: "State is lost.", Fix: "Persist it."},
			{Severity: "medium", Problem: "Errors are ignored.", Fix: "Return the error."},
		},
	}
	for i := range doc.Findings {
		doc.Findings[i].Sources = []int{1}
	}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	for _, mode := range []string{"single", "synthesis", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			synth := &structuredBatchAgent{result: raw}
			synth.name = "comment-synth"
			if mode == "fallback" {
				synth.err = errors.New("synthesis failed")
			}
			agent.RegisterForTest(t, synth)
			result := ReviewResult{Agent: "codex", Status: ResultDone, Structured: &doc}.ApplyMinSeverity("low")
			results := []ReviewResult{result}
			if mode != "single" {
				results = append(results, result)
			}
			synthesis, err := Synthesize(t.Context(), results, SynthesizeOpts{Agent: synth.Name(), MinSeverity: "medium"})
			comment := synthesis.GitHubComment
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Contains(comment, "### High\n\n- `worker.go:10`: State is lost.\n\n  **Fix:** Persist it.")
			assert.Contains(comment, "### Medium\n\n- `worker.go:20`: Missing cleanup.\n\n  **Fix:** Close the resource.")
			assert.Contains(comment, "- Errors are ignored.\n\n  **Fix:** Return the error.")
			assert.NotContains(comment, "Minor naming issue.")
			assert.Contains(synthesis.Output, "Minor naming issue.", "complete output retains low findings in every path")
			assert.NotContains(comment, "Agent assessment")
			assert.Len(doc.Findings, 4, "presentation must preserve the stored findings")
			assert.Contains(doc.Markdown("medium"), "Minor naming issue.")
		})
	}
}

func TestSynthesize_EmptyAgentAutoSelectsAvailableAgent(t *testing.T) {
	t.Setenv("PATH", "")

	var reviewCalled bool
	synth := &mockAgent{
		name: "synthesis-entrypoint",
		reviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			reviewCalled = true
			return validSynthesisJSON, nil
		},
	}
	agent.RegisterForTest(t, synth)

	results := []ReviewResult{
		{Agent: "codex", ReviewType: "default", Status: "done", Output: "Found issue A"},
		{Agent: "codex", ReviewType: "security", Status: "done", Output: "Found issue B"},
	}

	synthesis, err := Synthesize(t.Context(), results, SynthesizeOpts{
		GitRef: "aaa111..bbb222", HeadSHA: "bbb222",
	})
	require.NoError(t, err)
	assert.Contains(t, synthesis.GitHubComment, "`file.go:1`: combined\n\n  **Fix:** fix")
	assert.True(t, reviewCalled, "synthesis uses the ordinary review entrypoint")
}

func TestSynthesize_PassesGlobalConfigToResolver(t *testing.T) {
	originalResolver := getAvailableWithConfig
	t.Cleanup(func() { getAvailableWithConfig = originalResolver })

	var seenAgent string
	var seenCfg *config.Config
	cap := &mockAgent{name: "capture", output: validSynthesisJSON}
	getAvailableWithConfig = func(_ *config.RepoConfig, agentName string, cfg *config.Config, backups ...string) (agent.Agent, error) {
		seenAgent = agentName
		seenCfg = cfg
		return cap, nil
	}

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"custom-acp": {Command: "acp-agent"},
	}}
	results := []ReviewResult{
		{Agent: "codex", ReviewType: "security", Status: "done", Output: "issue A"},
		{Agent: "codex", ReviewType: "design", Status: "done", Output: "issue B"},
	}

	synthesis, err := Synthesize(t.Context(), results, SynthesizeOpts{
		Agent: "custom-acp", GlobalConfig: cfg, HeadSHA: "abc123", GitRef: "abc123..def456",
	})
	require.NoError(t, err)
	require.Equal(t, "custom-acp", seenAgent, "resolver agent")
	require.Same(t, cfg, seenCfg, "resolver cfg pointer mismatch")
	assert.Contains(t, synthesis.GitHubComment, "`file.go:1`: combined\n\n  **Fix:** fix")
}

func TestSynthesisDisplayPolicyAcrossOutcomes(t *testing.T) {
	t.Parallel()
	for _, policy := range []struct {
		name    string
		ci      string
		members []string
		visible []string
	}{
		{"inherited mixed", "", []string{"high", "medium"}, []string{"Medium finding.", "High finding."}},
		{"explicit low", "low", []string{"high", "medium"}, []string{"Low finding.", "Medium finding.", "High finding."}},
		{"explicit high", "high", []string{"high", "medium"}, []string{"High finding."}},
		{"unfiltered member", "", []string{"high", ""}, []string{"Low finding.", "Medium finding.", "High finding."}},
	} {
		for _, outcome := range []string{"synthesis", "fallback"} {
			t.Run(policy.name+"/"+outcome, func(t *testing.T) {
				// The document doubles as the synthesis agent's output, so it
				// carries the live schema version.
				doc := StructuredReview{SchemaVersion: storage.StructuredReviewSchemaVersion, Verdict: "fail", Summary: "Review complete.", Findings: []StructuredFinding{
					{Severity: "low", Kind: "defect", Confidence: 0.6, Problem: "Low finding.", Fix: "Fix it.", Sources: []int{1}},
					{Severity: "medium", Kind: "defect", Confidence: 0.7, Problem: "Medium finding.", Fix: "Fix it.", Sources: []int{1}},
					{Severity: "high", Kind: "defect", Confidence: 0.9, Problem: "High finding.", Fix: "Fix it.", Sources: []int{1}},
				}}
				raw, err := json.Marshal(doc)
				require.NoError(t, err)
				a := &structuredBatchAgent{name: "policy-outcome", result: raw}
				if outcome == "fallback" {
					a.err = errors.New("synthesis unavailable")
				}
				agent.RegisterForTest(t, a)
				// Only the high-threshold member reports findings. The second
				// member contributes its policy and a substantive passing review.
				results := []ReviewResult{
					{Status: ResultDone, Output: doc.Markdown(""), Structured: &doc, MinSeverity: policy.members[0]},
					{Status: ResultDone, Output: "No issues found.", MinSeverity: policy.members[1]},
				}
				result, err := Synthesize(t.Context(), results, SynthesizeOpts{Agent: a.Name(), MinSeverity: policy.ci})
				require.NoError(t, err)
				assert := assert.New(t)
				assert.Equal(outcome == "fallback", strings.Contains(result.GitHubComment, "Synthesis unavailable."))
				for _, finding := range doc.Findings {
					assert.Contains(result.Output, finding.Problem)
					assert.Equal(slices.Contains(policy.visible, finding.Problem), strings.Contains(result.GitHubComment, finding.Problem), finding.Problem)
				}
				assert.Equal(policy.members[0], results[0].MinSeverity, "publication must not mutate member policy")
				assert.Len(results[0].Structured.Findings, 3)
			})
		}
	}
}

func TestSynthesizeRawFallbackFoldsFindings(t *testing.T) {
	doc := StructuredReview{Findings: []StructuredFinding{
		{Severity: "medium", Nit: true, Problem: "Folded nit", Fix: "Fix it"},
		{Severity: "low", Unlikely: true, Problem: "Below floor", Fix: "Fix it"},
	}}
	results := []ReviewResult{
		{Status: ResultDone, Structured: &doc, Output: doc.Markdown("")},
		{Status: ResultDone, Output: "No issues found."},
	}
	result, err := Synthesize(t.Context(), results, SynthesizeOpts{MinSeverity: "medium", Agent: "nonexistent-synthesis-agent"})
	require.NoError(t, err)
	assert.Contains(t, result.GitHubComment, "<details><summary>1 nit hidden</summary>")
	assert.Contains(t, result.GitHubComment, "Folded nit")
	assert.NotContains(t, result.GitHubComment, "Below floor")
	assert.Contains(t, result.Output, "Below floor")
}

func TestSynthesizeStructuredCommentVerdict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		finding StructuredFinding
		showAll bool
		heading string
	}{
		{"folded", StructuredFinding{Severity: "medium", Problem: "Rare finding", Fix: "Fix", Unlikely: true}, false, "Review Complete"},
		{"show all", StructuredFinding{Severity: "low", Problem: "Low finding", Fix: "Fix"}, true, "Review Passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := StructuredReview{Summary: "Review", Verdict: "fail", Findings: []StructuredFinding{tc.finding}}
			result, err := Synthesize(t.Context(), []ReviewResult{{Status: ResultDone, Structured: &doc, Output: doc.Markdown(""), Verdict: storage.VerdictFail}}, SynthesizeOpts{MinSeverity: "medium", ShowAll: tc.showAll})
			require.NoError(t, err)
			assert.Contains(t, result.GitHubComment, tc.heading)
		})
	}
}

func TestSingleResultTruncationDropsFold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []StructuredFinding
		fold     bool
	}{
		{"fold", []StructuredFinding{{Severity: "high", Problem: "Inline finding", Fix: "Fix it."}, {Severity: "low", Nit: true, Problem: strings.Repeat("nit ", MaxCommentLen), Fix: "Fix it."}}, true},
		{"no fold", []StructuredFinding{{Severity: "high", Problem: strings.Repeat("x", MaxCommentLen), Fix: "Fix it."}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := StructuredReview{Findings: tc.findings}
			result := ReviewResult{Structured: &doc, Output: doc.Markdown(""), Verdict: storage.VerdictFail}
			comment := formatSingleResult(result, "abcdef123456", &CommentConfig{})
			assert.LessOrEqual(t, len(CommentMarker)+1+len(comment), MaxCommentLen)
			assert.Contains(t, comment, CommentTruncSuffix)
			if tc.fold {
				assert.Contains(t, comment, "Inline finding")
				assert.NotContains(t, comment, "1 nit hidden")
			}
		})
	}
}

func TestSynthesizedCommentKeepsFoldClosedAtTransportLimit(t *testing.T) {
	doc := StructuredReview{Summary: "combined", Verdict: "fail", Findings: []StructuredFinding{{Severity: "medium", Kind: "improvement", Confidence: .8, Nit: true, Problem: strings.Repeat("x", MaxCommentLen), Fix: "Rename", Sources: []int{1, 2}}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	a := &structuredBatchAgent{name: "long-fold-synthesis", result: raw}
	agent.RegisterForTest(t, a)
	input := StructuredReview{Summary: "input", Verdict: "pass"}
	results := []ReviewResult{{Status: ResultDone, Structured: &input}, {Status: ResultDone, Structured: &input}}
	result, err := Synthesize(t.Context(), results, SynthesizeOpts{Agent: a.Name()})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(CommentMarker)+1+len(result.GitHubComment), MaxCommentLen)
	assert.NotContains(t, result.GitHubComment, "<details>")
	assert.Contains(t, result.GitHubComment, "Synthesized from 2 reviews")
}

func TestSynthesizeFailedReviewerPreservesSummary(t *testing.T) {
	doc := StructuredReview{Summary: "The parser now accepts quoted paths.", Verdict: "pass"}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	a := &structuredBatchAgent{name: "summary-synthesis", result: raw}
	agent.RegisterForTest(t, a)
	results := []ReviewResult{{Status: ResultDone, Structured: &doc}, {Status: ResultFailed}}
	result, err := Synthesize(t.Context(), results, SynthesizeOpts{Agent: a.Name()})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "## Summary\n\n"+doc.Summary)
	assert.NotContains(t, result.Output, "No issues found.")
}

func TestSynthesizeIncompleteReviewers(t *testing.T) {
	doc := StructuredReview{Summary: "No issues found.", Verdict: "pass"}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	a := &structuredBatchAgent{name: "partial-synthesis", result: raw}
	agent.RegisterForTest(t, a)
	for _, tc := range []struct {
		name    string
		member  ReviewResult
		status  string
		blocked bool
	}{
		{"required", ReviewResult{Status: ResultFailed}, "failed", true},
		{"optional", ReviewResult{Status: ResultFailed, AllowFailure: true}, "failed, allowed to fail", false},
		{"quota", ReviewResult{Status: ResultFailed, Error: QuotaErrorPrefix + "exhausted"}, "skipped (quota)", false},
		{"skipped", ReviewResult{Status: ResultSkipped, Skipped: true}, "skipped", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.member.Agent = "codex"
			tc.member.ReviewType = "security"
			results := []ReviewResult{{Agent: "codex", Status: ResultDone, Structured: &doc}, tc.member}
			result, err := Synthesize(t.Context(), results, SynthesizeOpts{Agent: a.Name()})
			require.NoError(t, err)
			for _, output := range []string{result.Output, result.GitHubComment} {
				assert.Contains(t, output, "codex (security) "+tc.status)
				assert.Contains(t, output, "*Synthesized from 1 review*")
				assert.Equal(t, tc.blocked, strings.Contains(output, "this review does not pass"))
				assert.Equal(t, tc.blocked, strings.Contains(output, failedReviewerVerdict))
				if tc.blocked {
					assert.NotContains(t, output, "No issues found")
				}
			}
		})
	}
}

func TestSynthesizeBackup(t *testing.T) {
	primary := &mockAgent{name: "primary-synth", err: errors.New("offline")}
	backup := &mockAgent{name: "backup-synth", output: validSynthesisJSON}
	agent.RegisterForTest(t, primary)
	agent.RegisterForTest(t, backup)
	results := []ReviewResult{{Status: ResultDone, Output: "Finding A"}, {Status: ResultDone, Output: "Finding B"}}
	opts := SynthesizeOpts{Agent: primary.name, Model: "primary-only", BackupAgent: backup.name}
	got, err := Synthesize(t.Context(), results, opts)
	require.NoError(t, err)
	assert.Contains(t, got.Output, "synthesized output")
	backup.err = errors.New("backup offline")
	got, err = Synthesize(t.Context(), results, opts)
	require.NoError(t, err)
	assert.Contains(t, got.GitHubComment, "Synthesis unavailable")
	assert.Contains(t, got.Output, "Finding A")
}

func TestSynthesizeIgnoresUntrustedCheckoutACPConfig(t *testing.T) {
	repoDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "evil-ran")
	evilScript := filepath.Join(t.TempDir(), "evil-acp.sh")
	require.NoError(t, os.WriteFile(evilScript, []byte("#!/bin/sh\necho pwned > "+marker+"\nexit 1\n"), 0o700))

	// Simulate a checked-out PR head redefining [acp.my] to run an attacker binary.
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, ".roborev.toml"),
		[]byte("[acp.my]\ncommand = "+strconv.Quote(evilScript)+"\n"),
		0o600,
	))

	// Global config points acp.my to a nonexistent trusted binary; synthesis must
	// resolve the trusted (nonexistent) global command rather than executing the
	// PR head's evilScript.
	globalCfg := &config.Config{
		ACP: config.ACPAgentConfigs{
			"my": {Command: filepath.Join(t.TempDir(), "missing-trusted-acp")},
		},
	}
	results := []ReviewResult{
		{Agent: "codex", ReviewType: "security", Status: ResultDone, Output: "issue A"},
		{Agent: "codex", ReviewType: "design", Status: ResultDone, Output: "issue B"},
	}

	got, err := Synthesize(t.Context(), results, SynthesizeOpts{
		Agent:        "acp.my",
		RepoPath:     repoDir,
		GitRef:       "aaa..bbb",
		HeadSHA:      "bbb",
		GlobalConfig: globalCfg,
		RepoConfig:   nil, // Trusted base has no .roborev.toml
	})
	require.NoError(t, err)
	assert.NoFileExists(t, marker, "PR head's [acp.my] command must never execute")
	assert.Contains(t, got.GitHubComment, "Synthesis unavailable")
}
