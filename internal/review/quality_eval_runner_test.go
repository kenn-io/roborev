//go:build qualityeval

package review

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestQualityPlanIncludesEveryCaseAndRepeat(t *testing.T) {
	rows, err := qualityPlan(3)
	require.NoError(t, err)
	require.Len(t, rows, 24)
	counts := map[string]int{}
	for _, row := range rows {
		counts[row.Case]++
	}
	assert.Equal(t, map[string]int{"invoice/vulnerable": 3, "invoice/fixed": 3, "invoice/safe": 3, "cursor/vulnerable": 3, "cursor/fixed": 3, "cursor/safe": 3, "synthesis/true_duplicate": 3, "synthesis/two_distinct": 3}, counts)
	_, err = qualityPlan(0)
	require.Error(t, err)
}

func TestQualityRunnerUsesRealReviewAndSynthesis(t *testing.T) {
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	require.Len(t, rows, 8)
	for _, index := range []int{3, 7} {
		row := rows[index]
		prepared, err := qualityPrepare(t.Context(), t.TempDir(), row)
		require.NoError(t, err)
		a := agent.NewTestAgent()
		a.Output = fmt.Sprintf(`{"schema_version":%d,"summary":"Boundary issue.","verdict":"fail","findings":[{"severity":"medium","kind":"defect","confidence":0.9,"problem":"The exclusive cursor includes equal values.","fix":"Return strictly greater values.","file":"cursor.go","start_line":7,"end_line":7,"sources":[1]}]}`, structuredreview.SchemaVersion)
		var stream bytes.Buffer
		doc, _, err := qualityInvoke(t.Context(), a, prepared, &stream)
		require.NoError(t, err)
		require.Len(t, doc.Findings, 1)
		assert.Equal(t, "The exclusive cursor includes equal values.", doc.Findings[0].Problem)
		assert.Equal(t, qualityHash([]byte(prepared.Prompt)), prepared.Row.PromptHash)
		// Invalid provider output is a failed invocation, never a clean review.
		a.Output = `"Not a review document."`
		_, _, err = qualityInvoke(t.Context(), a, prepared, &stream)
		require.Error(t, err)
	}
}

func TestQualityPrepareRepeatPromptsAreIdentical(t *testing.T) {
	rows, err := qualityPlan(2)
	require.NoError(t, err)
	require.Len(t, rows, 16)
	first, err := qualityPrepare(t.Context(), t.TempDir(), rows[0])
	require.NoError(t, err)
	second, err := qualityPrepare(t.Context(), t.TempDir(), rows[8])
	require.NoError(t, err)
	assert.Equal(t, first.Row.PromptHash, second.Row.PromptHash)
	assert.Equal(t, first.GitRef, second.GitRef)
}

func TestQualityAdjudicationBindsOutputAndActor(t *testing.T) {
	rows := []qualityObservation{{ID: "invoice-1", OutputHash: "current", Expected: []string{"invoice"}, Findings: make([]StructuredFinding, 1)}}
	input := qualityAdjudication{Actor: "independent-source-reviewer", Method: "external agent source review", Entries: map[string]qualityJudgedRow{"invoice-1": {OutputHash: "stale", Judgments: []qualityJudgment{{Finding: 1, Mechanisms: []string{"invoice"}, Reason: "Ownership omitted."}}}}}
	_, err := qualityApplyJudgments(rows, input)
	require.Error(t, err)
	current := input.Entries["invoice-1"]
	current.OutputHash = "current"
	input.Entries["invoice-1"] = current
	got, err := qualityApplyJudgments(rows, input)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Recall.Numerator)
	input.Actor = ""
	_, err = qualityApplyJudgments(rows, input)
	require.Error(t, err)
}

func TestQualityLiveChildEnvironmentUsesOnlyExplicitAuth(t *testing.T) {
	home := t.TempDir()
	env, err := qualityLiveEnv(home, []string{"PATH=/bin", "CODEX_HOME=private", "CLAUDE_CONFIG_DIR=private", "PI_CODING_AGENT_DIR=private", "UNRELATED_SECRET=secret", "ROBOREV_QUALITY_MODEL=zai/test", "ROBOREV_RUN_QUALITY_EVAL=1"})
	require.NoError(t, err)
	assert.NotContains(t, env, "UNRELATED_SECRET=secret")
	assert.NotContains(t, env, "CODEX_HOME=private")
	assert.NotContains(t, env, "CLAUDE_CONFIG_DIR=private")
	assert.NotContains(t, env, "PI_CODING_AGENT_DIR=private")
	assert.Contains(t, env, "HOME="+home)
	assert.Contains(t, env, "ROBOREV_RUN_QUALITY_EVAL=1")
	authFile := filepath.Join(t.TempDir(), "auth.json")
	require.NoError(t, os.WriteFile(authFile, []byte(`{"zai":{"type":"api_key","key":"synthetic-key"},"another-provider":{"key":"excluded"}}`), 0o600))
	require.NoError(t, qualityCopyAuth(authFile, home))
	content, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "auth.json"))
	require.NoError(t, err)
	var auth map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(content, &auth))
	assert.Len(t, auth, 1)
	assert.JSONEq(t, `{"type":"api_key","key":"synthetic-key"}`, string(auth["zai"]))
}

func TestQualityAdjudicationRequiresMethod(t *testing.T) {
	for _, method := range []string{"", " ", "\t\r\n", " \u2003 "} {
		_, err := qualityApplyJudgments(nil, qualityAdjudication{Actor: "independent-reviewer", Method: method})
		require.Error(t, err, "blank method must never imply human or external source review")
	}
	for _, method := range []string{"human source review", "external agent source review"} {
		_, err := qualityApplyJudgments(nil, qualityAdjudication{Actor: "independent-reviewer", Method: method})
		require.NoError(t, err)
	}
}

func TestQualityAuthRejectsMissingSelectedProvider(t *testing.T) {
	source := filepath.Join(t.TempDir(), "auth.json")
	require.NoError(t, os.WriteFile(source, []byte(`{"other":{"type":"api_key","key":"synthetic"}}`), 0o600))
	require.Error(t, qualityCopyAuth(source, t.TempDir()))
	require.Error(t, qualityCopyAuth("", t.TempDir()))
}

func TestQualityChildEnvironmentPreservesParentAndDropsDuplicateOverrides(t *testing.T) {
	inherited := []string{"CODEX_HOME=one", "CODEX_HOME=two", "CLAUDE_CONFIG_DIR=private", "PI_CODING_AGENT_DIR=private", "HOME=private", "XDG_CONFIG_HOME=private", "UNRELATED_PROVIDER_KEY=private", "ROBOREV_QUALITY_PI_AUTH=private"}
	before := slices.Clone(inherited)
	child, err := qualityLiveEnv(t.TempDir(), inherited)
	require.NoError(t, err)
	assert.Equal(t, before, inherited)
	for _, entry := range inherited {
		assert.NotContains(t, child, entry)
	}
}

type qualityBoundaryAgent struct {
	*agent.TestAgent
	CWD, Prompt string
}

func (a *qualityBoundaryAgent) Review(_ context.Context, cwd, _ string, prompt string, _ io.Writer) (string, error) {
	a.CWD = cwd
	a.Prompt = prompt
	return fmt.Sprintf(`{"schema_version":%d,"summary":"No findings.","verdict":"pass","findings":[]}`, structuredreview.SchemaVersion), nil
}

func TestQualityModelBoundaryDoesNotExposeConditionLabels(t *testing.T) {
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	prepared, err := qualityPrepareCases(t.Context(), t.TempDir(), rows, qualityFixture)
	require.NoError(t, err)
	for _, row := range rows {
		a := &qualityBoundaryAgent{TestAgent: agent.NewTestAgent()}
		_, _, err := qualityInvoke(t.Context(), a, prepared[row.Case], io.Discard)
		require.NoError(t, err)
		for _, label := range []string{"vulnerable", "fixed", "safe", "true_duplicate", "two_distinct"} {
			assert.NotContains(t, a.CWD, label, "agent system prompts may expose the entire working-directory path")
		}
		for _, label := range []string{row.Case, strings.ReplaceAll(row.Case, "/", "-")} {
			assert.NotContains(t, a.Prompt, label, "condition IDs belong only in external artifacts")
		}
	}
}

func TestQualityCasePreparationUsesFrozenCorpusBytes(t *testing.T) {
	root, head := qualityFrozenCorpusFixture(t)
	snapshot, err := qualityLoadFrozenCorpus(t.Context(), root, head)
	require.NoError(t, err)
	expected, err := snapshot.Fixture("cursor", "fixed")
	require.NoError(t, err)
	target := filepath.Join(root, "internal", "review", "testdata", "quality", "cursor", "fixed", "fixture.go")
	require.NoError(t, os.WriteFile(target, []byte(strings.ReplaceAll(string(expected), "> cursor", ">= cursor")), 0o600))
	t.Setenv("ROBOREV_QUALITY_HARNESS_DIR", root)
	row := qualityObservation{ID: "cursor-fixed-1", Case: "cursor/fixed", Variant: "fixed", Kind: "review", Targets: []string{"cursor"}}
	cases, err := qualityPrepareCases(t.Context(), t.TempDir(), []qualityObservation{row}, snapshot.Fixture)
	require.NoError(t, err)
	prepared := cases[row.Case]
	observed, err := os.ReadFile(filepath.Join(prepared.RepoPath, "cursor.go"))
	require.NoError(t, err)
	assert.Equal(t, expected, observed, "the model checkout must use the committed snapshot, not a later mutable read")
	a := &qualityBoundaryAgent{TestAgent: agent.NewTestAgent()}
	_, _, err = qualityInvoke(t.Context(), a, prepared, io.Discard)
	require.NoError(t, err)
	assert.Contains(t, a.Prompt, "+"+strings.ReplaceAll(strings.TrimSuffix(string(expected), "\n"), "\n", "\n+"), "the real review diff carries the same committed source")
}
