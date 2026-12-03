package config

import (
	"github.com/stretchr/testify/assert"
	"testing"
)

func TestTrackedIdentityMatches(t *testing.T) {
	for _, tc := range []struct {
		old, source, current, currentSource string
		want                                bool
	}{
		{"git@example.com:team/project.git", "remote", "https://example.com/team/project.git", "remote", true},
		{"https://example.com/team/project.git", "remote", "ssh://git@example.com/team/project.git", "remote", true},
		{"git@example.com:team/project.git", "", "https://example.com/team/project.git", "remote", false},
		{"git@example.com:team/project.git", "id_file", "https://example.com/team/project.git", "remote", false},
		{"alice@example.com:team/project.git", "remote", "https://example.com/team/project.git", "remote", false},
		{"git@example.com:/team/project.git", "remote", "https://example.com/team/project.git", "remote", false},
		{"git@example.com:team/project.git", "remote", "ssh://git@example.com/team/project.git", "remote", false},
		{"git@example.com:team/project.git", "remote", "https://example.com/team/other.git", "remote", false},
		{"git@example.com:team/project.git", "", "git@example.com:team/project.git", "remote", true},
	} {
		assert.Equal(t, tc.want, TrackedIdentityMatches(tc.old, tc.source, tc.current, tc.currentSource), "%s -> %s", tc.old, tc.current)
	}
}

func TestRemoteIdentityDisplay(t *testing.T) {
	assert.Equal(t, "example.com/team/project", RemoteIdentity("git@example.com:team/project.git"))
	assert.Empty(t, RemoteIdentity("/src/user@example.com:project"))
	assert.Equal(t, "https://example.com/team/project", DisplayRemote("https://user:secret@example.com/team/project"))
	assert.Equal(t, "https://bad%zz", DisplayRemote("https://user:secret@bad%zz"))
	assert.Equal(t, "local:///src/user@example.com", DisplayRemote("local:///src/user@example.com"))
}
