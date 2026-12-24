package cli

import (
	"fmt"
	"strings"
	"unicode"

	xansi "github.com/charmbracelet/x/ansi"
)

func Plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Truncate truncates s to maxLen characters, adding "..." if truncated.
// It operates on Unicode runes to avoid cutting multi-byte characters.
func Truncate(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

// ResolveReasoning returns the effective reasoning value, applying
// the --fast shorthand only when --reasoning wasn't explicitly set.
func ResolveReasoning(reasoning string, fast bool, reasoningExplicitlySet bool) string {
	if fast && !reasoningExplicitlySet {
		return "fast"
	}
	return reasoning
}

func SanitizeExcerpt(value string) string {
	return sanitizeText(value, true)
}

func SanitizeLine(value string) string {
	return sanitizeText(value, false)
}

func sanitizeText(value string, preserveLayout bool) string {
	value = xansi.Strip(value)
	return strings.Map(func(r rune) rune {
		if !unicode.IsControl(r) {
			return r
		}
		if preserveLayout && (r == '\n' || r == '\t') {
			return r
		}
		return -1
	}, value)
}
