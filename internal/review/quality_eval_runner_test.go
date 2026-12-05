//go:build qualityeval

package review

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	for i := range rows {
		rows[i].State = "planned"
	}
	summary, err := qualitySummarize(rows, nil)
	require.NoError(t, err)
	assert.Len(t, summary.Cases, 24)
	assert.Equal(t, 6, summary.Recall.Denominator)
	assert.Equal(t, 6, summary.FixedFP.Denominator)
	assert.Equal(t, 6, summary.FixedFP.Unknown)
	assert.Equal(t, 6, summary.SafeFP.Denominator)
	assert.Equal(t, 6, summary.SafeFP.Unknown)
	assert.Equal(t, 9, summary.SynthesisLoss.Denominator)
	_, err = qualityPlan(0)
	require.Error(t, err)
}

func TestQualityPreparePromptIsIdenticalAcrossCheckouts(t *testing.T) {
	rows, err := qualityPlan(2)
	require.NoError(t, err)
	require.Len(t, rows, 16)
	first, err := qualityPrepare(t.Context(), t.TempDir(), rows[0])
	require.NoError(t, err)
	second, err := qualityPrepare(t.Context(), t.TempDir(), rows[0])
	require.NoError(t, err)
	assert.Equal(t, qualityHash([]byte(first.Prompt)), first.Row.PromptHash)
	assert.Equal(t, first.Prompt, second.Prompt)
	assert.Equal(t, first.Row.PromptHash, second.Row.PromptHash)
	assert.Equal(t, first.GitRef, second.GitRef)
	repeated, err := qualityPrepare(t.Context(), t.TempDir(), rows[8])
	require.NoError(t, err)
	assert.Equal(t, first.Row.PromptHash, repeated.Row.PromptHash)
	assert.Equal(t, first.GitRef, repeated.GitRef)
}

func TestQualityLiveChildEnvironmentUsesOnlyExplicitAuth(t *testing.T) {
	home := t.TempDir()
	dropped := []string{"CODEX_HOME=private", "CODEX_HOME=two", "CLAUDE_CONFIG_DIR=private", "PI_CODING_AGENT_DIR=private", "UNRELATED_SECRET=secret", "UNRELATED_PROVIDER_KEY=private", "GOFLAGS=-p=8", "GOWORK=private", "HOME=private", "XDG_CONFIG_HOME=private", "ROBOREV_QUALITY_PI_AUTH=private"}
	inherited := append([]string{"PATH=/bin", "GOMAXPROCS=8", "ROBOREV_QUALITY_MODEL=zai/test", "ROBOREV_RUN_QUALITY_EVAL=1"}, dropped...)
	env, err := qualityLiveEnv(home, inherited)
	require.NoError(t, err)
	for _, entry := range dropped {
		assert.NotContains(t, env, entry)
	}
	assert.Contains(t, env, "GOMAXPROCS=8")
	assert.Contains(t, env, "GOWORK=off")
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
	require.Error(t, qualityCopyAuth("", home))
	source := filepath.Join(t.TempDir(), "auth.json")
	require.NoError(t, os.WriteFile(source, []byte(`{"other":{"type":"api_key","key":"synthetic"}}`), 0o600))
	require.Error(t, qualityCopyAuth(source, home))
}

func TestQualityLiveChildSeesOnlySelectedAuthThroughIsolatedMain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a synthetic Unix executable")
	}
	if _, err := exec.LookPath("/usr/bin/python3"); err != nil {
		t.Skip("requires /usr/bin/python3")
	}
	root := t.TempDir()
	home, decoy := filepath.Join(root, "home"), filepath.Join(root, "decoy")
	require.NoError(t, os.MkdirAll(filepath.Join(decoy, ".pi", "agent"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(decoy, ".pi", "agent", "auth.json"), []byte(`{"decoy":{}}`), 0o600))
	auth := filepath.Join(root, "auth.json")
	require.NoError(t, os.WriteFile(auth, []byte(`{"zai":{"type":"api_key","key":"synthetic"},"other-provider":{"key":"synthetic"}}`), 0o600))
	env, err := qualityLiveEnv(home, append(os.Environ(), "HOME="+decoy, "PI_CODING_AGENT_DIR="+filepath.Join(decoy, ".pi", "agent")))
	require.NoError(t, err)
	require.NoError(t, qualityCopyAuth(auth, home))
	shim, log := filepath.Join(root, "pi"), filepath.Join(root, "observed")
	script := `#!/bin/sh
dir=${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}
/usr/bin/python3 -c 'import json,os,sys; p=sys.argv[1]; print(p); print(",".join(sorted(json.load(open(p+"/auth.json")))) if os.path.exists(p+"/auth.json") else "missing")' "$dir" > "$ROBOREV_QUALITY_AUTH_LOG"
`
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o700))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestQualityAuthProbe$")
	cmd.Env = append(env, "ROBOREV_QUALITY_AUTH_PROBE="+shim, "ROBOREV_QUALITY_AUTH_LOG="+log)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	observed, err := os.ReadFile(log)
	require.NoError(t, err, "synthetic Pi executable was not reached: %s", output)
	assert.Equal(t, filepath.Join(home, ".pi", "agent")+"\nzai\n", string(observed))
}

func TestQualityAuthProbe(t *testing.T) {
	shim := os.Getenv("ROBOREV_QUALITY_AUTH_PROBE")
	if shim == "" {
		t.Skip("synthetic child probe only")
	}
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	p, err := qualityPrepare(t.Context(), t.TempDir(), rows[0])
	require.NoError(t, err)
	pi := agent.NewPiAgent(shim)
	pi.LaunchArgs = []string{"--no-session", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files"}
	_, _, _ = qualityInvoke(t.Context(), pi, p, io.Discard)
}

type qualityBoundaryAgent struct {
	*agent.TestAgent
	CWD, Prompt string
	Output      string
}

func (a *qualityBoundaryAgent) Review(_ context.Context, cwd, _ string, prompt string, _ io.Writer) (string, error) {
	a.CWD = cwd
	a.Prompt = prompt
	if a.Output != "" {
		return a.Output, nil
	}
	return fmt.Sprintf(`{"schema_version":%d,"summary":"No findings.","verdict":"pass","findings":[]}`, structuredreview.SchemaVersion), nil
}

func TestQualityModelBoundaryDoesNotExposeConditionLabels(t *testing.T) {
	rows, err := qualityPlan(1)
	require.NoError(t, err)
	prepared, err := qualityPrepareCases(t.Context(), t.TempDir(), rows)
	require.NoError(t, err)
	for _, mechanism := range []struct {
		name string
		line int
	}{{"invoice", 10}, {"cursor", 7}} {
		seed := qualitySeedFinding(mechanism.name)
		assert.Equal(t, mechanism.line, seed.StartLine)
		assert.Equal(t, mechanism.line, seed.EndLine)
	}
	for _, row := range rows {
		a := &qualityBoundaryAgent{TestAgent: agent.NewTestAgent()}
		_, _, err := qualityInvoke(t.Context(), a, prepared[row.Case], io.Discard)
		require.NoError(t, err)
		assert.Equal(t, prepared[row.Case].RepoPath, a.CWD)
		assert.NotEmpty(t, a.Prompt)
		if row.Case == "synthesis/true_duplicate" {
			assert.FileExists(t, filepath.Join(a.CWD, "invoice.go"))
			assert.NoFileExists(t, filepath.Join(a.CWD, "cursor.go"))
		}
		if row.Case == "synthesis/two_distinct" {
			assert.FileExists(t, filepath.Join(a.CWD, "invoice.go"))
			assert.FileExists(t, filepath.Join(a.CWD, "cursor.go"))
		}
		if row.Kind != "synthesis" {
			assert.Equal(t, prepared[row.Case].Prompt, a.Prompt)
		}
		for _, label := range []string{"vulnerable", "fixed", "safe", "true_duplicate", "two_distinct"} {
			assert.NotContains(t, a.CWD, label, "agent system prompts may expose the entire working-directory path")
		}
		for _, label := range []string{row.Case, strings.ReplaceAll(row.Case, "/", "-")} {
			assert.NotContains(t, a.Prompt, label, "condition IDs belong only in external artifacts")
		}
		if row.Case == "cursor/vulnerable" || row.Case == "synthesis/two_distinct" {
			a.Output = fmt.Sprintf(`{"schema_version":%d,"summary":"Boundary issue.","verdict":"fail","findings":[{"severity":"medium","kind":"defect","confidence":0.9,"problem":"The exclusive cursor includes equal values.","fix":"Return strictly greater values.","file":"cursor.go","start_line":7,"end_line":7,"sources":[1]}]}`, structuredreview.SchemaVersion)
			doc, _, err := qualityInvoke(t.Context(), a, prepared[row.Case], io.Discard)
			require.NoError(t, err)
			require.Len(t, doc.Findings, 1)
			assert.Equal(t, "The exclusive cursor includes equal values.", doc.Findings[0].Problem)
			a.Output = `"Not a review document."`
			_, _, err = qualityInvoke(t.Context(), a, prepared[row.Case], io.Discard)
			require.Error(t, err)
		}
	}
}
