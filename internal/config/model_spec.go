package config

import (
	"errors"
	"fmt"
	"net/url"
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

// RedactProxyURL removes embedded credentials before formatting a proxy URL in
// error messages.
func RedactProxyURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User("REDACTED")
		return u.String()
	}
	if schemeEnd := strings.Index(raw, "://"); schemeEnd >= 0 {
		rest := raw[schemeEnd+3:]
		end := strings.IndexAny(rest, "/?#")
		authority := rest
		if end >= 0 {
			authority = rest[:end]
		}
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			return raw[:schemeEnd+3] + "REDACTED@" + rest[at+1:]
		}
	}
	return raw
}

// ValidateProxyURL rejects proxy URLs that embed credentials, contain URL
// fragments, lack a host, or use plain http:// with a non-loopback host.
func ValidateProxyURL(raw string) error {
	safe := RedactProxyURL(raw)
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			return fmt.Errorf("%w: invalid proxy URL %q: %w", ErrInvalidModelSpec, safe, uerr.Err)
		}
		return fmt.Errorf("%w: invalid proxy URL %q: %w", ErrInvalidModelSpec, safe, err)
	}
	if u.Host == "" {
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
