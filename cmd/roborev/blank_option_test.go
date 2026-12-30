package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/testutil"
)

// A blank value, as from an unset shell variable, must not be read as if the
// option were left off.
func TestBlankOptionsAreRefused(t *testing.T) {
	// Keep a command that gets past its check away from the real repository
	// and daemon.
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
	t.Chdir(testutil.NewTestRepo(t).Root)
	clitest.IsolateCLIErrorGlobals(t)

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
		{[]string{"mcp", "install", "--agent", "codex"}, "config"},
		{[]string{"init", "gh-action"}, "agent"},
		{[]string{"init", "gh-action", "--force"}, "output"},
		{[]string{"analyze", "refactor", "--branch", "--fix"}, "base"},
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

	for _, list := range []string{",", ", "} {
		code, _, diagnostics := executeCLISearch("init", "gh-action", "--agent", list)

		assert.Equal(t, 4, code, "%q", list)
		assert.Contains(t, diagnostics, "invalid --agent: blank value", "%q", list)
	}

	// Without --fix, nothing is edited, so a blank base is still auto-detected.
	_, _, diagnostics := executeCLISearch("analyze", "refactor", "--branch", "--base=")

	assert.NotContains(t, diagnostics, "invalid --base")
}
