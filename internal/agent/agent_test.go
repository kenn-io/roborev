package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	// TestACPAgentReviewPrompt re-runs this binary as a fake ACP server, and
	// the ACP client kills it when the review ends. Serve before creating any
	// temp dirs, since a killed process never reaches their cleanup.
	if os.Getenv("ROBOREV_TEST_ACP_PROMPT") != "" {
		acpPromptTestServer()
		os.Exit(0)
	}

	// Identity tests check classification and arguments, not process startup
	// speed on loaded CI runners. Timeout tests set their own short deadline.
	identityProbeTimeout = 30 * time.Second

	dir, err := os.MkdirTemp("", "roborev-agy-settings-*")
	if err == nil {
		antigravitySettingsPathForTest = func() string {
			return filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json")
		}
	}
	code := testenv.RunIsolatedMain(m)
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

func TestAgentRegistry(t *testing.T) {
	// Check that all agents are registered
	agents := expectedAgents
	for _, name := range agents {
		a, err := Get(name)
		require.NoError(t, err, "Failed to get %s agent", name)
		assert.Equal(t, name, a.Name())
	}

	// Check unknown agent
	_, err := Get("unknown-agent")
	require.Error(t, err)
}

func TestCanonicalNameAliases(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "claude", want: "claude-code"},
		{input: "agent", want: "cursor"},
		{input: "cursor", want: "cursor"},
		{input: "grok-build", want: "grok"},
		{input: "grok", want: "grok"},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, CanonicalName(tt.input), "CanonicalName(%q)", tt.input)
	}
}

func TestGetSupportsAgentAlias(t *testing.T) {
	a, err := Get("agent")
	require.NoError(t, err)
	assert.Equal(t, "cursor", a.Name())
}

func TestAvailableAgents(t *testing.T) {
	agents := Available()
	assert.GreaterOrEqual(t, len(agents), len(expectedAgents), "agents=%v", agents)

	for _, name := range expectedAgents {
		assert.Contains(t, agents, name)
	}
}

func TestSyncWriter(t *testing.T) {
	t.Run("nil input returns nil", func(t *testing.T) {
		sw := newSyncWriter(nil)
		assert.Nil(t, sw)
	})

	t.Run("wraps writer correctly", func(t *testing.T) {
		var buf bytes.Buffer
		sw := newSyncWriter(&buf)
		require.NotNil(t, sw)

		n, err := sw.Write([]byte("hello"))
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, "hello", buf.String())
	})

	t.Run("concurrent writes are safe", func(t *testing.T) {
		var buf bytes.Buffer
		sw := newSyncWriter(&buf)

		var wg sync.WaitGroup
		for i := range 100 {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				sw.Write([]byte("x"))
			}(i)
		}
		wg.Wait()

		assert.Equal(t, 100, buf.Len())
	})
}

func TestTestAgentStreaming(t *testing.T) {
	setup := func() *TestAgent {
		a := NewTestAgent()
		a.Delay = 1 * time.Millisecond
		a.Output = "test output"
		return a
	}

	t.Run("streams output to writer", func(t *testing.T) {
		agent := setup()

		var buf bytes.Buffer
		result, err := agent.Review(t.Context(), "/tmp", "abc1234567", "prompt", &buf)
		require.NoError(t, err)
		// The streamed output is the returned body prefixed by a synthetic
		// session JSONL line (consumed by SessionCaptureWriter). Verify the
		// body is present in the stream rather than asserting exact equality.
		assert.Contains(t, buf.String(), result, "streamed output should contain the returned body")
	})

	t.Run("nil output writer works", func(t *testing.T) {
		agent := setup()

		result, err := agent.Review(t.Context(), "/tmp", "abc1234567", "prompt", nil)
		require.NoError(t, err)
		assert.NotEmpty(t, result)
	})

	t.Run("returns write error", func(t *testing.T) {
		agent := setup()

		errWriter := &FailingWriter{Err: errors.New("write failed")}
		_, err := agent.Review(t.Context(), "/tmp", "abc1234567", "prompt", errWriter)
		require.Error(t, err)
		assert.ErrorIs(t, err, errWriter.Err)
	})
}

func TestParseReasoningLevel(t *testing.T) {
	tests := []struct {
		input string
		want  ReasoningLevel
	}{
		{"maximum", ReasoningMaximum},
		{"max", ReasoningMax},
		{"xhigh", ReasoningXHigh},
		{"thorough", ReasoningThorough},
		{"high", ReasoningHigh},
		{"fast", ReasoningFast},
		{"low", ReasoningLow},
		{"medium", ReasoningMedium},
		{"standard", ReasoningStandard},
		{"", ReasoningStandard},
		{"unknown", ReasoningStandard},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, ParseReasoningLevel(tt.input), "ParseReasoningLevel(%q)", tt.input)
	}
}

func TestCodexReasoningEffortMapping(t *testing.T) {
	tests := []struct {
		name  string
		model string
		level ReasoningLevel
		want  string
	}{
		{"maximum without explicit model", "", ReasoningMaximum, "xhigh"},
		{"maximum with older model", "gpt-5.5", ReasoningMaximum, "xhigh"},
		{"maximum with unknown model", "custom-model", ReasoningMaximum, "xhigh"},
		{"maximum with unknown GPT-5.6 variant", "gpt-5.6-preview", ReasoningMaximum, "xhigh"},
		{"maximum with GPT-5.6 sol", "gpt-5.6-sol", ReasoningMaximum, "max"},
		{"maximum with GPT-5.6 terra", "gpt-5.6-terra", ReasoningMaximum, "max"},
		{"maximum with GPT-5.6 luna", "gpt-5.6-luna", ReasoningMaximum, "max"},
		{"explicit xhigh with GPT-5.6", "gpt-5.6-luna", ReasoningXHigh, "xhigh"},
		{"thorough", "", ReasoningThorough, "high"},
		{"fast", "", ReasoningFast, "low"},
		{"standard", "", ReasoningStandard, ""},
		{"exact low", "", ReasoningLow, "low"},
		{"exact medium", "", ReasoningMedium, "medium"},
		{"exact high", "", ReasoningHigh, "high"},
		{"exact xhigh", "", ReasoningXHigh, "xhigh"},
		{"exact max", "", ReasoningMax, "max"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewCodexAgent("").WithModel(tt.model).WithReasoning(tt.level)
			codex, ok := a.(*CodexAgent)
			require.True(t, ok, "expected CodexAgent, got %T", a)
			assert.Equal(t, tt.want, codex.codexReasoningEffort())
		})
	}
}

func TestCodexBuildArgsGPT56MaximumReasoning(t *testing.T) {
	tests := []struct {
		name  string
		agent Agent
	}{
		{
			name: "model then reasoning",
			agent: NewCodexAgent("").
				WithModel("gpt-5.6-luna").
				WithReasoning(ReasoningMaximum),
		},
		{
			name: "reasoning then model",
			agent: NewCodexAgent("").
				WithReasoning(ReasoningMaximum).
				WithModel("gpt-5.6-luna"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Contains(t, tt.agent.CommandLine(), "-m gpt-5.6-luna")
			assert.Contains(t, tt.agent.CommandLine(), `-c model_reasoning_effort="max"`)
		})
	}
}

func TestReasoningEffortMapping(t *testing.T) {
	tests := []struct {
		level ReasoningLevel
		want  string
	}{
		{ReasoningMaximum, "max"},
		{ReasoningThorough, "high"},
		{ReasoningMedium, "medium"},
		{ReasoningFast, "low"},
		{ReasoningStandard, ""},
		{ReasoningLow, "low"},
		{ReasoningHigh, "high"},
		{ReasoningXHigh, "xhigh"},
		{ReasoningMax, "max"},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, reasoningEffort(tt.level), "reasoningEffort(%q)", tt.level)
	}
}

func TestOtherReasoningEffortMappings(t *testing.T) {
	type effortCase struct {
		level ReasoningLevel
		want  string
	}
	tests := []struct {
		name      string
		mapEffort func(ReasoningLevel) string
		levels    []effortCase
	}{
		{
			name: "droid",
			mapEffort: func(level ReasoningLevel) string {
				return droidReasoningEffort(NewDroidAgent("").WithReasoning(level).(*cliAgent).Reasoning)
			},
			levels: []effortCase{
				{ReasoningMaximum, "high"},
				{ReasoningThorough, "high"},
				{ReasoningFast, "low"},
				{ReasoningStandard, ""},
				{ReasoningLow, "low"},
				{ReasoningMedium, "medium"},
				{ReasoningHigh, "high"},
				{ReasoningXHigh, ""},
				{ReasoningMax, ""},
			},
		},
		{
			name: "kilo",
			mapEffort: func(level ReasoningLevel) string {
				return kiloVariant(NewKiloAgent("").WithReasoning(level).(*sessionCLIAgent).Reasoning)
			},
			levels: []effortCase{
				{ReasoningMaximum, "high"},
				{ReasoningThorough, "high"},
				{ReasoningFast, "minimal"},
				{ReasoningStandard, ""},
				{ReasoningLow, "low"},
				{ReasoningMedium, "medium"},
				{ReasoningHigh, "high"},
				{ReasoningXHigh, "xhigh"},
				{ReasoningMax, "max"},
			},
		},
		{
			name: "pi",
			mapEffort: func(level ReasoningLevel) string {
				return NewPiAgent("").WithReasoning(level).(*PiAgent).thinkingLevel()
			},
			levels: []effortCase{
				{ReasoningMaximum, "high"},
				{ReasoningThorough, "high"},
				{ReasoningFast, "low"},
				{ReasoningStandard, "medium"},
				{ReasoningLow, "low"},
				{ReasoningMedium, "medium"},
				{ReasoningHigh, "high"},
				{ReasoningXHigh, "xhigh"},
				{ReasoningMax, "max"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, level := range tt.levels {
				assert.Equal(t, level.want, tt.mapEffort(level.level), "effort for %q", level.level)
			}
		})
	}
}

type agentTestDef struct {
	name                  string
	factory               func(string) Agent
	modelFlag             string
	defaultModel          string
	testModel             string
	supportsSmartReview   bool
	supportsPlainFlagEcho bool
}

var agentFixtures = []agentTestDef{
	{"codex", func(s string) Agent { return NewCodexAgent(s) }, "-m", "", "o3", true, false},
	{"claude", func(s string) Agent { return NewClaudeAgent(s) }, "--model", "", "opus", true, false},
	{"gemini", func(s string) Agent { return NewGeminiAgent(s) }, "-m", "gemini-3.1-pro-preview", "gemini-1.5-pro", true, false},
	{"copilot", func(s string) Agent { return NewCopilotAgent(s) }, "--model", "", "gpt-4o", false, true},
	{"opencode", func(s string) Agent { return NewOpenCodeAgent(s) }, "--model", "", "anthropic/claude-sonnet-4", false, false},
	{"cursor", func(s string) Agent { return NewCursorAgent(s) }, "--model", "auto", "claude-sonnet-4", false, false},
	{"kilo", func(s string) Agent { return NewKiloAgent(s) }, "--model", "", "anthropic/claude-sonnet-4-20250514", false, false},
	{"grok", func(s string) Agent { return NewGrokAgent(s) }, "-m", "", "grok-4.5", false, false},
	{"muse", func(s string) Agent { return NewMuseAgent(s) }, "--model", "", "muse-spark-1.3", false, false},
	{"omp", func(s string) Agent { return NewOmpAgent(s) }, "--model", "", "anthropic/claude-sonnet-4-5", false, false},
}

func TestCommandLineForPlanningIgnoresGlobalUnsafeMode(t *testing.T) {
	withUnsafeAgents(t, true)
	tests := []struct {
		name     string
		agent    Agent
		unsafe   string
		readOnly string
	}{
		{"claude", NewClaudeAgent("claude"), claudeDangerousFlag, "--permission-mode plan"},
		{"codex", NewCodexAgent("codex"), codexDangerousFlag, "--sandbox read-only"},
		{"copilot", NewCopilotAgent("copilot"), "", "--available-tools=view,glob,grep,skill"},
		{"cursor", NewCursorAgent("cursor"), "--force", "--mode plan"},
		{"droid", NewDroidAgent("droid"), "--auto", "droid exec --tag roborev"},
		{"gemini", NewGeminiAgent("gemini"), "--approval-mode yolo", "--approval-mode plan"},
		{"grok", NewGrokAgent("grok"), "--always-approve", "--sandbox read-only"},
		{"muse", NewMuseAgent("muse"), "--yolo", `-c run.toolset=["read_file","search"] -c hooks={}`},
		{"omp", NewOmpAgent("omp"), "--approval-mode yolo", "--tools " + ompReadOnlyTools + " --no-tools --approval-mode always-ask"},
		{"kilo", NewKiloAgent("kilo"), "--auto", "--agent plan"},
		{"kiro", NewKiroAgent("kiro"), "--trust-all-tools", "--no-interactive"},
		{"opencode", NewOpenCodeAgent("opencode"), "--write", "--agent plan"},
		{"pi", NewPiAgent("pi"), "--write", "--tools " + piReadOnlyTools},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commandLine := CommandLineForPlanning(tt.agent)
			if tt.unsafe != "" {
				assert.NotContains(t, commandLine, tt.unsafe)
			}
			assert.Contains(t, commandLine, tt.readOnly)
		})
	}
}

func TestCommandLineForPlanningClearsSession(t *testing.T) {
	agentWithSession := NewCodexAgent("codex").WithSessionID("previous-session")
	commandLine := CommandLineForPlanning(agentWithSession)
	assert.NotContains(t, commandLine, "resume")
	assert.NotContains(t, commandLine, "previous-session")
}

func assertArgsNotContain(t *testing.T, cmdLine, flag string) {
	t.Helper()
	for token := range strings.FieldsSeq(cmdLine) {
		assert.True(t, token != flag && !strings.HasPrefix(token, flag+"="), "command line %q unexpectedly contained flag %q", cmdLine, flag)
	}
}

func TestAgentWithModelPersistence(t *testing.T) {
	for _, tt := range agentFixtures {
		t.Run(tt.name+"/WithModel sets model", func(t *testing.T) {
			a := tt.factory("").WithModel(tt.testModel)
			cmdLine := a.CommandLine()
			assertArgsContain(t, cmdLine, tt.modelFlag, tt.testModel)
		})

		t.Run(tt.name+"/model persists through WithReasoning", func(t *testing.T) {
			a := tt.factory("").WithModel(tt.testModel).WithReasoning(ReasoningThorough)
			cmdLine := a.CommandLine()
			assertArgsContain(t, cmdLine, tt.modelFlag, tt.testModel)
		})

		t.Run(tt.name+"/model persists through WithAgentic", func(t *testing.T) {
			a := tt.factory("").WithModel(tt.testModel).WithAgentic(true)
			cmdLine := a.CommandLine()
			assertArgsContain(t, cmdLine, tt.modelFlag, tt.testModel)
		})

		t.Run(tt.name+"/model persists through chained calls", func(t *testing.T) {
			a := tt.factory("").WithModel(tt.testModel).WithReasoning(ReasoningFast).WithAgentic(true)
			cmdLine := a.CommandLine()
			assertArgsContain(t, cmdLine, tt.modelFlag, tt.testModel)
		})
	}
}

func TestWithModelEmptyPreservesDefault(t *testing.T) {
	for _, tt := range agentFixtures {
		t.Run(tt.name, func(t *testing.T) {
			a := tt.factory("")
			b := a.WithModel("")
			cmdLine := b.CommandLine()

			if tt.defaultModel == "" {
				assertArgsNotContain(t, cmdLine, tt.modelFlag)
			} else {
				assertArgsContain(t, cmdLine, tt.modelFlag, tt.defaultModel)
			}
		})

		t.Run(tt.name+"/explicit then empty preserves explicit", func(t *testing.T) {
			a := tt.factory("").WithModel("custom-model")
			b := a.WithModel("")
			cmdLine := b.CommandLine()

			assertArgsContain(t, cmdLine, tt.modelFlag, "custom-model")
		})
	}
}

func TestClaudeBuildArgsEffort(t *testing.T) {
	a := NewClaudeAgent("").WithModel("opus").WithReasoning(ReasoningMaximum)
	cmdLine := a.CommandLine()

	assert.Contains(t, cmdLine, "--effort max")
	assert.Contains(t, cmdLine, "--model opus")
}

func TestClaudeBuildArgsNoEffortForStandard(t *testing.T) {
	a := NewClaudeAgent("").WithReasoning(ReasoningStandard)
	cmdLine := a.CommandLine()

	assert.NotContains(t, cmdLine, "--effort")
}

func TestAgentBuildArgsDefaultModel(t *testing.T) {
	for _, tt := range agentFixtures {
		t.Run(tt.name+" without model", func(t *testing.T) {
			agent := tt.factory("")
			cmdLine := agent.CommandLine()

			if tt.defaultModel == "" {
				assertArgsNotContain(t, cmdLine, tt.modelFlag)
			} else {
				assertArgsContain(t, cmdLine, tt.modelFlag, tt.defaultModel)
			}
		})
	}
}

func TestSessionAgentsPreserveStateAcrossCloneMethods(t *testing.T) {
	tests := []struct {
		name    string
		base    SessionAgent
		model   string
		extraFn func(*testing.T, Agent)
	}{
		{name: "codex", base: NewCodexAgent("codex"), model: "o4-mini"},
		{name: "claude", base: NewClaudeAgent("claude"), model: "opus"},
		{name: "opencode", base: NewOpenCodeAgent("opencode"), model: "anthropic/claude-sonnet-4"},
		{name: "kilo", base: NewKiloAgent("kilo"), model: "anthropic/claude-sonnet-4"},
		{
			name:  "pi",
			base:  NewPiAgent("pi").WithProvider("anthropic").(*PiAgent),
			model: "claude-sonnet-4",
			extraFn: func(t *testing.T, a Agent) {
				pi := a.(*PiAgent)
				assert.Equal(t, "anthropic", pi.Provider)
				assert.Equal(t, config.DefaultPiJSONSchemaExtension, pi.JSONSchemaExtension)
			},
		},
		{name: "omp", base: NewOmpAgent("omp"), model: "anthropic/claude-sonnet-4-5"},
		{name: "grok", base: NewGrokAgent("grok"), model: "grok-4.5"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloned := tt.base.
				WithSessionID("session-123").
				WithModel(tt.model).
				WithReasoning(ReasoningThorough).
				WithAgentic(true)
			require.IsType(t, tt.base, cloned)
			v := reflect.ValueOf(cloned).Elem()
			assert.Equal(t, "session-123", v.FieldByName("SessionID").String())
			assert.Equal(t, tt.model, v.FieldByName("Model").String())
			assert.Equal(t, ReasoningThorough, v.FieldByName("Reasoning").Interface())
			assert.True(t, v.FieldByName("Agentic").Bool())
			if tt.extraFn != nil {
				tt.extraFn(t, cloned)
			}
		})
	}
}

func assertArgsContain(t *testing.T, cmdLine, flag, value string) {
	t.Helper()
	tokens := strings.Fields(cmdLine)
	found := false
	for i := 0; i < len(tokens)-1; i++ {
		if tokens[i] == flag && tokens[i+1] == value {
			found = true
			break
		}
	}
	assert.True(t, found, "command line %q expected to contain flag %q followed by value %q", cmdLine, flag, value)
}

func TestSmartAgentReviewPassesModelFlag(t *testing.T) {
	skipIfWindows(t)

	for _, tt := range agentFixtures {
		if !tt.supportsSmartReview {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			helpOutput := ""
			jsonOutput := `{"type": "result", "result": "review result"}`
			if tt.name == "codex" {
				helpOutput = "--sandbox"
				jsonOutput = `{"type": "item.completed", "item": {"type": "agent_message", "text": "review result"}}`
			}

			opts := MockCLIOpts{
				HelpOutput:  helpOutput,
				CaptureArgs: true,
				StdoutLines: []string{jsonOutput},
			}
			mock := mockAgentCLI(t, opts)

			agent := tt.factory(mock.CmdPath).WithModel(tt.testModel)
			_, err := agent.Review(t.Context(), t.TempDir(), "head", "prompt", nil)
			require.NoError(t, err)

			args := readMockArgs(t, mock.ArgsFile)
			assertArgsContainContiguous(t, args, []string{tt.modelFlag, tt.testModel})
		})
	}
}

func TestAgentReviewPassesModelFlag(t *testing.T) {
	for _, tt := range agentFixtures {
		// opencode uses JSON streaming so verifyAgentPassesFlag (plain text echo)
		// doesn't work; model flag is verified in TestOpenCodeReviewModelFlag.
		if !tt.supportsPlainFlagEcho {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			verifyAgentPassesFlag(t, func(cmdPath string) Agent {
				return tt.factory(cmdPath).WithModel(tt.testModel)
			}, tt.modelFlag, tt.testModel)
		})
	}
}

func installFakePathBins(t *testing.T, bins ...string) string {
	t.Helper()
	fakeBin := t.TempDir()
	for _, bin := range bins {
		name := bin
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		require.NoError(t, os.WriteFile(filepath.Join(fakeBin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}
	t.Setenv("PATH", fakeBin)
	return fakeBin
}

func withIsolatedRegistry(t *testing.T, reg map[string]Agent) {
	t.Helper()
	original := registry
	registry = reg
	t.Cleanup(func() { registry = original })
}

func TestGetAvailable(t *testing.T) {
	t.Run("rejects unknown agent", func(t *testing.T) {
		_, err := GetAvailable("typo-agent")
		require.ErrorContains(t, err, "unknown agent")
	})

	tests := []struct {
		name        string
		bins        []string
		reg         func() map[string]Agent
		preferred   string
		backups     []string
		cfg         *config.Config
		wantName    string
		wantCmd     string
		wantErr     string
		checkFollow func(*testing.T, Agent)
	}{
		{
			name: "falls back for known unavailable",
			bins: []string{"claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			wantName:  "claude-code",
		},
		{
			name: "tries backup before chain",
			bins: []string{"gemini", "claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "gemini": NewGeminiAgent(""), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			backups:   []string{"gemini"},
			wantName:  "gemini",
		},
		{
			name: "without backup falls through to chain",
			bins: []string{"gemini", "claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "gemini": NewGeminiAgent(""), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			wantName:  "claude-code",
		},
		{
			name:      "prefers antigravity for gemini and keeps it across WithModel",
			bins:      []string{"agy", "gemini"},
			reg:       func() map[string]Agent { return map[string]Agent{"gemini": NewGeminiAgent("")} },
			preferred: "gemini",
			wantName:  "gemini",
			wantCmd:   "agy",
			checkFollow: func(t *testing.T, resolved Agent) {
				withModel := resolved.WithModel("gemini-1.5-pro")
				require.IsType(t, &GeminiAgent{}, withModel)
				gemini := withModel.(*GeminiAgent)
				assert.Equal(t, "agy", gemini.CommandName())
				assert.True(t, gemini.ModelExplicit)
				assert.Equal(t, "agy --print-timeout 30m --model gemini-1.5-pro", gemini.CommandLine())
			},
		},
		{
			name:      "gemini_cmd pins legacy command",
			bins:      []string{"agy", "gemini"},
			reg:       func() map[string]Agent { return map[string]Agent{"gemini": NewGeminiAgent("")} },
			preferred: "gemini",
			cfg:       &config.Config{GeminiCmd: "gemini"},
			wantName:  "gemini",
			wantCmd:   "gemini",
		},
		{
			name:      "gemini_cmd unavailable does not fall back to antigravity",
			bins:      []string{"agy"},
			reg:       func() map[string]Agent { return map[string]Agent{"gemini": NewGeminiAgent("")} },
			preferred: "gemini",
			cfg:       &config.Config{GeminiCmd: "gemini"},
			wantErr:   "no agents available",
		},
		{
			name:      "falls back to gemini when antigravity missing",
			bins:      []string{"gemini"},
			reg:       func() map[string]Agent { return map[string]Agent{"gemini": NewGeminiAgent("")} },
			preferred: "gemini",
			wantName:  "gemini",
			wantCmd:   "gemini",
		},
		{
			name: "backup skips duplicate and empty",
			bins: []string{"claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			backups:   []string{"codex", ""},
			wantName:  "claude-code",
		},
		{
			name: "backup resolves aliases",
			bins: []string{"claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			backups:   []string{"claude"},
			wantName:  "claude-code",
		},
		{
			name: "unavailable backup falls to chain",
			bins: []string{"claude"},
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent("definitely-not-on-path"), "gemini": NewGeminiAgent("also-not-on-path"), "claude-code": NewClaudeAgent("")}
			},
			preferred: "codex",
			backups:   []string{"gemini"},
			wantName:  "claude-code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installFakePathBins(t, tt.bins...)
			withIsolatedRegistry(t, tt.reg())

			var resolved Agent
			var err error
			if tt.cfg != nil {
				resolved, err = GetAvailableWithConfig("", tt.preferred, tt.cfg, tt.backups...)
			} else {
				resolved, err = GetAvailable(tt.preferred, tt.backups...)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, resolved.Name())
			if tt.wantCmd != "" {
				assert.Equal(t, tt.wantCmd, resolved.(CommandAgent).CommandName())
			}
			if tt.checkFollow != nil {
				tt.checkFollow(t, resolved)
			}
		})
	}
}
