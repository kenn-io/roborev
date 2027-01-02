package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/streamfmt"
)

func TestAgentSpecsResolveAliasesAndCanonicalNames(t *testing.T) {
	t.Parallel()

	for _, spec := range allAgentSpecs {
		canonical, builtIn := agentname.BuiltIn(spec.Name)
		assert.True(t, builtIn, "agent spec must be reserved from named ACP configuration: %s", spec.Name)
		assert.Equal(t, spec.Name, canonical)
		assert.Equal(t, spec.Name, resolveAlias(spec.Name), "canonical name should resolve to itself: %s", spec.Name)
		for _, alias := range spec.Aliases {
			assert.Equal(t, spec.Name, resolveAlias(alias), "alias %s should resolve to %s", alias, spec.Name)
		}
	}
}

// If a new agent spec is added without deciding its stream format, its job
// log renders as plain text and its usage is silently never read.
func TestAgentSpecsHaveStreamFormatDecisions(t *testing.T) {
	t.Parallel()

	type decision struct {
		format agentname.Format
		usage  agentname.UsageSchema
	}
	decisions := map[string]decision{
		"claude-code": {agentname.FormatClaude, agentname.UsageSchemaClaude},
		"cursor":      {agentname.FormatClaude, agentname.UsageSchemaNone},
		"gemini":      {agentname.FormatGemini, agentname.UsageSchemaNone},
		"codex":       {agentname.FormatCodex, agentname.UsageSchemaCodex},
		"opencode":    {agentname.FormatOpenCode, agentname.UsageSchemaNone},
		"kilo":        {agentname.FormatOpenCode, agentname.UsageSchemaNone},
		"pi":          {agentname.FormatPi, agentname.UsageSchemaPi},
		"omp":         {agentname.FormatPi, agentname.UsageSchemaPi},
		"grok":        {agentname.FormatGrok, agentname.UsageSchemaNone},
		"copilot":     {agentname.FormatLiteral, agentname.UsageSchemaNone},
		"kiro":        {agentname.FormatLiteral, agentname.UsageSchemaNone},
		"droid":       {agentname.FormatLiteral, agentname.UsageSchemaNone},
		"muse":        {agentname.FormatLiteral, agentname.UsageSchemaNone},
		"acp":         {agentname.FormatLiteral, agentname.UsageSchemaNone},
		"test":        {agentname.FormatLiteral, agentname.UsageSchemaNone},
	}
	for _, spec := range allAgentSpecs {
		want, decided := decisions[spec.Name]
		require.True(t, decided, "agent spec %s needs a stream format and usage schema decision", spec.Name)
		assert.Equal(t, want.format != agentname.FormatLiteral, streamfmt.AgentUsesJSONL(spec.Name), spec.Name)
		for _, name := range append([]string{spec.Name}, spec.Aliases...) {
			assert.Equal(t, want.format, agentname.FormatOf(name), name)
			assert.Equal(t, want.usage, agentname.UsageSchemaOf(name), name)
		}
	}
}

func TestAgentSpecsFallbackOrder(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"codex", "claude-code", "gemini", "copilot", "opencode", "cursor", "kiro", "kilo", "droid", "pi", "grok", "muse", "omp"}, fallbackAgentOrder)
	assert.Equal(t, fallbackAgentOrder, installHintAgentNames())
}

func TestBuildFallbackAgentOrderValidatesMetadata(t *testing.T) {
	t.Parallel()

	require.PanicsWithValue(t, "invalid fallback rank for claude-code: got 3, want 2", func() {
		buildFallbackAgentOrder([]agentSpec{
			{Name: "codex", FallbackRank: 1},
			{Name: "claude-code", FallbackRank: 3},
		})
	})

	require.PanicsWithValue(t, "duplicate fallback rank 1 for claude-code and codex", func() {
		buildFallbackAgentOrder([]agentSpec{
			{Name: "codex", FallbackRank: 1},
			{Name: "claude-code", FallbackRank: 1},
		})
	})
}

func TestAgentSpecsCommandOverrides(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		CodexCmd:      "custom-codex",
		ClaudeCodeCmd: "custom-claude",
		GeminiCmd:     "custom-gemini",
		CursorCmd:     "custom-cursor",
		PiCmd:         "custom-pi",
		OpenCodeCmd:   "custom-opencode",
		GrokCmd:       "custom-grok",
		MuseCmd:       "custom-muse",
		OmpCmd:        "custom-omp",
		DroidCmd:      "custom-droid",
	}
	expectedOverrides := map[string]string{
		"codex":       "custom-codex",
		"claude-code": "custom-claude",
		"gemini":      "custom-gemini",
		"cursor":      "custom-cursor",
		"pi":          "custom-pi",
		"opencode":    "custom-opencode",
		"grok":        "custom-grok",
		"muse":        "custom-muse",
		"omp":         "custom-omp",
		"droid":       "custom-droid",
	}

	for _, spec := range allAgentSpecs {
		t.Run(spec.Name, func(t *testing.T) {
			if spec.CommandOverride != nil {
				require.Contains(t, expectedOverrides, spec.Name, "command override needs an independent expected value")
			}
			agent, err := Get(spec.Name)
			require.NoError(t, err)

			overridden := applyCommandOverrides(agent, cfg)
			commandAgent, ok := overridden.(CommandAgent)
			if spec.DefaultCommand == "" {
				assert.False(t, ok)
				return
			}

			require.True(t, ok)
			expectedCommand := spec.DefaultCommand
			if override := expectedOverrides[spec.Name]; override != "" {
				expectedCommand = override
			}
			assert.Equal(t, expectedCommand, commandAgent.CommandName())
		})
	}
}

func TestApplyAgentConfigOverridesPiConfig(t *testing.T) {
	t.Parallel()

	base := NewPiAgent("pi")
	cfg := &config.Config{
		Agent: config.AgentConfig{
			Pi: config.PiConfig{
				JSONSchemaExtension: "/opt/roborev/pi-json-schema/index.ts",
				LaunchArgs:          []string{"--extension", "npm:@example/pi-provider"},
			},
		},
	}
	overridden := applyAgentConfigOverrides(base, cfg)

	pi, ok := overridden.(*PiAgent)
	require.True(t, ok)
	assert.Equal(t, "/opt/roborev/pi-json-schema/index.ts", pi.JSONSchemaExtension)
	assert.Equal(t, []string{"--extension", "npm:@example/pi-provider"}, pi.LaunchArgs)
	assert.Equal(t, config.DefaultPiJSONSchemaExtension, base.JSONSchemaExtension)
	assert.Empty(t, base.LaunchArgs)

	cfg.Agent.Pi.LaunchArgs[1] = "changed"
	assert.Equal(t, []string{"--extension", "npm:@example/pi-provider"}, pi.LaunchArgs)
}

func TestApplyAgentConfigOverridesCodexConfig(t *testing.T) {
	t.Parallel()

	base := NewCodexAgent("codex")
	overridden := applyAgentConfigOverrides(base, &config.Config{
		Agent: config.AgentConfig{
			Codex: config.CodexConfig{
				Config: map[string]any{"model_provider": "my-custom"},
			},
		},
	})

	codex, ok := overridden.(*CodexAgent)
	require.True(t, ok)
	assert.Equal(t, []string{`model_provider="my-custom"`}, codex.ConfigOverrides)
	assert.Empty(t, base.ConfigOverrides, "original agent must not be mutated")
}

func TestApplyAgentConfigOverridesCursorTrust(t *testing.T) {
	t.Parallel()

	base := NewCursorAgent("agent")
	overridden := applyAgentConfigOverrides(base, &config.Config{
		Agent: config.AgentConfig{
			Cursor: config.CursorConfig{Trust: true},
		},
	})

	cursor, ok := overridden.(*CursorAgent)
	require.True(t, ok)
	assert.True(t, cursor.Trust)
	assert.False(t, base.Trust, "original agent must not be mutated")
}

func TestApplyAgentConfigOverridesGrokSandbox(t *testing.T) {
	t.Parallel()

	base := NewGrokAgent("grok")
	overridden := applyAgentConfigOverrides(base, &config.Config{
		Agent: config.AgentConfig{
			Grok: config.GrokConfig{Sandbox: " workspace "},
		},
	})

	grok, ok := overridden.(*GrokAgent)
	require.True(t, ok)
	assert.Equal(t, "workspace", grok.Sandbox)
	assert.Empty(t, base.Sandbox, "original agent must not be mutated")
}

func TestApplyAgentConfigOverridesCodexNoConfigLeavesAgentUnchanged(t *testing.T) {
	t.Parallel()

	base := NewCodexAgent("codex")
	overridden := applyAgentConfigOverrides(base, &config.Config{})

	codex, ok := overridden.(*CodexAgent)
	require.True(t, ok)
	assert.Empty(t, codex.ConfigOverrides)
}

func TestCommandOverrideExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	assert.Equal(t, home+"/bin/pi", commandOverrideForAgent("pi", &config.Config{PiCmd: " ~/bin/pi "}))
}
