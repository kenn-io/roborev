package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCICommentPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, global, repo string
		cap                int
		clean              bool
	}{
		{"defaults", "", "", 0, true},
		{"inherit", "comment_max_findings = 2\ncomment_when_clean = false", "", 2, false},
		{"reset", "comment_max_findings = 2\ncomment_when_clean = false", "comment_max_findings = 0\ncomment_when_clean = true", 0, true},
		{"override", "comment_max_findings = 4", "comment_max_findings = 1\ncomment_when_clean = false", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var global Config
			var repo RepoConfig
			_, err := toml.Decode("[ci]\n"+tc.global, &global)
			require.NoError(t, err)
			_, err = toml.Decode("[ci]\n"+tc.repo, &repo)
			require.NoError(t, err)
			assert.Equal(t, tc.cap, ResolveCICommentMaxFindings(&repo, &global))
			assert.Equal(t, tc.clean, ResolveCICommentWhenClean(&repo, &global))
			require.NoError(t, global.Validate())
			require.NoError(t, repo.Validate())
		})
	}
	assert.Equal(t, 0, ResolveCICommentMaxFindings(nil, nil))
	assert.True(t, ResolveCICommentWhenClean(nil, nil))
	var global Config
	var repo RepoConfig
	require.NoError(t, SetConfigValue(&global, "ci.comment_max_findings", "-1"))
	require.ErrorContains(t, global.Validate(), "ci.comment_max_findings")
	require.NoError(t, SetConfigValue(&repo, "ci.comment_max_findings", "-1"))
	require.ErrorContains(t, repo.Validate(), "ci.comment_max_findings")
}

// Invalid daemon publication policy must be rejected at the actual global I/O
// boundaries, while workflow-only clients retain the existing warning behavior.
func TestCICommentPolicyGlobalBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[ci]\ncomment_max_findings = -1\n"), 0o600))
	_, err := LoadGlobalFrom(path)
	require.ErrorContains(t, err, "ci.comment_max_findings")
	client, err := LoadGlobalClientFrom(path)
	require.NoError(t, err)
	require.ErrorContains(t, errors.Join(client.DaemonConfigWarnings()...), "ci.comment_max_findings")

	cfg := DefaultConfig()
	cfg.CI.CommentMaxFindings = 2
	require.NoError(t, SaveGlobalTo(path, cfg))
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg.CI.CommentMaxFindings = -1
	require.ErrorContains(t, SaveGlobalTo(path, cfg), "ci.comment_max_findings")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(original), string(after), "invalid save must not replace the active positive cap")
	for _, cap := range []int{0, 2} {
		cfg.CI.CommentMaxFindings = cap
		require.NoError(t, SaveGlobalTo(path, cfg))
		loaded, err := LoadGlobalFrom(path)
		require.NoError(t, err)
		assert.Equal(t, cap, loaded.CI.CommentMaxFindings)
	}
}

func TestCICommentMinConfidence(t *testing.T) {
	for _, tc := range []struct {
		name, global, repo string
		want               float64
	}{
		{"defaults", "", "", 0},
		{"inherit", "comment_min_confidence = 0.8", "", 0.8},
		{"reset", "comment_min_confidence = 0.8", "comment_min_confidence = 0.0", 0},
		{"override", "comment_min_confidence = 0.8", "comment_min_confidence = 1.0", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var global Config
			var repo RepoConfig
			_, err := toml.Decode("[ci]\n"+tc.global, &global)
			require.NoError(t, err)
			_, err = toml.Decode("[ci]\n"+tc.repo, &repo)
			require.NoError(t, err)
			require.NoError(t, global.Validate())
			require.NoError(t, repo.Validate())
			assert.InDelta(t, tc.want, ResolveCICommentMinConfidence(&repo, &global), 0)
		})
	}
	assert.Zero(t, ResolveCICommentMinConfidence(nil, nil))
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, value := range []string{"-0.1", "1.1", "nan", "+inf", "-inf"} {
		t.Run(value, func(t *testing.T) {
			cfg := DefaultConfig()
			require.NoError(t, SetConfigValue(cfg, "ci.comment_min_confidence", "0.8"))
			require.NoError(t, SaveGlobalTo(path, cfg))
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, SetConfigValue(cfg, "ci.comment_min_confidence", value))
			require.ErrorContains(t, cfg.Validate(), "ci.comment_min_confidence")
			require.ErrorContains(t, SaveGlobalTo(path, cfg), "ci.comment_min_confidence")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			require.NoError(t, os.WriteFile(path, []byte("[ci]\ncomment_min_confidence = "+value+"\n"), 0o600))
			_, err = LoadGlobalFrom(path)
			require.ErrorContains(t, err, "ci.comment_min_confidence")
			client, err := LoadGlobalClientFrom(path)
			require.NoError(t, err)
			require.ErrorContains(t, errors.Join(client.DaemonConfigWarnings()...), "ci.comment_min_confidence")
			repo := &RepoConfig{}
			require.NoError(t, SetConfigValue(repo, "ci.comment_min_confidence", value))
			require.ErrorContains(t, repo.Validate(), "ci.comment_min_confidence")
			repoDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte("[ci]\ncomment_min_confidence = "+value+"\n"), 0o600))
			_, err = LoadRepoConfig(repoDir)
			require.ErrorContains(t, err, "ci.comment_min_confidence")
		})
	}
	for _, value := range []string{"0", "0.75", "1"} {
		cfg := DefaultConfig()
		require.NoError(t, SetConfigValue(cfg, "ci.comment_min_confidence", value))
		require.NoError(t, SaveGlobalTo(path, cfg))
		loaded, err := LoadGlobalFrom(path)
		require.NoError(t, err)
		assert.Equal(t, cfg.CI.CommentMinConfidence, loaded.CI.CommentMinConfidence)
		got, err := GetConfigValue(loaded, "ci.comment_min_confidence")
		require.NoError(t, err)
		assert.Equal(t, value, got)
		repo := &RepoConfig{}
		require.NoError(t, SetConfigValue(repo, "ci.comment_min_confidence", value))
		repoDir := t.TempDir()
		require.NoError(t, SaveRepoConfigTo(filepath.Join(repoDir, ".roborev.toml"), repo))
		repoLoaded, err := LoadRepoConfig(repoDir)
		require.NoError(t, err)
		assert.Equal(t, repo.CI.CommentMinConfidence, repoLoaded.CI.CommentMinConfidence)
	}
	var cfg Config
	require.ErrorContains(t, SetConfigValue(&cfg, "ci.comment_min_confidence", "high"), "invalid float")
}

func TestCICommentShowAll(t *testing.T) {
	for _, tc := range []struct {
		global, repo string
		want         bool
	}{
		{"", "", false},
		{"comment_show_all = true", "", true},
		{"comment_show_all = true", "comment_show_all = false", false},
		{"", "comment_show_all = true", true},
	} {
		var global Config
		var repo RepoConfig
		_, err := toml.Decode("[ci]\n"+tc.global, &global)
		require.NoError(t, err)
		_, err = toml.Decode("[ci]\n"+tc.repo, &repo)
		require.NoError(t, err)
		assert.Equal(t, tc.want, ResolveCICommentShowAll(&repo, &global))
	}
}

func TestResolveCIRewrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		global bool
		repo   *RepoConfig
		want   bool
	}{
		{name: "default"},
		{name: "global on", global: true, want: true},
		{name: "repo inherits", global: true, repo: &RepoConfig{}, want: true},
		{name: "repo off", global: true, repo: &RepoConfig{CI: RepoCIConfig{Rewrite: new(false)}}},
		{name: "repo on", repo: &RepoConfig{CI: RepoCIConfig{Rewrite: new(true)}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.CI.Rewrite = tc.global
			assert.Equal(t, tc.want, ResolveCIRewrite(tc.repo, cfg))
		})
	}
}

func TestResolveCILabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		global bool
		repo   *RepoConfig
		want   bool
	}{
		{name: "default"},
		{name: "global on", global: true, want: true},
		{name: "repo inherits", global: true, repo: &RepoConfig{}, want: true},
		{name: "repo off", global: true, repo: &RepoConfig{CI: RepoCIConfig{Label: new(false)}}},
		{name: "repo on", repo: &RepoConfig{CI: RepoCIConfig{Label: new(true)}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.CI.Label = tc.global
			assert.Equal(t, tc.want, ResolveCILabel(tc.repo, cfg))
		})
	}
}
