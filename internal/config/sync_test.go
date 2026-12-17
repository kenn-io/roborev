package config

import (
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNamedSyncConfig(t *testing.T) {
	t.Parallel()
	var cfg Config
	_, err := toml.Decode(`
[sync]
enabled = true
[sync.targets.one]
postgres_url = "postgres://example.test/one"
repos = ["https://example.test/org/project", "local://project"]
[sync.targets.two]
postgres_url = "postgres://example.test/two"
repos = ["custom-id"]
`, &cfg)
	require.NoError(t, err)
	c := cfg.Sync
	require.NoError(t, c.ValidateTargets())
	a := assert.New(t)
	a.True(IsSensitiveKey("sync.targets"))
	a.Empty(c.Validate())
	a.Equal("one", c.TargetFor("git@example.test:org/project.git"))
	a.Equal("one", c.TargetFor("local://project"))
	a.Equal("two", c.TargetFor("custom-id"))
	c.Targets["two"] = SyncTarget{PostgresURL: "postgres://example.test/two", Repos: []string{" custom-id "}}
	require.NoError(t, c.ValidateTargets())
	a.Equal("two", c.TargetFor("custom-id"))
	a.Empty(c.TargetFor("unknown"))
	a.Equal("postgres://example.test/two", c.ForTarget("two").PostgresURL)
	c.PostgresURL = "postgres://example.test/legacy"
	require.Error(t, c.ValidateTargets())
	a.NotEmpty(applyDaemonSections(&Config{Sync: c}))
	c.PostgresURL = ""
	for _, target := range []SyncTarget{
		{Repos: []string{"one"}},
		{PostgresURL: "url"},
		{PostgresURL: "url", Repos: []string{" "}},
		{PostgresURL: "url", Repos: []string{"custom-id"}},
		{PostgresURL: "url", Repos: []string{"a", "a"}},
		{PostgresURL: "url", Repos: []string{"git@example.test:org/project.git"}},
	} {
		c.Targets["three"] = target
		require.Error(t, c.ValidateTargets())
	}
	a.Empty(c.TargetFor("https://example.test/org/project"))
	delete(c.Targets, "three")
	c.Targets["bad.name"] = SyncTarget{PostgresURL: "url", Repos: []string{"other"}}
	require.Error(t, c.ValidateTargets())
	require.NoError(t, SyncConfig{PostgresURL: "url"}.ValidateTargets())
}
