package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/testutil"
)

// A blank value, as from an unset shell variable, must not be read as if the
// option were left off.
func TestBlankOptionsAreRefused(t *testing.T) {
	// Keep a command that gets past its check away from the real repository
	// and daemon.
	NewMockDaemon(t, MockRefineHooks{})
	t.Chdir(testutil.NewTestRepo(t).Root)
	isolateCLIErrorGlobals(t)

	for _, tc := range []struct {
		args []string
		flag string
	}{
		{[]string{"insights"}, "branch"},
		{[]string{"insights"}, "since"},
		{[]string{"fix"}, "min-severity"},
		{[]string{"refine"}, "branch"},
		{[]string{"refine"}, "since"},
		{[]string{"refine"}, "min-severity"},
		{[]string{"refine", "--plan-only"}, "min-severity"},
		{[]string{"mcp", "install"}, "agent"},
		{[]string{"legacy-reviews", "convert"}, "db"},
		{[]string{"legacy-reviews", "convert"}, "postgres-url"},
		{[]string{"ci", "review"}, "agent"},
		{[]string{"ci", "review"}, "review-types"},
		{[]string{"ci", "review"}, "min-severity"},
		{[]string{"agent", "setup"}, "agent"},
	} {
		flag := "--" + tc.flag
		for _, blank := range []string{flag + "=", flag + "= "} {
			args := append(append([]string{}, tc.args...), blank)

			code, out, diagnostics := executeCLISearch(args...)

			assert.Equal(t, 4, code, "%q", args)
			assert.Contains(t, diagnostics, "invalid "+flag+": blank value", "%q", args)
			assert.Empty(t, out, "%q", args)
		}
	}
}
