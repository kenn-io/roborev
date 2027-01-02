package agent

import (
	"errors"
	"strings"
	"time"
)

// LimitKind labels a classified agent error.
type LimitKind int

const (
	LimitKindNone      LimitKind = iota // no rate-limit signal recognized
	LimitKindTransient                  // 429-style; retry locally, no cooldown
	LimitKindQuota                      // hard quota exhaustion
	// LimitKindSession is a session-level cap (e.g. Claude 5-hour).
	LimitKindSession
	LimitKindPermanent // explicit provider refusal; use backup without retry or cooldown
)

// LimitClassification is the result of inspecting an agent error.
type LimitClassification struct {
	Kind        LimitKind
	Agent       string        // canonical agent name (caller resolves aliases)
	ResetAt     time.Time     // zero if not parseable from the message
	CooldownFor time.Duration // zero if not parseable; caller applies its own fallback
	Message     string        // raw error text (for logs / user display)
	SignIn      bool          // the failure is a missing login
}

// LimitClassifier is the function shape used by callers that want to inject
// a stub in tests.
type LimitClassifier func(agent, errMsg string) LimitClassification

type limitClassifiedError struct {
	cause          error
	classification LimitClassification
}

func (e *limitClassifiedError) Error() string { return e.cause.Error() }
func (e *limitClassifiedError) Unwrap() error { return e.cause }

// WithLimitClassification attaches provider classification independently of
// the rendered error text. This lets callers bound diagnostics without losing
// retry and quota semantics.
func WithLimitClassification(err error, classification LimitClassification) error {
	if err == nil || classification.Kind == LimitKindNone {
		return err
	}
	return &limitClassifiedError{cause: err, classification: classification}
}

// LimitClassificationFromError returns provider classification attached by an
// agent adapter.
func LimitClassificationFromError(err error) (LimitClassification, bool) {
	var target *limitClassifiedError
	if !errors.As(err, &target) {
		return LimitClassification{}, false
	}
	return target.classification, true
}

// limitRule is one substring → kind mapping. The Agents slice restricts
// the rule to specific canonical agent names; "*" applies to any agent.
// Structured marks generic phrases that must appear at an error/status/JSON
// boundary rather than embedded inside arbitrary quoted project text.
type limitRule struct {
	Agents     []string // canonical agent names; "*" = any
	Substring  string   // case-insensitive substring match on the error message
	Kind       LimitKind
	SignIn     bool // the matched failure is a missing login
	Structured bool // require error/status/provider boundary before phrase
}

// defaultLimitRules is the production rule table. The nine quota
// substrings are copied from the original isQuotaError set in
// internal/daemon/workerpool/worker.go so detection for Gemini and Codex is
// byte-for-byte unchanged.
//
// The transient/outage substrings below were added from captured
// provider outage strings (HTTP 429, stream disconnects, 5xx) and
// remain observation-driven: only wording seen in real failures is
// listed, never speculative phrases that could also match policy or
// config-validation errors. A transient classification only triggers a
// local retry with backoff (no cooldown), so the bar is deliberately
// kept high to avoid retrying deterministic failures forever.
var defaultLimitRules = []limitRule{
	// The omp adapter writes this marker when omp's cost cap (--max-cost /
	// session.maxCost) stopped the run, decided by omp's exit status. It
	// precedes the quota rules so stderr text cannot reclassify it. A retry
	// starts a new session that can spend up to the cap again.
	{Agents: []string{"omp"}, Substring: ompCostCapStopped, Kind: LimitKindPermanent},
	{Agents: []string{"*"}, Substring: "resource exhausted", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "quota exceeded", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "quota_exceeded", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "quota exhausted", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "quota_exhausted", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "insufficient_quota", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "exhausted your capacity", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "capacity exhausted", Kind: LimitKindQuota, Structured: true},
	{Agents: []string{"*"}, Substring: "capacity_exhausted", Kind: LimitKindQuota, Structured: true},
	// Agent-specific rules precede the generic "*" rules so the more
	// specific intent wins under first-match-wins (classifyLimitWithRules).
	// Codex ChatGPT-account usage cap — a quota skip, not a hard failure.
	{Agents: []string{"codex"}, Substring: "you've hit your usage limit", Kind: LimitKindQuota},
	// Claude Code five-hour session cap, captured from real daemon logs.
	{Agents: []string{"claude-code"}, Substring: "you've hit your session limit", Kind: LimitKindSession},
	// Claude Code weekly limits outlast same-agent retries.
	{Agents: []string{"claude-code"}, Substring: "you've hit your weekly limit", Kind: LimitKindQuota},
	// Factory Droid subscription allowance used up (HTTP 403), captured from a
	// real droid failure. It lasts until the next billing period.
	{Agents: []string{"droid"}, Substring: "allowance for this period is used up", Kind: LimitKindQuota},
	{Agents: []string{"codex"}, Substring: "stream disconnected before completion: access denied", Kind: LimitKindPermanent},
	// Codex sent no credentials (401). Retrying cannot fix a missing login.
	{Agents: []string{"codex"}, Substring: codexMissingAuthMarker, Kind: LimitKindPermanent, SignIn: true},
	// Amazon Bedrock rejects image input for text-only models (400
	// ValidationException). The same review reads the same image again.
	{Agents: []string{"*"}, Substring: "model doesn't support the image field", Kind: LimitKindPermanent},
	// Transient/outage — observed provider wording only (no speculative
	// substrings; see the no-speculative note above). Retried with backoff.
	{Agents: []string{"*"}, Substring: "too many requests", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "status: 429", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "status 429", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "stream disconnected before completion", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "stream reported failure: reconnecting", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "500 internal server error", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "502 bad gateway", Kind: LimitKindTransient},
	{Agents: []string{"*"}, Substring: "503 service unavailable", Kind: LimitKindTransient},
}

// typographicApostrophes maps curly quotes to the ASCII apostrophe used in
// limitRule substrings. Providers render "you've" with either form; Codex
// usage-limit errors, for example, use U+2019.
var typographicApostrophes = strings.NewReplacer("\u2018", "'", "\u2019", "'")

// ClassifyLimit inspects an agent error message and returns a
// LimitClassification describing whether (and how) the agent is
// rate-limited. The agent argument is the canonical agent name; the
// caller is responsible for resolving any aliases (e.g. "claude" →
// "claude-code") before calling.
//
// Returns Kind == LimitKindNone when no rule matches.
func ClassifyLimit(agent, errMsg string) LimitClassification {
	return classifyLimitWithRules(agent, errMsg, defaultLimitRules)
}

// classifyLimitWithRules is ClassifyLimit with an explicit rule slice.
// Unexported; used inside the package's own tests so synthetic fixtures
// (e.g. a LimitKindSession pattern) do not leak into defaultLimitRules.
func classifyLimitWithRules(agent, errMsg string, rules []limitRule) LimitClassification {
	if errMsg == "" {
		return LimitClassification{Kind: LimitKindNone, Agent: agent, Message: errMsg}
	}
	diagnostics := stripPartialOutput(errMsg)
	lower := strings.ToLower(typographicApostrophes.Replace(diagnostics))
	for _, r := range rules {
		if !limitRuleAppliesToAgent(r, agent) {
			continue
		}
		if r.Structured {
			if !matchesStructuredQuotaPhrase(lower, r.Substring) {
				continue
			}
		} else if !strings.Contains(lower, r.Substring) {
			continue
		}
		return LimitClassification{
			Kind:        r.Kind,
			Agent:       agent,
			ResetAt:     ParseResetTime(diagnostics),
			CooldownFor: ParseResetDuration(diagnostics),
			Message:     errMsg,
			SignIn:      r.SignIn,
		}
	}
	return LimitClassification{Kind: LimitKindNone, Agent: agent, Message: errMsg}
}

var quotaQualifiers = map[string]struct{}{
	"agent": {}, "provider": {}, "api": {}, "model": {}, "account": {},
	"billing": {}, "token": {}, "request": {}, "rate": {}, "usage": {},
	"daily": {}, "monthly": {}, "your": {}, "402": {}, "403": {}, "429": {},
	"codex": {}, "claude": {}, "claude-code": {}, "gemini": {}, "droid": {},
	"openai": {}, "anthropic": {}, "google": {}, "bedrock": {}, "vertex": {},
	"copilot": {}, "cursor": {}, "opencode": {}, "pi": {}, "omp": {},
	"grok": {}, "test": {},
}

var quotaJSONErrorKeys = map[string]struct{}{
	"error": {}, "message": {}, "detail": {}, "details": {},
	"reason": {}, "status": {}, "code": {}, "type": {},
}

var quotaWrapperHeads = map[string]struct{}{
	"agent": {}, "stderr": {}, "stream": {}, "error": {}, "errors": {},
	"fatal": {}, "warning": {}, "detail": {}, "details": {}, "status": {},
	"code": {}, "reason": {}, "message": {}, "api": {}, "provider": {},
	"model": {}, "failed": {}, "failure": {}, "402": {}, "403": {}, "429": {},
}

func matchesStructuredQuotaPhrase(lower, phrase string) bool {
	for line := range strings.SplitSeq(lower, "\n") {
		search := line
		offset := 0
		for {
			idx := strings.Index(search, phrase)
			if idx < 0 {
				break
			}
			absIdx := offset + idx
			endIdx := absIdx + len(phrase)
			if isPhraseWordBoundary(line, absIdx, endIdx) &&
				hasStructuredQuotaPrefix(line[:absIdx], phrase) {
				return true
			}
			offset = absIdx + len(phrase)
			search = line[offset:]
		}
	}
	return false
}

func isPhraseWordBoundary(line string, start, end int) bool {
	isWord := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
	}
	if start > 0 && isWord(line[start-1]) {
		return false
	}
	if end < len(line) && isWord(line[end]) {
		return false
	}
	return true
}

func hasStructuredQuotaPrefix(prefix, phrase string) bool {
	trimmed := strings.TrimRight(prefix, " \t")
	if trimmed == "" {
		return true
	}
	if phrase == "exhausted your capacity" {
		for _, pronoun := range []string{"you have", "you've"} {
			if strings.HasSuffix(trimmed, pronoun) {
				before := trimmed[:len(trimmed)-len(pronoun)]
				if before == "" || !isASCIIAlphaNum(before[len(before)-1]) {
					if hasStructuredQuotaPrefix(before, "") {
						return true
					}
				}
			}
		}
	}
	if hasQuotaJSONErrorKey(trimmed) || hasQuotaDiagnosticColonPrefix(trimmed) {
		return true
	}
	if strings.HasSuffix(trimmed, "·") {
		return true
	}
	// Allow up to two provider/status qualifier words (e.g. "agent test quota
	// exhausted", "HTTP 429 quota exceeded") when they start the line or
	// immediately follow a recognized diagnostic wrapper or JSON error key.
	rest := trimmed
	matchedWord := false
	for range 2 {
		wordStart := len(rest)
		for wordStart > 0 {
			b := rest[wordStart-1]
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' {
				wordStart--
			} else {
				break
			}
		}
		word := rest[wordStart:]
		if _, ok := quotaQualifiers[word]; !ok {
			if word != "http" && word != "status" {
				break
			}
		}
		matchedWord = true
		rest = strings.TrimRight(rest[:wordStart], " \t")
		if rest == "" || hasQuotaJSONErrorKey(rest) || hasQuotaDiagnosticColonPrefix(rest) {
			return true
		}
	}
	return matchedWord && rest == ""
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func hasQuotaJSONErrorKey(trimmed string) bool {
	if !strings.HasSuffix(trimmed, `"`) {
		return false
	}
	beforeQuote := strings.TrimRight(trimmed[:len(trimmed)-1], " \t")
	if !strings.HasSuffix(beforeQuote, ":") {
		return false
	}
	beforeColon := strings.TrimRight(beforeQuote[:len(beforeQuote)-1], " \t")
	if !strings.HasSuffix(beforeColon, `"`) {
		return false
	}
	keyEnd := len(beforeColon) - 1
	keyStart := strings.LastIndexByte(beforeColon[:keyEnd], '"')
	if keyStart < 0 {
		return false
	}
	_, ok := quotaJSONErrorKeys[beforeColon[keyStart+1:keyEnd]]
	return ok
}

func hasQuotaDiagnosticColonPrefix(trimmed string) bool {
	if !strings.HasSuffix(trimmed, ":") {
		return false
	}
	head := strings.TrimRight(trimmed[:len(trimmed)-1], " \t")
	if head == "" {
		return false
	}
	wordStart := len(head)
	for wordStart > 0 {
		b := head[wordStart-1]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' {
			wordStart--
		} else {
			break
		}
	}
	lastWord := head[wordStart:]
	_, ok := quotaWrapperHeads[lastWord]
	return ok
}

func limitRuleAppliesToAgent(r limitRule, agent string) bool {
	for _, a := range r.Agents {
		if a == "*" || a == agent {
			return true
		}
	}
	return false
}
