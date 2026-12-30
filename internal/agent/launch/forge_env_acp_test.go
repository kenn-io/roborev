package launch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRemovedEnvKeysReportsNamesOnly(t *testing.T) {
	assert := assert.New(t)

	before := []string{
		"PATH=/bin",
		"GITLAB_TOKEN=glpat-secret",
		"GH_TOKEN=gh-secret",
	}
	removed := removedEnvKeys(before, StripUntrustedEnv(before))

	assert.ElementsMatch([]string{"GITLAB_TOKEN", "GH_TOKEN"}, removed)
	// Values must never appear in something destined for a log line.
	for _, entry := range removed {
		assert.NotContains(entry, "secret")
		assert.NotContains(entry, "=")
	}
}

func TestRemovedEnvKeysEmptyWhenNothingStripped(t *testing.T) {
	before := []string{"PATH=/bin", "HOME=/root"}
	assert.Empty(t, removedEnvKeys(before, StripUntrustedEnv(before)))
}

func TestStripUntrustedEnvLoggedStripsAndReturns(t *testing.T) {
	assert := assert.New(t)

	env := []string{"PATH=/bin", "GITLAB_TOKEN=glpat-secret"}
	got := StripUntrustedEnvLogged(env, "test site")

	assert.Equal([]string{"PATH=/bin"}, got)
	// The input slice must not be mutated: callers pass cmd.Environ() and
	// still hold it.
	assert.Contains(strings.Join(env, " "), "GITLAB_TOKEN=glpat-secret")
}
