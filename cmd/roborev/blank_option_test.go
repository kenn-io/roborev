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
		{[]string{"fix"}, "branch"},
		{[]string{"fix"}, "min-severity"},
		{[]string{"compact"}, "branch"},
		{[]string{"refine"}, "branch"},
		{[]string{"refine"}, "since"},
		{[]string{"refine"}, "min-severity"},
		{[]string{"refine", "--plan-only"}, "min-severity"},
		{[]string{"mcp", "install"}, "agent"},
		{[]string{"legacy-reviews", "convert"}, "db"},
		{[]string{"legacy-reviews", "convert"}, "postgres-url"},
		{[]string{"ci", "review"}, "ref"},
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

func TestBlankBranchConflictsWithAllBranches(t *testing.T) {
	NewMockDaemon(t, MockRefineHooks{})
	t.Chdir(testutil.NewTestRepo(t).Root)
	isolateCLIErrorGlobals(t)

	for _, command := range []string{"fix", "compact"} {
		code, _, diagnostics := executeCLISearch(command, "--all-branches", "--branch=")

		assert.Equal(t, 2, code, command)
		assert.Contains(t, diagnostics, "mutually exclusive", command)
	}
}

// A command that only reports keeps taking a blank value.
func TestBlankOptionsPassOnPreviews(t *testing.T) {
	NewMockDaemon(t, MockRefineHooks{})
	t.Chdir(testutil.NewTestRepo(t).Root)
	t.Setenv("HOME", t.TempDir())
	isolateCLIErrorGlobals(t)

	for _, args := range [][]string{
		{"fix", "--list", "--branch="},
		{"fix", "--list", "--min-severity="},
		{"compact", "--dry-run", "--branch="},
		{"refine", "--list", "--branch="},
		{"refine", "--list", "--since="},
		{"refine", "--list", "--min-severity="},
		{"agent", "setup", "--print", "--agent="},
		{"agent", "setup", "--check", "--agent="},
		{"mcp", "install", "--dry-run", "--agent="},
		{"legacy-reviews", "export", "--db="},
		{"legacy-reviews", "export", "--postgres-url="},
		{"legacy-reviews", "convert", "--dry-run", "--db="},
		{"legacy-reviews", "convert", "--dry-run", "--postgres-url="},
	} {
		_, _, diagnostics := executeCLISearch(args...)

		assert.NotContains(t, diagnostics, "blank value", "%q", args)
	}
}
