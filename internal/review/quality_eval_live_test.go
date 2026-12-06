//go:build qualityeval

package review

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/tokens"
)

func qualityWriteJSON(name string, value any) error {
	data, err := json.Marshal(value, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(name, append(data, '\n'))
}

// The tag AND explicit opt-in are required. Ordinary tests never find auth or
// start an agent. The parent launches a consuming child with a fresh HOME;
// inherited account overrides and unrelated credentials do not reach adapters.
func TestReviewQualityEvaluation(t *testing.T) {
	if os.Getenv("ROBOREV_RUN_QUALITY_EVAL") != "1" {
		t.Skip("opt-in live evaluation; see docs/development.md")
	}
	if os.Getenv("ROBOREV_QUALITY_CHILD") != "1" {
		require.True(t, filepath.IsAbs(os.Getenv("ROBOREV_QUALITY_OUT")), "explicit absolute artifact destination required")
		require.NoDirExists(t, os.Getenv("ROBOREV_QUALITY_OUT"), "use a new artifact directory")
		home := t.TempDir()
		if os.Getenv("ROBOREV_QUALITY_PLAN_ONLY") != "1" {
			auth := os.Getenv("ROBOREV_QUALITY_PI_AUTH")
			require.NotEmpty(t, auth, "explicit zai authentication file required")
			require.NoError(t, qualityCopyAuth(auth, home))
		}
		env, err := qualityLiveEnv(home, os.Environ())
		require.NoError(t, err)
		for _, key := range []string{"GOCACHE", "GOMODCACHE"} {
			value, err := qualityCommand(t.Context(), ".", "go", "env", key)
			require.NoError(t, err)
			env = append(env, key+"="+value)
		}
		productDir := os.Getenv("ROBOREV_QUALITY_PRODUCT_DIR")
		harnessDir := os.Getenv("ROBOREV_QUALITY_HARNESS_DIR")
		require.True(t, filepath.IsAbs(productDir), "explicit absolute product checkout directory required")
		require.True(t, filepath.IsAbs(harnessDir), "explicit absolute harness checkout directory required")
		productHead := os.Getenv("ROBOREV_QUALITY_PRODUCT_HEAD")
		harnessHead := os.Getenv("ROBOREV_QUALITY_HARNESS_HEAD")
		// Keep the exported source tree and test binary outside the child's HOME
		// so rubric.json and labelled fixture directories do not sit in ~/src.
		buildDir := t.TempDir()
		export := filepath.Join(buildDir, "src")
		require.NoError(t, qualityExportCommitted(t.Context(), productDir, productHead, harnessDir, harnessHead, export))
		binary := filepath.Join(buildDir, "quality-evaluation.test")
		require.NoError(t, qualityBuildEvaluationBinary(t.Context(), export, productHead, harnessHead, binary))
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestReviewQualityEvaluation$", "-test.v", "-test.timeout=0")
		cmd.Dir = filepath.Join(export, "internal", "review")
		cmd.Env = append(env, "ROBOREV_QUALITY_CHILD=1")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		require.NoError(t, cmd.Run())
		resultPath := filepath.Join(os.Getenv("ROBOREV_QUALITY_OUT"), "run.json")
		require.FileExists(t, resultPath, "isolated child must execute the plan, not silently skip")
		run, err := qualityLoadRun(resultPath)
		require.NoError(t, err)
		require.Equal(t, os.Getenv("ROBOREV_QUALITY_PRODUCT_HEAD"), run.Manifest.ProductHead)
		require.Equal(t, os.Getenv("ROBOREV_QUALITY_HARNESS_HEAD"), run.Manifest.HarnessHead)
		require.NotEmpty(t, run.Manifest.HarnessHash)
		require.Equal(t, os.Getenv("ROBOREV_QUALITY_PLAN_ONLY") == "1", run.Manifest.PlanOnly)
		return
	}
	qualityRunLive(t)
}

func qualityRunLive(t *testing.T) {
	ctx := t.Context()
	productRoot := "."
	productHead, harnessHead := qualityBuiltProductHead, qualityBuiltHarnessHead
	require.NotEmpty(t, productHead, "child must be compiled with a product head")
	require.NotEmpty(t, harnessHead, "child must be compiled with a harness head")
	var err error
	repeats := 3
	if text := os.Getenv("ROBOREV_QUALITY_REPEATS"); text != "" {
		repeats, err = strconv.Atoi(text)
		require.NoError(t, err)
	}
	rows, err := qualityPlan(repeats)
	require.NoError(t, err)
	model := os.Getenv("ROBOREV_QUALITY_MODEL")
	if model == "" {
		model = "zai/glm-5.3-flash"
	}
	require.True(t, strings.HasPrefix(model, "zai/"), "initial auth-isolated harness supports the explicitly selected zai provider")
	reasoning := os.Getenv("ROBOREV_QUALITY_REASONING")
	if reasoning == "" {
		reasoning = "max"
	}
	require.Contains(t, agent.ReasoningLevels(), reasoning)
	outdir := os.Getenv("ROBOREV_QUALITY_OUT")
	require.NoError(t, os.MkdirAll(filepath.Dir(outdir), 0o700))
	require.NoError(t, os.Mkdir(outdir, 0o700), "use a new run directory; never overwrite prior observations")
	manifest := qualityManifest{Version: qualityManifestVersion, ProductHead: productHead, HarnessHead: harnessHead, Agent: "pi", Model: model, Reasoning: reasoning, Repeats: repeats, PlannedInvocations: len(rows), PlanOnly: os.Getenv("ROBOREV_QUALITY_PLAN_ONLY") == "1", HarnessRetries: 0, Limitations: []string{
		"Two synthetic mechanisms, not evidence of universal review precision.",
		"Pi read-only tools are not filesystem-sandboxed; harness and output files, including case labels, remain readable.",
		"Semantic matching is externally adjudicated under frozen rubric with actor/method attribution; no automatic LLM judge.",
		"Unmatched or ambiguous findings remain unjudged. Operational failures retain planned denominators and widen bounds.",
		"Wilson intervals describe variability conditional on this fixture set, not arbitrary codebases; repeats may be correlated.",
		"Provider model aliases may change remotely. Usage/cost is unavailable when the provider stream omits it. Live runs require direct network and default trust; proxy, CA override, and locale variables are not forwarded.",
		"No harness retries; adapters/provider SDKs may have their own retries, retained in raw streams when emitted.",
	}}
	rubric, err := os.ReadFile(filepath.Join(qualityDataRoot(), "rubric.json"))
	require.NoError(t, err)
	require.NoError(t, qualityValidateRubric(rubric))
	manifest.GoVersion = runtime.Version()
	manifest.BuildSettings = map[string]string{}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			manifest.BuildSettings[setting.Key] = setting.Value
		}
	}
	manifest.SourceHashes = map[string]string{}
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		require.NoError(t, err)
		manifest.SourceHashes[name] = qualityHash(data)
	}
	files, err := filepath.Glob("quality_eval*_test.go")
	require.NoError(t, err)
	var harnessBytes []byte
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		harnessBytes = append(harnessBytes, []byte(filepath.Base(file)+"\x00")...)
		harnessBytes = append(harnessBytes, data...)
	}
	manifest.HarnessHash = qualityHash(harnessBytes)
	manifest.RubricHash = qualityHash(rubric)
	manifest.FixtureHashes = map[string]string{}
	for _, mechanism := range qualityMechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe"} {
			data, err := qualityFixture(mechanism, variant)
			require.NoError(t, err)
			manifest.FixtureHashes[mechanism+"/"+variant] = qualityHash(data)
		}
	}
	var selected agent.Agent
	if !manifest.PlanOnly {
		command, err := exec.LookPath("pi")
		require.NoError(t, err)
		version, err := qualityCommand(ctx, productRoot, command, "--version")
		require.NoError(t, err)
		manifest.AgentVersion = version
		extension := os.Getenv("ROBOREV_QUALITY_PI_EXTENSION")
		require.True(t, filepath.IsAbs(extension), "explicit installed schema extension entrypoint required")
		data, err := os.ReadFile(extension)
		require.NoError(t, err)
		manifest.ExtensionHash = qualityHash(data)
		pi := agent.NewPiAgent(command)
		pi.JSONSchemaExtension = extension
		pi.LaunchArgs = []string{"--no-session", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files"}
		selected = pi.WithModel(model).WithReasoning(agent.ParseReasoningLevel(reasoning)).WithAgentic(false)
	}
	work := t.TempDir()
	prepared, err := qualityPrepareCases(ctx, work, rows)
	require.NoError(t, err)
	for i := range rows {
		p := prepared[rows[i].Case]
		rows[i].PromptHash = p.Row.PromptHash
		rows[i].FixtureHash = p.Row.FixtureHash
		rows[i].State = "planned"
		require.NoError(t, os.WriteFile(filepath.Join(outdir, rows[i].ID+".prompt.md"), []byte(p.Prompt), 0o600))
	}
	run := qualityRun{Manifest: manifest, Rows: rows, Usage: map[string]*tokens.Usage{}, Seconds: map[string]float64{}}
	save := func() {
		summary, err := qualitySummarize(run.Rows, nil)
		require.NoError(t, err)
		run.Summary = summary
		require.NoError(t, qualityWriteJSON(filepath.Join(outdir, "run.json"), run))
	}
	save()
	t.Logf("frozen plan: product=%s harness=%s agent=pi model=%s reasoning=%s repeats=%d invocations=%d plan_only=%v", productHead, harnessHead, model, reasoning, repeats, len(rows), manifest.PlanOnly)
	if manifest.PlanOnly {
		return
	}
	// Every expected row is persisted BEFORE any model call. A partial or failed
	// run remains inspectable with planned/completed/failed/pending counts.
	for i := range run.Rows {
		row := &run.Rows[i]
		p := prepared[row.Case]
		p.Row = *row
		rawPath := filepath.Join(outdir, row.ID+".jsonl")
		raw, err := os.OpenFile(rawPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		capture := agent.NewSessionCaptureWriter(raw, nil, nil)
		start := time.Now()
		doc, synthesisRaw, invokeErr := qualityInvoke(ctx, selected, p, capture)
		if row.Kind == "synthesis" {
			require.NoError(t, os.WriteFile(filepath.Join(outdir, row.ID+".synthesis.txt"), []byte(synthesisRaw), 0o600))
		}
		run.Seconds[row.ID] = time.Since(start).Seconds()
		capture.Flush()
		require.NoError(t, raw.Close())
		row.State = "completed"
		if invokeErr != nil {
			row.State = "failed"
			row.Error = invokeErr.Error()
		} else {
			row.Findings = doc.Findings
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			row.OutputHash = qualityHash(data)
			require.NoError(t, os.WriteFile(filepath.Join(outdir, row.ID+".document.json"), data, 0o600))
		}
		stream, err := os.Open(rawPath)
		require.NoError(t, err)
		usage, usageErr := tokens.ParseSchemaUsage("pi", stream)
		require.NoError(t, stream.Close())
		if usageErr != nil {
			t.Logf("%s: usage unavailable: %v", row.ID, usageErr)
		}
		run.Usage[row.ID] = usage
		save()
		t.Logf("%s: %s (%d findings)", row.ID, row.State, len(row.Findings))
	}
	require.Zero(t, run.Summary.Failed, "operational failures preserved in run.json; do not treat these as model quality successes")
}

// Rescore saved output with attributed, hash-bound external judgments. This
// entrypoint is entirely offline and never starts the evaluation or an agent.
func TestReviewQualityAdjudication(t *testing.T) {
	resultPath := os.Getenv("ROBOREV_QUALITY_RESULTS")
	if resultPath == "" {
		t.Skip("set saved run.json and judgment paths for offline adjudication")
	}
	run, err := qualityLoadRun(resultPath)
	require.NoError(t, err)
	judgmentPath := os.Getenv("ROBOREV_QUALITY_JUDGMENTS")
	require.NotEmpty(t, judgmentPath)
	data, err := os.ReadFile(judgmentPath)
	require.NoError(t, err)
	var judgments qualityAdjudication
	require.NoError(t, json.Unmarshal(data, &judgments, json.RejectUnknownMembers(true)))
	summary, err := qualityApplyJudgments(run.Rows, judgments)
	require.NoError(t, err)
	result, err := json.Marshal(struct {
		RunHash      string
		Adjudication qualityAdjudication
		Summary      qualitySummary
	}{run.Hash, judgments, summary}, jsontext.WithIndent("  "), json.Deterministic(true))
	require.NoError(t, err)
	_, err = qualitySaveAdjudication(filepath.Dir(resultPath), data, append(result, '\n'))
	require.NoError(t, err)

	t.Logf("%s", result)
}

func TestQualityAdjudicationRerunReusesSavedResult(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "run.json")
	judgmentPath := filepath.Join(dir, "judgments.json")
	require.NoError(t, qualityWriteJSON(runPath, qualityPlannedTestRun(t)))
	require.NoError(t, os.WriteFile(judgmentPath, []byte(`{"Actor":"synthetic-test","Method":"synthetic saved fixture; no provider calls","Entries":{}}`), 0o600))
	t.Setenv("ROBOREV_QUALITY_RESULTS", runPath)
	t.Setenv("ROBOREV_QUALITY_JUDGMENTS", judgmentPath)
	for range 20 {
		TestReviewQualityAdjudication(t)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "adjudicated-v*.json"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
}
