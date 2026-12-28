package streamfmt

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// If decoder selection becomes implicit, provider-shaped JSON from the wrong
// agent can be rendered as trusted stream output instead of being suppressed.
func TestExplicitDecoderDoesNotInterpretAnotherProvider(t *testing.T) {
	var out bytes.Buffer
	fmtr := New(&out, true, DecoderForAgent("codex"))
	_, err := fmtr.Write([]byte(`{"type":"text","data":"wrong provider"}` + "\n"))
	require.NoError(t, err)
	fmtr.Flush()
	assert.NotContains(t, StripANSI(out.String()), "wrong provider")
}

// If unknown agents inherit schema detection, future protocol data can be
// silently reinterpreted instead of remaining visible for diagnosis.
func TestAgentUsesJSONL(t *testing.T) {
	assert.False(t, AgentUsesJSONL("test"))
	assert.False(t, AgentUsesJSONL("acp.opencode"))
	assert.True(t, AgentUsesJSONL("codex"))
	assert.True(t, AgentUsesJSONL("grok"))
	assert.True(t, AgentUsesJSONL(" CODEX "))
	assert.True(t, AgentUsesJSONL("Claude"))
	assert.False(t, AgentUsesJSONL(""))
	assert.False(t, AgentUsesJSONL("acp"))
	assert.True(t, AgentUsesJSONL("agent"))
}

// If unknown-agent JSON is rendered as Markdown, diagnostic delimiters are
// removed even though no provider protocol was selected.
func TestUnknownAgentPreservesMarkdownJSONLiterally(t *testing.T) {
	var out bytes.Buffer
	line := `{"type":"text","data":"**unknown protocol**"}`
	fmtr := New(&out, true, DecoderForAgent("future-agent"))

	_, err := fmtr.Write([]byte(line + "\n"))
	require.NoError(t, err)
	fmtr.Flush()
	assert.Equal(t, line+"\n", StripANSI(out.String()))
}

// If neutral reasoning rendering preserves embedded newlines, moving provider
// decoding out of Formatter makes completed summaries expand from one compact
// row into several terminal rows.
func TestCodexReasoningRemainsOneLine(t *testing.T) {
	var out bytes.Buffer
	fmtr := New(&out, true, DecoderForAgent("codex"))
	line := `{"type":"item.completed","item":{"type":"reasoning","text":"first line\nsecond line"}}`

	_, err := fmtr.Write([]byte(line + "\n"))
	require.NoError(t, err)
	fmtr.Flush()

	assert.Equal(t, "first line second line\n", StripANSI(out.String()))
}

// If mixed-log compatibility is removed, an archived auto-design log can lose
// either its classifier output or its appended design output.
func TestLegacyMixedDecoderRendersAppendedProviders(t *testing.T) {
	var out bytes.Buffer
	fmtr := New(&out, true, LegacyMixedDecoder("grok"))
	input := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"classifier"}}`,
		`{"type":"text","data":"design"}`,
		`{"type":"end"}`,
	}, "\n") + "\n"
	require.NoError(t, RenderLogWith(strings.NewReader(input), fmtr))
	plain := StripANSI(out.String())
	assert.Contains(t, plain, "classifier")
	assert.Contains(t, plain, "design")
}

func TestLegacyMixedDecoderRendersCapturedAntigravityEvents(t *testing.T) {
	var input strings.Builder
	for _, path := range []string{
		"../agent/testdata/antigravity-init-capture.jsonl",
		"../agent/testdata/antigravity-success-result-capture.jsonl",
	} {
		captured, err := os.ReadFile(path)
		require.NoError(t, err)
		input.Write(captured)
	}

	var out bytes.Buffer
	fmtr := New(&out, true, LegacyMixedDecoder("auto-design"))
	require.NoError(t, RenderLogWith(strings.NewReader(input.String()), fmtr))

	plain := StripANSI(out.String())
	assert.Contains(t, plain, "Antigravity session started")
	assert.Contains(t, plain, "RESUME_OK")
}

// If compatible agent aliases stop selecting the same protocol decoder,
// their valid provider streams disappear from formatted output.
func TestDecoderAliasesRenderCompatibleProviders(t *testing.T) {
	tests := []struct {
		name  string
		agent string
		line  string
		want  string
	}{
		{
			name:  "ClaudeAlias",
			agent: "claude",
			line:  `{"type":"assistant","message":{"content":[{"type":"text","text":"claude alias output"}]}}`,
			want:  "claude alias output",
		},
		{
			name:  "Cursor",
			agent: "cursor",
			line:  `{"type":"assistant","message":{"content":[{"type":"text","text":"cursor output"}]}}`,
			want:  "cursor output",
		},
		{
			name:  "Kilo",
			agent: "kilo",
			line:  `{"type":"text","part":{"type":"text","text":"kilo output"}}`,
			want:  "kilo output",
		},
		{
			name:  "AgentAliasIsCursor",
			agent: "agent",
			line:  `{"type":"assistant","message":{"content":[{"type":"text","text":"agent alias output"}]}}`,
			want:  "agent alias output",
		},
		{
			name:  "UppercasePadded",
			agent: "  Claude-Code ",
			line:  `{"type":"assistant","message":{"content":[{"type":"text","text":"padded output"}]}}`,
			want:  "padded output",
		},
		{
			name:  "GrokBuild",
			agent: "grok-build",
			line:  `{"type":"text","data":"grok-build output"}`,
			want:  "grok-build output",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			fmtr := New(&out, true, DecoderForAgent(tt.agent))
			_, err := fmtr.Write([]byte(tt.line + "\n"))
			require.NoError(t, err)
			fmtr.Flush()
			got := StripANSI(out.String())
			assert.Contains(t, got, tt.want)
			// The literal decoder echoes the raw event, which also contains
			// the text; a rendered line does not carry the JSON envelope.
			assert.NotContains(t, got, `"type"`)
		})
	}
}

// If decoder factories reuse mutable protocol state, one formatter can
// suppress a tool event that belongs to a separate run.
func TestDecoderForAgentReturnsFreshState(t *testing.T) {
	line := `{"type":"tool","part":{"type":"tool","tool":"Read","id":"shared-id","state":{"status":"running","input":{"file_path":"fresh.go"}}}}`

	var first bytes.Buffer
	firstFormatter := New(&first, true, DecoderForAgent("opencode"))
	_, err := firstFormatter.Write([]byte(line + "\n"))
	require.NoError(t, err)

	var second bytes.Buffer
	secondFormatter := New(&second, true, DecoderForAgent("opencode"))
	_, err = secondFormatter.Write([]byte(line + "\n"))
	require.NoError(t, err)

	assert.Contains(t, StripANSI(first.String()), "Read   fresh.go")
	assert.Contains(t, StripANSI(second.String()), "Read   fresh.go")
}

// legacyProtocolForAgent picks the decoder for lines the shape probe cannot
// classify, so every agent and alias must map to its own provider's protocol.
func TestLegacyMixedDecoderUsesAgentProtocol(t *testing.T) {
	tests := []struct {
		agent    string
		protocol legacyProtocol
	}{
		{"claude-code", legacyClaude},
		{"claude", legacyClaude},
		{"cursor", legacyClaude},
		{"agent", legacyClaude},
		{"codex", legacyCodex},
		{"gemini", legacyGemini},
		{"opencode", legacyOpenCode},
		{"kilo", legacyOpenCode},
		{"pi", legacyPi},
		{"omp", legacyPi},
		{"grok", legacyGrok},
		{"grok-build", legacyGrok},
		{"copilot", legacyLiteral},
	}
	for _, tt := range tests {
		t.Run(tt.agent, func(t *testing.T) {
			assert.Equal(t, tt.protocol, legacyProtocolForAgent(tt.agent))
			assert.Equal(t, tt.protocol, legacyProtocolForAgent("  "+strings.ToUpper(tt.agent)+" "))
		})
	}
}
