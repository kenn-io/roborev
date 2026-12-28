package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTruncateString(t *testing.T) {
	tests := []struct {
		s      string
		maxLen int
		want   string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello world", 8, "hello..."},
		{"hello world", 5, "he..."},
		{"hi", 3, "hi"},
		{"hello", 3, "hel"},
		{"", 10, ""},
		// Edge cases for maxLen <= 0
		{"hello", 0, ""},
		{"hello", -1, ""},
		// Unicode handling: ensure multi-byte characters aren't split
		{"こんにちは世界", 5, "こん..."},          // Japanese: maxLen=5, output is 2 chars + "..." = 5 runes
		{"こんにちは", 10, "こんにちは"},           // Japanese: fits within limit
		{"Hello 世界!", 8, "Hello..."},     // Mixed ASCII and Unicode
		{"🎉🎊🎁🎄🎅", 3, "🎉🎊🎁"},              // Emoji: exactly 3 runes
		{"🎉🎊🎁🎄🎅", 4, "🎉..."},             // Emoji: truncate with ellipsis
		{"cafe\u0301 noir", 7, "caf..."}, // Accent stays with its letter
	}

	for _, tt := range tests {
		got := Truncate(tt.s, tt.maxLen)
		assert.Equal(t, tt.want, got)
	}
}

func TestResolveReasoningWithFast(t *testing.T) {
	tests := []struct {
		name                   string
		reasoning              string
		fast                   bool
		reasoningExplicitlySet bool
		want                   string
	}{
		{"fast flag sets reasoning to fast", "", true, false, "fast"},
		{"explicit reasoning takes precedence over fast", "thorough", true, true, "thorough"},
		{"no fast flag preserves reasoning", "standard", false, true, "standard"},
		{"no flags returns empty", "", false, false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveReasoning(tt.reasoning, tt.fast, tt.reasoningExplicitlySet)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSplitTrimmed(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"a,b,c", []string{"a", "b", "c"}},
		{"a, b , c", []string{"a", "b", "c"}},
		{"single", []string{"single"}},
		{" , , ", nil},
	}
	for _, tt := range tests {
		got := SplitTrimmed(tt.in)
		assert.Len(t, tt.want, len(got))
		for i := range got {
			assert.Equal(t, got[i], tt.want[i])
		}
	}
}
