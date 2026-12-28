package cli

import (
	"errors"
	"fmt"
	"strings"
	"syscall"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/internal/streamfmt"
)

func Plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Truncate truncates s to maxLen characters, adding "..." if truncated.
// It keeps each character whole.
func Truncate(s string, maxLen int) string {
	head := textcut.PrefixRunes(s, maxLen)
	if head == s || maxLen <= 3 {
		return head
	}
	return textcut.PrefixRunes(s, maxLen-3) + "..."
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
	return streamfmt.SanitizeBlock(value)
}

func SanitizeLine(value string) string {
	return streamfmt.SanitizeCell(value)
}

// IsBrokenPipe returns true if err is a broken pipe (EPIPE) error,
// which happens when output is piped to tools like head that close
// the read end early.
func IsBrokenPipe(err error) bool {
	return err != nil && errors.Is(err, syscall.EPIPE)
}

func SplitTrimmed(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
