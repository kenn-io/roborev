package daemonapi

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellEscape(t *testing.T) {
	var tests []struct {
		in   string
		want string
	}
	if runtime.GOOS == "windows" {
		tests = []struct {
			in   string
			want string
		}{
			{"hello", "'hello'"},
			{"", "''"},
			{"it's", "'it''s'"},
			{"a;b", "'a;b'"},
			{`say "hi"`, `'say "hi"'`},
			{"%PATH%", "'%PATH%'"},
		}
	} else {
		tests = []struct {
			in   string
			want string
		}{
			{"hello", "'hello'"},
			{"", "''"},
			{"it's", "'it'\"'\"'s'"},
			{"a;b", "'a;b'"},
		}
	}
	for _, tt := range tests {
		got := ShellEscape(tt.in)
		assert.Equal(t, tt.want, got, "ShellEscape(%q) = %q, want %q", tt.in, got, tt.want)
	}

	// Verify injection payloads are properly enclosed in quotes on all platforms
	injections := []string{
		"'; rm -rf /",
		"`rm -rf /`",
		"$(cat /etc/passwd)",
		"a; echo pwned",
	}
	for _, payload := range injections {
		got := ShellEscape(payload)
		require.GreaterOrEqual(t, len(got), 2, "ShellEscape(%q) too short: %q", payload, got)
		assert.False(t, got[0] != '\'' || got[len(got)-1] != '\'', "ShellEscape(%q) not single-quoted: %q", payload, got)
	}
}
