package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSessionContextOptIn(t *testing.T) {
	global := &Config{}
	repo := &RepoConfig{SessionContext: SessionContextConfig{Mode: "on"}}
	require.False(t, SessionContextEnabled(repo, global))
	global.SessionContext.Mode = "on"
	require.True(t, SessionContextEnabled(repo, global))
	repo.SessionContext.Mode = "off"
	require.False(t, SessionContextEnabled(repo, global))
}
