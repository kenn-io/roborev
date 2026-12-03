package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTrackedIdentityMatches(t *testing.T) {
	for _, tc := range []struct {
		old, current string
		want         bool
	}{
		{"git@example.com:team/project.git", "https://example.com/team/project.git", true},
		{"https://example.com/team/project.git", "ssh://git@example.com/team/project.git", true},
		{"ssh://git@example.com:22/team/project.git", "https://example.com/team/project.git", true},
		{"https://example.com/team/project.git", "ssh://git@example.com:22/team/project.git", true},
		{"ssh://git@example.com:2222/team/project.git", "https://example.com/team/project.git", false},
		{"ssh://git@example.com:22/team/project.git", "ssh://git@example.com/team/project.git", false},
		{"ssh://git@example.com:22/team/project.git", "https://other.example.com/team/project.git", false},
		{"example.com:team/project.git", "https://example.com/team/project.git", true},
		{"https://example.com/team/project.git", "example.com:team/project.git", true},
		{"http://example.com/team/project.git", "https://example.com/team/project.git", false},
		{"alice@example.com:team/project.git", "https://example.com/team/project.git", true},
		{"https://example.com/team/project.git", "alice@example.com:team/project.git", true},
		{"/src/alice@example.com:team/project.git", "https://example.com/team/project.git", false},
		{"@example.com:team/project.git", "https://example.com/team/project.git", false},
		{"git@example.com:/team/project.git", "https://example.com/team/project.git", false},
		{"example.com:/team/project.git", "https://example.com/team/project.git", false},
		{"git@example.com:team/project.git", "ssh://git@example.com/team/project.git", false},
		{"git@example.com:team/project.git", "https://example.com/team/other.git", false},
		{"git@alias.example:team/project.git", "https://example.com/team/project.git", false},
		{"local:///repo", "https://example.com/team/project.git", false},
		{"custom-id", "custom-id", true},
	} {
		assert.Equal(t, tc.want, TrackedIdentityMatches(tc.old, tc.current), "%s -> %s", tc.old, tc.current)
	}
}

func TestRemoteIdentityDisplay(t *testing.T) {
	assert.Equal(t, "example.com/team/project", RemoteIdentity("git@example.com:team/project.git"))
	assert.Equal(t, "example.com/team/project", RemoteIdentity("example.com:team/project.git"))
	assert.Empty(t, RemoteIdentity("/src/user@example.com:project"))
}
