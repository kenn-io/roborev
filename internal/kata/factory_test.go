package kata

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katafake"
)

func namedWorkspace(t *testing.T, project string) string {
	t.Helper()
	dir := t.TempDir()
	if project != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \""+project+"\"\n"), 0o600))
	}
	return dir
}

func configWithKata(k config.KataIntegrationConfig) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Integrations.Kata = k
	return cfg
}

func TestNewFromConfigKeepsTheCLIClientUnlessEnabled(t *testing.T) {
	dir := t.TempDir()
	for name, cfg := range map[string]*config.Config{
		"no config":         nil,
		"default config":    config.DefaultConfig(),
		"disabled settings": configWithKata(config.KataIntegrationConfig{Endpoint: "https://kata.example.com", APIKey: "k", DefaultProject: "p"}),
	} {
		t.Run(name, func(t *testing.T) {
			c, ok := NewFromConfig(dir, cfg).(*CLIClient)
			require.True(t, ok, "a disabled connection must keep today's CLI client")
			assert.Equal(t, dir, c.workdir)
			assert.Equal(t, "kata", c.bin)
			assert.Nil(t, c.env)
		})
	}
}

// A misconfigured connection must fail every call visibly. Falling back to the
// kata CLI would send the work to whatever Kata the process environment picks.
func TestEnabledConnectionNeverFallsBackToTheCLI(t *testing.T) {
	t.Run("NewFromConfigNeverFallsBackToTheCLIOnABadConfiguration", func(t *testing.T) {
		bad := kataConfigFor("ftp://kata.example.com")
		c := NewFromConfig(namedWorkspace(t, "reviews"), configWithKata(bad))
		_, err := c.Binding(t.Context())
		require.ErrorIs(t, err, ErrInsecureEndpoint)
		_, err = c.List(t.Context(), ListOpts{})
		require.ErrorIs(t, err, ErrInsecureEndpoint)
		_, err = c.Show(t.Context(), "abc4")
		require.ErrorIs(t, err, ErrInsecureEndpoint)
		_, err = c.Create(t.Context(), CreateReq{Title: "t"})
		require.ErrorIs(t, err, ErrInsecureEndpoint)

		missingKey := kataConfigFor("https://kata.example.com")
		missingKey.APIKey, missingKey.APIKeyFile = "", filepath.Join(t.TempDir(), "missing")
		_, err = NewFromConfig(t.TempDir(), configWithKata(missingKey)).List(t.Context(), ListOpts{})
		require.ErrorIs(t, err, ErrAuthenticationRequired)
	})
	t.Run("EnabledConnectionNeverRunsTheKataCLI", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses a shell script as the kata executable")
		}
		bin := t.TempDir()
		marker := filepath.Join(t.TempDir(), "kata-was-run")
		script := "#!/bin/sh\necho \"$@\" >> " + marker + "\nexit 1\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, "kata"), []byte(script), 0o755))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		f := katafake.New(t)
		f.AddIssue(7, "abc4", "T", "B")
		cfg := configWithKata(kataConfigFor(f.URL()))
		work := namedWorkspace(t, "reviews")
		f.RegisterAlias("local://"+work, 7)
		c := NewFromConfig(work, cfg)

		_, err := c.Binding(t.Context())
		require.NoError(t, err)
		_, err = c.List(t.Context(), ListOpts{Unlimited: true})
		require.NoError(t, err)
		_, err = c.Show(t.Context(), "abc4")
		require.NoError(t, err)
		_, err = c.Create(t.Context(), CreateReq{Title: "t", IdempotencyKey: "k"})
		require.NoError(t, err)

		_, statErr := os.Stat(marker)
		require.ErrorIs(t, statErr, os.ErrNotExist, "the kata CLI was started: %s", func() string { b, _ := os.ReadFile(marker); return strings.TrimSpace(string(b)) }())
	})
}

// A broken connection must not fail work in a repository that does not use
// Kata: goal reviews treat ErrNoBinding as "no Kata here" and any other
// Binding error as fatal.
func TestBrokenConnectionLeavesUnboundWorkspacesInert(t *testing.T) {
	missingKey := kataConfigFor("https://kata.example.com")
	missingKey.APIKey, missingKey.APIKeyFile = "", filepath.Join(t.TempDir(), "missing")
	cfg := configWithKata(missingKey)

	_, err := NewFromConfig(t.TempDir(), cfg).Binding(t.Context())
	require.ErrorIs(t, err, ErrNoBinding)
	assert.Contains(t, err.Error(), "api_key_file", "a hook log still names why the connection is unusable")

	_, err = NewFromConfig(namedWorkspace(t, "reviews"), cfg).Binding(t.Context())
	require.ErrorIs(t, err, ErrAuthenticationRequired, "a bound repository reports the broken connection")
	require.NotErrorIs(t, err, ErrNoBinding)
}
