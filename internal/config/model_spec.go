package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
)

// ErrInvalidModelSpec indicates a malformed or credential-bearing model or
// proxy URL specification.
var ErrInvalidModelSpec = errors.New("invalid model spec")

func hasHTTPPrefix(s string) bool {
	return (len(s) >= len("http://") && strings.EqualFold(s[:len("http://")], "http://")) ||
		(len(s) >= len("https://") && strings.EqualFold(s[:len("https://")], "https://"))
}

// ParseClaudeModelSpec parses a Claude Code model specification of the form
// "<model>" or "<model>@http(s)://<host>[:port][/path]". All returned errors
// wrap ErrInvalidModelSpec and redact embedded proxy URL credentials.
func ParseClaudeModelSpec(spec string) (model, baseURL string, err error) {
	if strings.HasPrefix(spec, "@") && hasHTTPPrefix(spec[1:]) {
		if err := ValidateProxyURL(spec[1:]); err != nil {
			return "", "", err
		}
		safe := RedactProxyURL(spec[1:])
		return "", "", fmt.Errorf("%w: %q has proxy URL but no model; use '<model>@%s'", ErrInvalidModelSpec, "@"+safe, safe)
	}
	if hasHTTPPrefix(spec) {
		if err := ValidateProxyURL(spec); err != nil {
			return "", "", err
		}
		safe := RedactProxyURL(spec)
		return "", "", fmt.Errorf("%w: %q is a bare proxy URL; use '<model>@%s'", ErrInvalidModelSpec, safe, safe)
	}
	if strings.HasPrefix(spec, "@") {
		return "", "", fmt.Errorf("%w: %q starts with '@'; model name must come before the '@<base_url>' suffix", ErrInvalidModelSpec, RedactProxyURL(spec))
	}
	for i := 1; i < len(spec); i++ {
		if spec[i] != '@' {
			continue
		}
		suffix := spec[i+1:]
		if hasHTTPPrefix(suffix) {
			if err := ValidateProxyURL(suffix); err != nil {
				return "", "", err
			}
			model := spec[:i]
			if strings.Contains(model, "://") {
				return "", "", fmt.Errorf("%w: %q has URL-like substring in model component %q; only one '@<base_url>' suffix is allowed", ErrInvalidModelSpec, RedactProxyURL(spec), RedactProxyURL(model))
			}
			return model, suffix, nil
		}
	}
	if strings.HasSuffix(spec, "@") {
		return "", "", fmt.Errorf("%w: %q has trailing '@' — remove it or append a proxy URL as '<model>@http(s)://<host>'", ErrInvalidModelSpec, RedactProxyURL(spec))
	}
	return spec, "", nil
}

// ValidateModelSpec rejects malformed or credential-bearing proxy URLs in a
// model specification. For Claude Code ("claude" / "claude-code"), full
// model@proxy syntax is validated; for any other (or unspecified) agent, any
// proxy URL or bare HTTP(S) URL is still validated so credentials cannot be
// stored in SQLite. URL schemes are matched case-insensitively.
func ValidateModelSpec(agentName, spec string) error {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	lowerAgent := strings.ToLower(strings.TrimSpace(agentName))
	lowerSpec := strings.ToLower(spec)
	if lowerAgent == "claude" || lowerAgent == "claude-code" ||
		strings.Contains(lowerSpec, "@http://") ||
		strings.Contains(lowerSpec, "@https://") ||
		strings.HasPrefix(lowerSpec, "http://") ||
		strings.HasPrefix(lowerSpec, "https://") {
		_, _, err := ParseClaudeModelSpec(spec)
		return err
	}
	return nil
}

func isURLSchemeStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isURLSchemeChar(b byte) bool {
	return isURLSchemeStart(b) || (b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.'
}

func urlSchemeStart(text string, sep int) (int, bool) {
	if sep == 0 {
		return 0, false
	}
	start := sep
	for start > 0 && isURLSchemeChar(text[start-1]) {
		start--
	}
	if start == sep || !isURLSchemeStart(text[start]) {
		return 0, false
	}
	return start, true
}

// RedactURLCredentials removes embedded userinfo credentials from every
// scheme://... URL inside arbitrary text (such as error messages or logs),
// including malformed passwords containing "/", "?", "#", or "@".
func RedactURLCredentials(text string) string {
	if !strings.Contains(text, "://") || !strings.Contains(text, "@") {
		return text
	}
	var out strings.Builder
	pos := 0
	changed := false
	for pos < len(text) {
		rel := strings.Index(text[pos:], "://")
		if rel < 0 {
			if changed {
				out.WriteString(text[pos:])
			}
			break
		}
		sep := pos + rel
		if _, ok := urlSchemeStart(text, sep); !ok {
			if changed {
				out.WriteString(text[pos : sep+3])
			}
			pos = sep + 3
			continue
		}
		bodyStart := sep + 3
		limit := len(text)
		// Stop before the next scheme:// URL so multiple URLs without
		// separating whitespace are redacted independently.
		for scan := bodyStart; scan < len(text); {
			nextRel := strings.Index(text[scan:], "://")
			if nextRel < 0 {
				break
			}
			nextSep := scan + nextRel
			if nextStart, ok := urlSchemeStart(text, nextSep); ok {
				stopAt := nextStart
				if nextStart > bodyStart && text[nextStart-1] == '@' {
					prefix := text[bodyStart : nextStart-1]
					// Skip a "://"-like sequence inside a password (e.g.
					// https://user:p@ss://word@host) rather than splitting
					// before the real host.
					if strings.Contains(prefix, ":") && !strings.Contains(prefix, "@") {
						scan = nextSep + 3
						continue
					}
					stopAt = nextStart - 1
				}
				limit = stopAt
				break
			}
			scan = nextSep + 3
		}
		end := bodyStart
		for end < limit {
			c := text[end]
			if c <= ' ' || c == 0x7f || c == '"' || c == '\'' || c == '`' {
				break
			}
			if c == '\\' && end+1 < limit {
				switch text[end+1] {
				case '"', '\'', 'n', 'r', 't':
					goto spanDone
				}
			}
			end++
		}
	spanDone:
		span := text[bodyStart:end]
		if _, after, hasAt := strings.CutLast(span, "@"); hasAt {
			if !changed {
				out.Grow(len(text))
				out.WriteString(text[:bodyStart])
				changed = true
			} else {
				out.WriteString(text[pos:bodyStart])
			}
			out.WriteString("REDACTED@")
			out.WriteString(after)
			pos = end
			continue
		}
		if changed {
			out.WriteString(text[pos:end])
		}
		pos = end
	}
	if !changed {
		return text
	}
	return out.String()
}

// RedactProxyURL removes embedded credentials before formatting a URL in error
// messages, including malformed URLs whose passwords contain delimiters such as
// "/", "?", or "#".
func RedactProxyURL(raw string) string {
	if before, rest, ok := strings.Cut(raw, "://"); ok {
		if _, after, hasAt := strings.CutLast(rest, "@"); hasAt {
			return before + "://REDACTED@" + after
		}
	}
	if rest, ok := strings.CutPrefix(raw, "//"); ok {
		if _, after, hasAt := strings.CutLast(rest, "@"); hasAt {
			return "//REDACTED@" + after
		}
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User("REDACTED")
		return u.String()
	}
	return raw
}

// ValidateProxyURL rejects proxy URLs that embed credentials, contain URL
// fragments, lack a host, or use plain http:// with a non-loopback host.
func ValidateProxyURL(raw string) error {
	safe := RedactProxyURL(raw)
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid proxy URL %q", ErrInvalidModelSpec, safe)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: proxy URL %q has no host", ErrInvalidModelSpec, safe)
	}
	if u.User != nil {
		return fmt.Errorf("%w: proxy URL must not embed credentials; set ROBOREV_CLAUDE_PROXY_TOKEN instead", ErrInvalidModelSpec)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%w: proxy URL %q must not contain a fragment", ErrInvalidModelSpec, safe)
	}
	if strings.EqualFold(u.Scheme, "http") && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%w: proxy URL %q uses http:// with a non-loopback host; use https:// or a loopback address", ErrInvalidModelSpec, safe)
	}
	return nil
}

// ValidateConfigMapModelSpecs recursively validates every model-bearing string
// field in a decoded config or experiment map so malformed or credential-bearing
// proxy URLs in unused options cannot be saved.
func ValidateConfigMapModelSpecs(m map[string]any) error {
	return validateModelSpecsInMap(m)
}

func validateModelSpecsInMap(m map[string]any) error {
	if len(m) == 0 {
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(m)) {
		val := m[key]
		if strVal, ok := val.(string); ok {
			if isModelConfigKey(key) {
				if err := ValidateModelSpec(siblingAgentForModelKey(m, key), strVal); err != nil {
					return err
				}
			}
			continue
		}
		if err := validateModelSpecsInValue(val); err != nil {
			return err
		}
	}
	return nil
}

func validateModelSpecsInValue(val any) error {
	switch typed := val.(type) {
	case map[string]any:
		return validateModelSpecsInMap(typed)
	case []map[string]any:
		for _, item := range typed {
			if err := validateModelSpecsInMap(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range typed {
			if err := validateModelSpecsInValue(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func isModelConfigKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	lower := strings.ToLower(trimmed)
	if lower == "model" || strings.HasSuffix(lower, "_model") || strings.Contains(lower, "_model_") {
		return true
	}
	return strings.HasSuffix(trimmed, "Model")
}

func siblingAgentForModelKey(m map[string]any, key string) string {
	var candidates []string
	switch key {
	case "model":
		candidates = []string{"agent"}
	case "Model":
		candidates = []string{"Agent", "agent"}
	case "backup_model":
		candidates = []string{"backup_agent"}
	case "BackupModel":
		candidates = []string{"BackupAgent", "backup_agent"}
	default:
		lower := strings.ToLower(key)
		if replaced := strings.Replace(lower, "_model", "_agent", 1); replaced != lower {
			candidates = []string{replaced}
		}
	}
	for _, candidate := range candidates {
		if agentName, ok := m[candidate].(string); ok && strings.TrimSpace(agentName) != "" {
			return agentName
		}
	}
	return ""
}
