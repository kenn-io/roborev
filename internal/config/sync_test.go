package config

import (
	"errors"
	"path/filepath"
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
	a.Equal("one", c.TargetFor("git@example.test:org/project.git", "remote"))
	a.Empty(c.TargetFor("git@example.test:org/project.git", "explicit"))
	a.Equal("one", c.TargetFor("https://example.test/org/project", "explicit"))
	a.Equal("one", c.TargetFor("local://project", "local"))
	a.Equal("two", c.TargetFor("custom-id", "explicit"))
	c.Targets["two"] = SyncTarget{PostgresURL: "postgres://example.test/two", Repos: []string{" custom-id "}}
	require.NoError(t, c.ValidateTargets())
	a.Equal("two", c.TargetFor("custom-id", "explicit"))
	a.Empty(c.TargetFor("unknown", "explicit"))
	a.Equal("postgres://example.test/two", c.ForTarget("two").PostgresURL)
	c.PostgresURL = "postgres://example.test/legacy"
	require.Error(t, c.ValidateTargets())
	require.ErrorContains(t, errors.Join(applyDaemonSections(&Config{Sync: c})...), "[sync]: postgres_url and named targets cannot be used together")
	c.PostgresURL = ""
	for _, tc := range []struct {
		target SyncTarget
		want   string
	}{
		{SyncTarget{Repos: []string{"one"}}, "requires postgres_url and a nonempty repos list"},
		{SyncTarget{PostgresURL: "url"}, "requires postgres_url and a nonempty repos list"},
		{SyncTarget{PostgresURL: "url", Repos: []string{" "}}, "empty repository identity"},
		{SyncTarget{PostgresURL: "url", Repos: []string{"custom-id"}}, "targets.three and targets.two"},
		{SyncTarget{PostgresURL: "url", Repos: []string{"a", "a"}}, "targets.three and targets.three"},
		{SyncTarget{PostgresURL: "url", Repos: []string{"git@example.test:org/project.git"}}, "targets.one and targets.three"},
	} {
		c.Targets["three"] = tc.target
		require.ErrorContains(t, c.ValidateTargets(), tc.want)
	}
	c.Targets["three"] = SyncTarget{PostgresURL: "url", Repos: []string{"git@example.test:org/project.git"}}
	a.Empty(c.TargetFor("https://example.test/org/project", "remote"))
	delete(c.Targets, "three")
	c.Targets["bad.name"] = SyncTarget{PostgresURL: "url", Repos: []string{"other"}}
	require.Error(t, c.ValidateTargets())
	require.NoError(t, SyncConfig{PostgresURL: "url"}.ValidateTargets())
}

func TestPullReposValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, settings := range []string{
		`pull_repos = ["ok", "  "]`,
		`pull_repos = []
[sync.targets.one]
postgres_url = "postgres://example.test/one"
repos = ["project"]`,
	} {
		writeTestFile(t, dir, "config.toml", "[sync]\nenabled = true\n"+settings)
		_, err := LoadGlobalFrom(filepath.Join(dir, "config.toml"))
		assert.ErrorContains(t, err, "pull_repos")
	}
}

func TestPullReposConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	load := func(settings string) []string {
		t.Helper()
		writeTestFile(t, dir, "config.toml", "[sync]\npostgres_url = 'postgres://example.test/hub'\n"+settings)
		cfg, err := LoadGlobalFrom(filepath.Join(dir, "config.toml"))
		require.NoError(t, err)
		return cfg.Sync.PullRepos
	}
	assert := assert.New(t)
	assert.Nil(load(""))
	assert.Equal([]string{}, load("pull_repos = []"))
	repos := load(`pull_repos = ["git@example.test:team/service.git", " project "]`)
	assert.Equal([]string{"git@example.test:team/service.git", " project "}, repos)
	assert.True(IdentityListed(repos, "project"))
	assert.True(IdentityListed(repos, "https://example.test/team/service"))
	assert.False(IdentityListed(repos, "other@example.test:team/service.git"))
}

func TestPullReposSaveGlobalRoundTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		repos []string
		named bool
	}{
		{name: "nil"},
		{name: "empty", repos: []string{}},
		{name: "list", repos: []string{"git@example.test:team/project.git"}},
		{name: "named", named: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Sync.PullRepos = tc.repos
			if tc.named {
				cfg.Sync.Targets = map[string]SyncTarget{"hub": {PostgresURL: "postgres://example.test/hub", Repos: []string{"project"}}}
			}
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, SaveGlobalTo(path, cfg))
			loaded, err := LoadGlobalFrom(path)
			require.NoError(t, err)
			assert.Equal(t, tc.repos, loaded.Sync.PullRepos)
		})
	}
}
