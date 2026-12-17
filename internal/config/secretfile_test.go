package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
)

// writeSecretFixture writes exact contents to a private file. WriteFile sets the
// Windows ACL, which the rewrite keeps.
func writeSecretFixture(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, secretref.WriteFile(path, "placeholder"))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
}

func TestSecretFilesReadableByOthersAreRefused(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX modes on a file not owned by root")
	}
	const token = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
	path := filepath.Join(t.TempDir(), "shared-secret")
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
	require.NoError(t, os.Chmod(path, 0o644))

	readers := map[string]func() error{
		"auth_key_file": func() error {
			cfg := Config{AuthKeyFile: path}
			return cfg.ResolveAuthKey()
		},
		"agentsview.token_file": func() error {
			_, err := AgentsViewConfig{TokenFile: path}.ResolveToken()
			return err
		},
		"read web auth token file": func() error {
			_, err := WebConfig{AuthTokenFile: path}.ResolveAuthToken()
			return err
		},
		"read api_key_file": func() error {
			_, err := KataIntegrationConfig{APIKeyFile: path}.ResolveAPIKey()
			return err
		},
		"read github_app_private_key file": func() error {
			c := GitHubAppConfig{GitHubAppPrivateKey: path}
			_, err := c.GitHubAppPrivateKeyResolved()
			return err
		},
		"sync.postgres_url": func() error {
			c := SyncConfig{PostgresURL: "postgres://user:${file:" + path + "}@localhost/db"}
			_, err := c.PostgresURLExpanded()
			return err
		},
	}
	for setting, read := range readers {
		t.Run(setting, func(t *testing.T) {
			err := read()
			require.ErrorContains(t, err, setting)
			if setting == "auth_key_file" {
				// Refuse access before checking the format of the shared fixture.
				require.ErrorAs(t, err, new(*secretref.SourceError))
			}
			assert.NotContains(t, err.Error(), path)
		})
	}
}

func TestSecretFilePathWithSurroundingSpaceIsRefused(t *testing.T) {
	const token = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
	path := filepath.Join(t.TempDir(), "token")
	writeSecretFixture(t, path, token)

	for _, spaced := range []string{path + " ", " " + path} {
		_, err := AgentsViewConfig{TokenFile: spaced}.ResolveToken()
		require.ErrorContains(t, err, "leading or trailing whitespace")
		assert.NotContains(t, err.Error(), path)
	}
}
