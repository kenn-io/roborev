package agentname

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamProfiles(t *testing.T) {
	tests := []struct {
		name   string
		format Format
		usage  UsageSchema
	}{
		{"claude-code", FormatClaude, UsageSchemaClaude},
		{"claude", FormatClaude, UsageSchemaClaude},
		{"cursor", FormatClaude, UsageSchemaNone},
		{"agent", FormatClaude, UsageSchemaNone},
		{"gemini", FormatGemini, UsageSchemaNone},
		{"codex", FormatCodex, UsageSchemaCodex},
		{"opencode", FormatOpenCode, UsageSchemaNone},
		{"kilo", FormatOpenCode, UsageSchemaNone},
		{"pi", FormatPi, UsageSchemaPi},
		{"omp", FormatPi, UsageSchemaPi},
		{"grok", FormatGrok, UsageSchemaNone},
		{"grok-build", FormatGrok, UsageSchemaNone},
		{"  CODEX ", FormatCodex, UsageSchemaCodex},
		{"Claude-Code", FormatClaude, UsageSchemaClaude},
		{"copilot", FormatLiteral, UsageSchemaNone},
		{"test", FormatLiteral, UsageSchemaNone},
		{"acp", FormatLiteral, UsageSchemaNone},
		{"acp.opencode", FormatLiteral, UsageSchemaNone},
		{"future-agent", FormatLiteral, UsageSchemaNone},
		{"", FormatLiteral, UsageSchemaNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.format, FormatOf(tt.name))
			assert.Equal(t, tt.usage, UsageSchemaOf(tt.name))
		})
	}
}

func TestStreamProfilesAreKeyedByCanonicalNames(t *testing.T) {
	for name := range streamProfiles {
		canonical, builtIn := BuiltIn(name)
		require.True(t, builtIn, "profile key %q is not a built-in agent name", name)
		assert.Equal(t, name, canonical)
		assert.Equal(t, name, Canonical(name))
		assert.Equal(t, strings.ToLower(name), name)
	}
}
