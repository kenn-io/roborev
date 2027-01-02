package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClassifyLimitProductionPatterns(t *testing.T) {
	// All nine substrings from the original isQuotaError set must
	// produce LimitKindQuota. This is the byte-for-byte regression
	// test for current Gemini and Codex detection.
	patterns := []string{
		"resource exhausted",
		"quota exceeded",
		"quota_exceeded",
		"quota exhausted",
		"quota_exhausted",
		"insufficient_quota",
		"exhausted your capacity",
		"capacity exhausted",
		"capacity_exhausted",
	}
	for _, p := range patterns {
		t.Run(p, func(t *testing.T) {
			cls := ClassifyLimit("gemini", "agent failed: "+p+", retrying...")
			assert := assert.New(t)
			assert.Equal(LimitKindQuota, cls.Kind, "expected LimitKindQuota for %q", p)
			assert.Equal("gemini", cls.Agent)
			assert.Contains(cls.Message, p)
		})
	}
}

func TestClassifyLimitExtractsCooldownDuration(t *testing.T) {
	cls := ClassifyLimit(
		"gemini",
		"You have exhausted your capacity on this model. Your quota will reset after 48m20s.",
	)
	assert := assert.New(t)
	assert.Equal(LimitKindQuota, cls.Kind)
	assert.Equal(48*time.Minute+20*time.Second, cls.CooldownFor)
	assert.True(cls.ResetAt.IsZero(), "no absolute time in this message")
}

func TestClassifyLimitIgnoresResetHintInPartialOutput(t *testing.T) {
	msg := "agent failed: quota exceeded\npartial output: Your quota will reset after 1m."
	cls := ClassifyLimit("gemini", msg)
	assert := assert.New(t)
	assert.Equal(LimitKindQuota, cls.Kind)
	assert.Zero(cls.CooldownFor, "reset hints inside partial review text must not override cooldown")
	assert.True(cls.ResetAt.IsZero())
	assert.Equal(msg, cls.Message, "raw message must be preserved for display")
}

func TestClassifyLimitJSONErrorFieldsMatchStructuredQuota(t *testing.T) {
	for _, msg := range []string{
		`{"error":{"code":"insufficient_quota","message":"quota exceeded"}}`,
		`stderr: {"status": "RESOURCE_EXHAUSTED", "message": "Resource exhausted"}`,
		`stderr: You have exhausted your capacity on this model.`,
	} {
		cls := ClassifyLimit("gemini", msg)
		assert.Equal(t, LimitKindQuota, cls.Kind, msg)
	}
}

func TestClassifyLimitNegativeCases(t *testing.T) {
	cases := []struct {
		name string
		msg  string
	}{
		{"empty", ""},
		{"unrelated error", "exit status 1: file not found"},
		{"benign mention of limit", "limit set to 100 in config"},
		{"benign rate limit (transient, no rule produces it day 1)", "429 rate limit, retrying"},
		{"project test output with quoted upload quota exceeded", "droid failed: exit status 1\nstderr: expected 'upload quota exceeded' banner"},
		{"project test output with double-quoted quota exceeded", `stderr: expected "quota exceeded" toast`},
		{"project assertion with comma before quota phrase", `stderr: assert.Equal(t, "quota exceeded", got)`},
		{"project assignment before quota phrase", `stderr: errMsg = quota exceeded`},
		{"unrelated json field with quota phrase", `stderr: {"banner": "quota exceeded", "note": "insufficient_quota"}`},
		{"prose mentioning exhausted your capacity", `stderr: docs say users exhausted your capacity during load tests`},
		{"filesystem disk quota error", "stderr: write failed: disk quota exceeded on /tmp"},
		{"partial review output mentioning quota exceeded", "agent: claude-code failed\npartial output: quota exceeded\nexit status 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := ClassifyLimit("gemini", tc.msg)
			assert.Equal(t, LimitKindNone, cls.Kind, "expected LimitKindNone for %q", tc.msg)
		})
	}
}

func TestClassifyLimitTransientAndUsage(t *testing.T) {
	cases := []struct {
		name, agent, msg string
		want             LimitKind
	}{
		{
			"codex denied reconnect", "codex",
			`codex stream reported failure: Reconnecting... 1/5 (stream disconnected before completion: Access denied: web search is not authorized for this identity.)`,
			LimitKindPermanent,
		},
		{
			"codex denied terminal", "codex",
			`stream disconnected before completion: Access denied: web search is not authorized for this identity.`,
			LimitKindPermanent,
		},
		{
			"codex missing auth reconnect", "codex",
			`agent: codex failed: exit status 1 (parse error: codex stream reported failure: Reconnecting... 2/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header, url: wss://api.openai.com/v1/responses))`,
			LimitKindPermanent,
		},
		{"other agent missing auth", "gemini", "401 Unauthorized: Missing bearer or basic authentication in header", LimitKindNone},
		{"isolated denial", "codex", "Access denied", LimitKindNone},
		{"isolated authorization", "codex", "web search is not authorized for this identity", LimitKindNone},
		{"other agent denial", "gemini", "stream disconnected before completion: Access denied", LimitKindTransient},
		{"codex server error disconnect", "codex", "stream disconnected before completion: The server had an error while processing your request", LimitKindTransient},
		{
			"codex 429 retry limit", "codex",
			`codex stream reported failure: exceeded retry limit, last status: 429 Too Many Requests, request id: abc`,
			LimitKindTransient,
		},
		{
			"codex stream disconnect", "codex",
			`codex stream reported failure: Reconnecting... 2/5 (stream disconnected before completion: An error occurred while processing your request ... help.openai.com)`,
			LimitKindTransient,
		},
		{
			"gemini 429 capacity", "gemini",
			`Attempt 1 failed with status 429. No capacity available for model gemini-3.1-pro-preview on the server`,
			LimitKindTransient,
		},
		{"http 503", "codex", `agent: codex failed: 503 Service Unavailable`, LimitKindTransient},
		{
			"codex usage limit -> quota", "codex",
			`codex stream reported failure: You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Mar 2nd, 2026 1:22 PM.`,
			LimitKindQuota,
		},
		{
			"claude session limit -> session", "claude-code",
			`agent: claude-code failed
stream: stream errors: You've hit your session limit · resets 5:50am (UTC): exit status 1`,
			LimitKindSession,
		},
		{
			// Usage-cap text wrapped in a 429/Too Many Requests envelope must
			// still classify as quota: the codex usage-limit rule precedes the
			// generic transient rules, so first-match-wins keeps it quota. This
			// fails if the codex rule is moved back below the transient rules.
			"codex usage limit wrapped in 429 stays quota", "codex",
			`codex stream reported failure: You've hit your usage limit, last status: 429 Too Many Requests`,
			LimitKindQuota,
		},
		{
			"bedrock image input rejected", "pi",
			`pi structured review failed: pi provider error: Validation error: This model doesn't support the image field for user messages. Remove image and try again.`,
			LimitKindPermanent,
		},
		// Genuine/deterministic MUST NOT be transient:
		{"bare service unavailable not transient", "codex", `agent: codex failed: service unavailable`, LimitKindNone},
		{
			"model not supported", "codex",
			`codex stream reported failure: {"detail":"The 'devstral-2' model is not supported when using Codex with a ChatGPT account."}`,
			LimitKindNone,
		},
		{"unknown option", "droid", `agent: droid failed: error: unknown option '-C'`, LimitKindNone},
		{"stdin not a terminal", "codex", `agent: codex failed: Error: stdin is not a terminal`, LimitKindNone},
		{"context window", "codex", `Codex ran out of room in the model's context window.`, LimitKindNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ClassifyLimit(tc.agent, tc.msg).Kind)
		})
	}
}

func TestClassifyLimitTypographicApostrophes(t *testing.T) {
	cases := []struct {
		name, agent, msg string
		want             LimitKind
	}{
		{
			// Captured from a production daemon log; Codex renders "You’ve" with U+2019.
			"codex usage limit with right single quote", "codex",
			"agent: codex failed: exit status 1 (parse error: codex stream reported failure: " +
				"You\u2019ve hit your usage limit. Visit https://chatgpt.com/settings/usage to " +
				"purchase more credits or try again at Oct 14th, 2026 3:31 AM.)",
			LimitKindQuota,
		},
		{
			"claude session limit with right single quote", "claude-code",
			"stream: stream errors: You\u2019ve hit your session limit \u00b7 resets 5:50am (UTC)",
			LimitKindSession,
		},
		{
			"claude weekly limit with right single quote", "claude-code",
			"stream: stream errors: You\u2019ve hit your weekly limit \u00b7 resets 4pm (UTC)",
			LimitKindQuota,
		},
		{
			"claude session limit with left single quote", "claude-code",
			"You\u2018ve hit your session limit",
			LimitKindSession,
		},
		{
			"codex wording stays agent scoped", "gemini",
			"You\u2019ve hit your usage limit.",
			LimitKindNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := ClassifyLimit(tc.agent, tc.msg)
			assert.Equal(t, tc.want, cls.Kind)
			assert.Equal(t, tc.msg, cls.Message)
		})
	}
}

func TestClassifyLimitWeeklyWordingIsAgentScoped(t *testing.T) {
	const message = "agent: claude-code failed\nstream: stream errors: You've hit your weekly limit · resets 4pm (UTC)"

	claude := ClassifyLimit("claude-code", message)
	assert := assert.New(t)
	assert.Equal(LimitKindQuota, claude.Kind)
	assert.Equal("claude-code", claude.Agent)
	assert.Equal(message, claude.Message)
	assert.True(claude.ResetAt.IsZero())
	assert.Zero(claude.CooldownFor)
	assert.Equal(LimitKindNone, ClassifyLimit("codex", message).Kind)
}

func TestClassifyLimitWithRulesIsolatesSyntheticPattern(t *testing.T) {
	// Synthetic rule used only inside this test — does not pollute
	// defaultLimitRules.
	syntheticRules := []limitRule{
		{Agents: []string{"*"}, Substring: "test-claude session limit", Kind: LimitKindSession},
	}
	cls := classifyLimitWithRules(
		"claude-code",
		"5-hour test-claude session limit reached",
		syntheticRules,
	)
	assert := assert.New(t)
	assert.Equal(LimitKindSession, cls.Kind)
	assert.Equal("claude-code", cls.Agent)

	// Same message via the production ClassifyLimit must not match —
	// the synthetic rule is not in defaultLimitRules.
	cls2 := ClassifyLimit("claude-code", "5-hour test-claude session limit reached")
	assert.Equal(LimitKindNone, cls2.Kind, "synthetic rule must not leak into defaultLimitRules")
}
