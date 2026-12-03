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
		{"git@[2001:db8::1]:team/project.git", "https://[2001:db8::1]/team/project.git", true},
		{"https://[2001:db8::1]/team/project.git", "git@[2001:db8::1]:team/project.git", true},
		{"git@[2001:db8::1]:/team/project.git", "https://[2001:db8::1]/team/project.git", false},
		{"git@[2001:db8::1]:team/other.git", "https://[2001:db8::1]/team/project.git", false},
		{"https://example.com/team/project.git", "ssh://git@example.com/team/project.git", true},
		{"ssh://git@example.com:22/team/project.git", "https://example.com/team/project.git", true},
		{"https://example.com:443/team/project.git", "git@example.com:team/project.git", true},
		{"ssh://git@example.com:22/team/project.git", "https://example.com:443/team/project.git", true},
		{"git@example.com:team/project.git", "https://example.com:8443/team/project.git", false},
		{"ssh://git@example.com:2222/team/project.git", "https://example.com/team/project.git", false},
		{"ssh://git@example.com:22/team/project.git", "ssh://git@example.com/team/project.git", false},
		{"ssh://git@example.com:22/team/project.git", "https://other.example.com/team/project.git", false},
		{"example.com:team/project.git", "https://example.com/team/project.git", true},
		{"example.com:team/project@2.git", "https://example.com/team/project@2.git", true},
		{"https://example.com/team/project@2.git", "example.com:team/project@2.git", true},
		{"[2001:db8::1]:team/project@2.git", "https://[2001:db8::1]/team/project@2.git", true},
		{"git@[2001:db8::1]:team/project@2.git", "https://[2001:db8::1]/team/project@2.git", true},
		{"http://example.com/team/project.git", "https://example.com/team/project.git", false},
		{"alice@example.com:team/project.git", "https://example.com/team/project.git", true},
		{"/src/alice@example.com:team/project.git", "https://example.com/team/project.git", false},
		{"@example.com:team/project.git", "https://example.com/team/project.git", false},
		{"git@example.com:/team/project.git", "https://example.com/team/project.git", false},
		{"git@example.com:team/project.git", "ssh://git@example.com/team/project.git", false},
		{"git@example.com:team/project.git", "https://example.com/team/other.git", false},
		{"local:///repo", "https://example.com/team/project.git", false},
	} {
		assert.Equal(t, tc.want, TrackedIdentityMatches(tc.old, tc.current), "%s -> %s", tc.old, tc.current)
	}
}

func TestSameRemoteIdentity(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"git@example.com:team/project.git", "https://example.com/team/project.git", true},
		{"https://EXAMPLE.com/team/project", "https://example.com/team/project.git", true},
		{"git@Example.com:team/project", "git@example.com:team/project.git", true},
		{"alice@example.com:team/project", "bob@example.com:team/project.git", false},
		{"example.com:team/project", "git@example.com:team/project.git", false},
		{"alice@example.com:team/project", "alice@EXAMPLE.com:team/project.git", true},
		{"ssh://alice@example.com/team/project", "ssh://bob@example.com/team/project.git", true},
		{"ssh://git@example.com:22/team/project.git", "ssh://example.com/team/project", true},
		{"https://example.com/team/Project", "https://example.com/team/project", false},
		{"https://other.example.com/team/project", "https://example.com/team/project", false},
		{"ssh://example.com/team/project", "git@example.com:team/project", false},
		{"git@example.com:/team/project", "git@example.com:/team/project.git", false},
		{"git@example.com:/team/project", "https://example.com/team/project", false},
		{"http://example.com/team/project", "https://example.com/team/project", false},
		{"ssh://example.com:2222/team/project", "https://example.com/team/project", false},
		{"local://example.com/team/project", "local://example.com/team/project", false},
		{"project", "project", false},
	} {
		assert.Equal(t, tc.want, SameRemoteIdentity(tc.a, tc.b), "%s -> %s", tc.a, tc.b)
		assert.Equal(t, tc.want, SameRemoteIdentity(tc.b, tc.a), "%s -> %s", tc.b, tc.a)
	}
}
