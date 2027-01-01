package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/secretref"
)

func TestDaemonSecretEnvKeys(t *testing.T) {
	cfg := &Config{
		Sync: SyncConfig{
			PostgresURL: "postgres://user:${ROBOREV_PG_PASS}@${PG_HOST}:5432/db?x=${file:/etc/secret}",
		},
		CI: CIConfig{
			GitHubAppConfig: GitHubAppConfig{
				GitHubAppPrivateKey: "$GH_APP_PEM_KEY",
			},
		},
		Search: SearchConfig{
			Embeddings: &embedconfig.Embedder{
				APIKey: secretref.Ref{Env: "VOYAGE_API_KEY"},
			},
		},
	}

	keys := cfg.DaemonSecretEnvKeys()
	assert.ElementsMatch(t, []string{
		"ROBOREV_PG_PASS",
		"PG_HOST",
		"GH_APP_PEM_KEY",
	}, keys)

	var nilCfg *Config
	assert.Empty(t, nilCfg.DaemonSecretEnvKeys())

	// Path-based github_app_private_key must not strip HOME or directory vars.
	pathCfg := &Config{
		CI: CIConfig{
			GitHubAppConfig: GitHubAppConfig{
				GitHubAppPrivateKey: "$HOME/.config/review/app.pem",
			},
		},
	}
	assert.Empty(t, pathCfg.DaemonSecretEnvKeys())

	customPathCfg := &Config{
		CI: CIConfig{
			GitHubAppConfig: GitHubAppConfig{
				GitHubAppPrivateKey: "${SECRETS_DIR}/app.pem",
			},
		},
	}
	assert.Empty(t, customPathCfg.DaemonSecretEnvKeys())

	// A variable whose entire expanded value is a PEM file path is not inline key material.
	t.Setenv("MY_APP_PEM_FILE", "/etc/roborev/app.pem")
	envPathCfg := &Config{
		CI: CIConfig{
			GitHubAppConfig: GitHubAppConfig{
				GitHubAppPrivateKey: "${MY_APP_PEM_FILE}",
			},
		},
	}
	assert.Empty(t, envPathCfg.DaemonSecretEnvKeys())

	// A variable expanding to inline PEM material must be stripped.
	t.Setenv("MY_INLINE_PEM", "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----")
	inlinePemCfg := &Config{
		CI: CIConfig{
			GitHubAppConfig: GitHubAppConfig{
				GitHubAppPrivateKey: "${MY_INLINE_PEM}",
			},
		},
	}
	assert.Equal(t, []string{"MY_INLINE_PEM"}, inlinePemCfg.DaemonSecretEnvKeys())

	// Embeddings provider keys (including Azure/OAuth/custom vars) must NOT be
	// stripped so coding agents keep their provider credentials.
	for _, providerVar := range []string{"OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "VOYAGE_API_KEY"} {
		sharedCfg := &Config{
			Search: SearchConfig{
				Embeddings: &embedconfig.Embedder{
					APIKey: secretref.Ref{Env: providerVar},
				},
			},
		}
		assert.Empty(t, sharedCfg.DaemonSecretEnvKeys(), "%s must not be stripped from agent launches", providerVar)
	}
}

func TestConfigLoadAllowsUnusedInvalidModelSpecs(t *testing.T) {
	// An unused invalid proxy model in global or repo config must not prevent
	// loading the rest of the configuration; validation runs at job storage.
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(
		"review_model_fast = \"sonnet@http://proxy.example:8080\"\n",
	), 0o600))
	cfg, err := LoadGlobalFrom(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, "sonnet@http://proxy.example:8080", cfg.ReviewModelFast)

	clientCfg, err := LoadGlobalClientFrom(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, "sonnet@http://proxy.example:8080", clientCfg.ReviewModelFast)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(
		"review_model_fast = \"sonnet@http://proxy.example:8080\"\n",
	), 0o600))
	repoCfg, err := LoadRepoConfig(repoDir)
	require.NoError(t, err)
	assert.Equal(t, "sonnet@http://proxy.example:8080", repoCfg.ReviewModelFast)
}

func TestValidateModelSpecCaseInsensitiveSchemes(t *testing.T) {
	for _, tc := range []struct {
		agent string
		spec  string
	}{
		{"test", "sonnet@HTTP://user:secretpass@127.0.0.1:1"},
		{"test", "sonnet@HTTPS://user:secretpass@proxy.example"},
		{"test", "sonnet@HtTp://proxy.example:8080"},
		{"test", "@HTTP://user:secretpass@127.0.0.1:1"},
		{"test", "HTTP://user:secretpass@127.0.0.1:1"},
		{"claude-code", "sonnet@HTTP://proxy.example:8080"},
	} {
		err := ValidateModelSpec(tc.agent, tc.spec)
		require.ErrorIs(t, err, ErrInvalidModelSpec, "agent=%q spec=%q", tc.agent, tc.spec)
		assert.NotContains(t, err.Error(), "secretpass")
	}

	require.NoError(t, ValidateModelSpec("claude-code", "sonnet@HTTPS://proxy.example:8443"))
	require.NoError(t, ValidateModelSpec("claude-code", "sonnet@HTTP://127.0.0.1:8080"))
}
