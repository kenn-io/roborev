package prompt

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type systemPromptTestCase struct {
	name            string
	agent           string
	command         string
	wantContains    []string
	wantNotContains []string
	wantExact       string // if set, checks for exact match
	wantEmpty       bool
}

func (tc *systemPromptTestCase) assert(t *testing.T, got string) {
	assert := assert.New(t)

	t.Helper()
	if tc.wantEmpty {
		assert.Empty(got, "got %q, want empty string", got)
		return
	}

	if tc.wantExact != "" && got != tc.wantExact {
		assert.Equal(tc.wantExact, got, "got %q, want %q", got, tc.wantExact)
	}

	for _, substr := range tc.wantContains {
		assert.Contains(got, substr, "got prompt missing %q", substr)
	}

	for _, substr := range tc.wantNotContains {
		assert.NotContains(got, substr, "prompt should NOT contain %q", substr)
	}
}

func TestGetSystemPrompt_Fallbacks(t *testing.T) {
	fixedTime := time.Date(2030, 6, 15, 0, 0, 0, 0, time.UTC)

	// Define a mock time provider
	mockNow := func() time.Time {
		return fixedTime
	}

	commitIntent := "Does the diff do everything the commit message says it does"
	rangeIntent := "Does the final combined diff achieve the goal the pull request description and commit messages describe?"
	ignoreMessage := "Do not review the commit message"

	tests := []systemPromptTestCase{
		{
			name:            "Codex Review",
			agent:           "codex",
			command:         "review",
			wantContains:    []string{"## Review Findings", "front matter", "Do NOT build the project, run the test suite, or execute the code while reviewing.", "after the last tool call", commitIntent},
			wantNotContains: []string{rangeIntent, ignoreMessage},
		},
		{
			name:            "Claude Review",
			agent:           "claude-code",
			command:         "review",
			wantContains:    []string{"## Review Findings", "front matter", "Do NOT build the project, run the test suite, or execute the code while reviewing.", "after the last tool call", commitIntent},
			wantNotContains: []string{rangeIntent, ignoreMessage},
		},
		{
			name:            "Gemini Review",
			agent:           "gemini",
			command:         "review",
			wantContains:    []string{"Do NOT explain your process", "Do NOT build the project, run the test suite, or execute the code while reviewing.", "after the last tool call", commitIntent},
			wantNotContains: []string{rangeIntent, ignoreMessage},
		},
		{
			name:            "Codex Range (Review Fallback)",
			agent:           "codex",
			command:         "range",
			wantContains:    []string{"## Review Findings", rangeIntent},
			wantNotContains: []string{commitIntent, ignoreMessage},
		},
		{
			name:            "Claude Dirty (Review Fallback)",
			agent:           "claude-code",
			command:         "dirty",
			wantContains:    []string{"## Review Findings"},
			wantNotContains: []string{commitIntent, rangeIntent, ignoreMessage},
		},
		{
			name:            "Gemini Range (Review Fallback)",
			agent:           "gemini",
			command:         "range",
			wantContains:    []string{"Do NOT explain your process", rangeIntent},
			wantNotContains: []string{commitIntent, ignoreMessage},
		},
		{
			name:            "Gemini Dirty (Review Fallback)",
			agent:           "gemini",
			command:         "dirty",
			wantContains:    []string{"Do NOT explain your process"},
			wantNotContains: []string{commitIntent, rangeIntent, ignoreMessage},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getSystemPrompt(tc.agent, tc.command, mockNow)
			tc.assert(t, got)
		})
	}
}

func TestGetSystemPrompt_ReviewPromptContracts(t *testing.T) {
	fixedTime := time.Date(2030, 6, 15, 0, 0, 0, 0, time.UTC)
	fixedDateStr := "Current date: 2030-06-15 (UTC)"
	mockNow := func() time.Time { return fixedTime }

	const (
		separatorMarker = "Separate multiple findings with `---` on its own line."
		toolchainMarker = "toolchain and dependency manifests"
		antiSlopMarker  = "only proposed test would be tautological"
		noSkillsMarker  = "Do NOT use any external skills"
		noNarration     = "Do NOT include process narration"
		finalAfterTool  = "put the final review only after the last tool call"
	)

	// Shared contract across every review prompt variant.
	reviewPrompts := []struct {
		name           string
		agent, command string
		wantSeparator  bool
		wantToolchain  bool
	}{
		{"default review", "test", "review", true, true},
		{"default dirty", "test", "dirty", true, true},
		{"default range", "test", "range", true, true},
		{"default security", "test", "security", true, true},
		{"default design", "test", "design-review", false, true},
		{"default lookahead", "test", "lookahead", true, false},
		{"default test-value", "test", "test-value", true, false},
		{"claude review", "claude-code", "review", true, true},
		{"claude dirty", "claude-code", "dirty", true, true},
		{"claude security", "claude-code", "security", true, true},
		{"claude design", "claude-code", "design-review", false, true},
		{"codex review", "codex", "review", true, true},
		{"codex range", "codex", "range", true, true},
		{"gemini review", "gemini", "review", true, true},
	}
	for _, tt := range reviewPrompts {
		t.Run(tt.name, func(t *testing.T) {
			got := getSystemPrompt(tt.agent, tt.command, mockNow)
			if tt.wantSeparator {
				assert.Contains(t, got, separatorMarker)
			}
			assert.Contains(t, got, antiSlopMarker)
			if tt.wantToolchain {
				assert.Contains(t, got, toolchainMarker)
			}
		})
	}

	// Targeted prompt rules (date injection, instructions, non-review exclusions, specialized types).
	tests := []systemPromptTestCase{
		{
			name:    "Security exploitability gate",
			agent:   "test",
			command: "security",
			wantContains: []string{
				"exploitability burden of proof",
				"real trust boundary",
				"same-user access is not an attacker boundary by itself",
				"Do not report environment-variable exposure",
				"newly exposes env vars across a trust boundary",
				"Drop the finding if",
			},
			wantNotContains: []string{"low**: Defense-in-depth improvement"},
		},
		{
			name:    "Lookahead temporal leakage",
			agent:   "test",
			command: "lookahead",
			wantContains: []string{
				"look-ahead",
				"future-data leakage",
				"information not yet available at the point in time it claims to represent",
			},
		},
		{
			name:         "Date Injection (Claude)",
			agent:        "claude-code",
			command:      "review",
			wantContains: []string{fixedDateStr, noSkillsMarker, noNarration, finalAfterTool},
		},
		{
			name:         "Date Injection (Gemini)",
			agent:        "gemini",
			command:      "review",
			wantContains: []string{fixedDateStr},
		},
		{
			name:            "Gemini Run",
			agent:           "gemini",
			command:         "run",
			wantContains:    []string{"Do NOT explain your process", fixedDateStr},
			wantNotContains: []string{noSkillsMarker, toolchainMarker, antiSlopMarker},
		},
		{name: "Non-Gemini Run (Claude)", agent: "claude-code", command: "run", wantEmpty: true},
		{name: "Non-Gemini Run (Claude alias)", agent: "claude", command: "run", wantEmpty: true},
		{name: "Non-Gemini Run (Unknown)", agent: "unknown-agent", command: "run", wantEmpty: true},
		{
			name:         "Security includes no-skills instruction",
			agent:        "claude-code",
			command:      "security",
			wantContains: []string{noSkillsMarker, noNarration, finalAfterTool},
		},
		{
			name:            "Address includes no-skills and excludes review-only rules",
			agent:           "claude-code",
			command:         "address",
			wantContains:    []string{noSkillsMarker, noNarration, finalAfterTool},
			wantNotContains: []string{toolchainMarker, antiSlopMarker},
		},
		{
			name:         "Fallback review includes no process narration instruction",
			agent:        "unknown-agent",
			command:      "review",
			wantContains: []string{noNarration, finalAfterTool},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.assert(t, getSystemPrompt(tc.agent, tc.command, mockNow))
		})
	}
}

func TestGetSystemPrompt_Exported(t *testing.T) {
	assert := assert.New(t)
	before := time.Now().UTC().Truncate(24 * time.Hour)
	got := GetSystemPrompt("gemini", "review")
	after := time.Now().UTC().Truncate(24 * time.Hour)

	assert.NotEmpty(got, "GetSystemPrompt returned empty string for gemini review")

	beforeStr := fmt.Sprintf("Current date: %s (UTC)", before.Format("2006-01-02"))
	afterStr := fmt.Sprintf("Current date: %s (UTC)", after.Format("2006-01-02"))

	assert.True(strings.Contains(got, beforeStr) || strings.Contains(got, afterStr), "prompt missing expected date string. Looked for %q or %q", beforeStr, afterStr)
}

func TestGetSystemPrompt_DefaultFallbacksRenderFromTemplates(t *testing.T) {
	fixedTime := time.Date(2030, 6, 15, 0, 0, 0, 0, time.UTC)
	mockNow := func() time.Time { return fixedTime }

	got := getSystemPrompt("unknown-agent", "security", mockNow)

	assert.Contains(t, got, "You are a security code reviewer")
	assert.Contains(t, got, "Do NOT use any external skills")
	assert.Contains(t, got, "Current date: 2030-06-15 (UTC)")
}

func TestRenderSystemPrompt_AllEmbeddedAgentSpecificTemplates(t *testing.T) {
	matches, err := fs.Glob(templateFS, "templates/*.md.gotmpl")
	require.NoError(t, err)

	for _, match := range matches {
		name := strings.TrimPrefix(match, "templates/")
		if strings.HasPrefix(name, "default_") || strings.HasPrefix(name, "assembled_") || name == "prompt_sections.md.gotmpl" {
			continue
		}

		t.Run(name, func(t *testing.T) {
			tmpl := promptTemplates.Lookup(name)
			require.NotNil(t, tmpl, "embedded agent-specific template should be parsed into the template set")

			body, err := renderSystemPrompt(name, SystemTemplateContext{
				NoSkillsInstruction: noSkillsInstruction,
				CurrentDate:         "2030-06-15",
			})
			require.NoError(t, err)
			assert.NotEmpty(t, body)
		})
	}
}
