package main

import (
	"bytes"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A blank value, as from an unset shell variable, must not be read as if the
// option were left off.
func TestBlankOptionsAreRefused(t *testing.T) {
	var calls atomic.Int32
	count := func(http.ResponseWriter, *http.Request) { calls.Add(1) }
	routes := map[string]http.HandlerFunc{}
	for _, path := range []string{
		"/api/cost", "/api/summary", "/api/jobs", "/api/search",
		"/api/stream/events", "/api/enqueue", "/api/experiments/example/report",
	} {
		routes[path] = count
	}
	NewMockDaemon(t, MockRefineHooks{Routes: routes})

	for _, tc := range []struct {
		args []string
		flag string
	}{
		{[]string{"cost"}, "repo"},
		{[]string{"cost"}, "branch"},
		{[]string{"cost"}, "since"},
		{[]string{"summary"}, "since"},
		{[]string{"report", "experiment", "example"}, "since"},
		{[]string{"report", "experiment", "example"}, "until"},
		{[]string{"summary"}, "repo"},
		{[]string{"summary"}, "branch"},
		{[]string{"insights"}, "repo"},
		{[]string{"insights"}, "branch"},
		{[]string{"insights"}, "since"},
		{[]string{"list"}, "repo"},
		{[]string{"list", "--all-branches"}, "branch"},
		{[]string{"list"}, "analysis-type"},
		{[]string{"list"}, "file"},
		{[]string{"search", "query"}, "repo"},
		{[]string{"search", "query"}, "branch"},
		{[]string{"search", "query"}, "since"},
		{[]string{"search", "query"}, "verdict"},
		{[]string{"stream"}, "repo"},
		{[]string{"fix", "--all-branches"}, "branch"},
		{[]string{"fix"}, "min-severity"},
		{[]string{"refine"}, "branch"},
		{[]string{"refine"}, "since"},
		{[]string{"refine"}, "min-severity"},
		{[]string{"compact", "--all-branches"}, "branch"},
		{[]string{"review"}, "repo"},
		{[]string{"review"}, "sha"},
		{[]string{"review"}, "branch"},
		{[]string{"review"}, "since"},
		{[]string{"review", "--branch"}, "base"},
		{[]string{"analyze", "refactor", "--branch"}, "base"},
		{[]string{"analyze", "refactor", "file.go"}, "branch"},
		{[]string{"tui"}, "repo"},
		{[]string{"tui"}, "branch"},
		{[]string{"check-agents"}, "agent"},
		{[]string{"mcp", "install"}, "agent"},
		{[]string{"legacy-reviews", "convert"}, "db"},
		{[]string{"legacy-reviews", "convert"}, "postgres-url"},
		{[]string{"review"}, "min-severity"},
		{[]string{"wait"}, "sha"},
		{[]string{"doctor"}, "repo"},
		{[]string{"ci", "review"}, "ref"},
		{[]string{"ci", "review"}, "gh-repo"},
		{[]string{"ci", "review"}, "gl-repo"},
		{[]string{"ci", "review"}, "gl-host"},
		{[]string{"ci", "review"}, "agent"},
		{[]string{"ci", "review"}, "review-types"},
		{[]string{"ci", "review"}, "min-severity"},
		{[]string{"agent", "setup"}, "agent"},
		{[]string{"cost"}, "server"},
	} {
		flag := "--" + tc.flag
		blanks := []string{flag + "=", flag + "= "}
		if tc.args[0] == "ci" && (tc.flag == "agent" || tc.flag == "review-types") {
			blanks = append(blanks, flag+"=,", flag+"=codex, ")
		}
		for _, blank := range blanks {
			args := append(append([]string{}, tc.args...), blank)
			var out, diagnostics bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(&diagnostics)

			code := executeCLI(root, args)

			assert.Equal(t, 4, code, "%q", args)
			assert.Contains(t, diagnostics.String(), "invalid "+flag+": blank value", "%q", args)
			assert.Empty(t, out.String(), "%q", args)
		}
	}
	assert.Zero(t, calls.Load(), "blank value reached the daemon")
}
