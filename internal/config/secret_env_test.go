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
			Enabled:     true,
			PostgresURL: "postgres://user:${ROBOREV_PG_PASS}@db.${AWS_REGION}.rds.amazonaws.com:5432/${PG_DB}?sslmode=${SSL_MODE}&x=${file:/etc/secret}",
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
		"GH_APP_PEM_KEY",
	}, keys)

	// Disabled sync must not strip any variables referenced in postgres_url,
	// including non-secret host vars like AWS_REGION or stale password vars.
	disabledSyncCfg := &Config{
		Sync: SyncConfig{
			Enabled:     false,
			PostgresURL: "postgres://user:${ROBOREV_PG_PASS}@db.${AWS_REGION}.rds.amazonaws.com:5432/db",
		},
	}
	assert.Empty(t, disabledSyncCfg.DaemonSecretEnvKeys())

	// Enabled sync supports whole-URL env vars, query-param passwords,
	// userinfo env vars expanding to user:pass, and libpq key=value DSNs while
	// keeping non-secret variables like AWS_REGION and PG_USER intact.
	wholeURLCfg := &Config{
		Sync: SyncConfig{
			Enabled:     true,
			PostgresURL: "${ROBOREV_POSTGRES_URL}",
		},
	}
	assert.Equal(t, []string{"ROBOREV_POSTGRES_URL"}, wholeURLCfg.DaemonSecretEnvKeys())

	queryPassCfg := &Config{
		Sync: SyncConfig{
			Enabled:     true,
			PostgresURL: "postgres://${PG_USER}@db.${AWS_REGION}.rds.amazonaws.com/db?password=${PG_QUERY_PASS}&sslpassword=${PG_SSL_PASS}&sslmode=${SSL_MODE}",
		},
	}
	assert.ElementsMatch(t, []string{"PG_QUERY_PASS", "PG_SSL_PASS"}, queryPassCfg.DaemonSecretEnvKeys())

	libpqCfg := &Config{
		Sync: SyncConfig{
			Enabled:     true,
			PostgresURL: "host=db.${AWS_REGION}.rds.amazonaws.com port=${PG_PORT} user=${PG_USER} password=${LIBPQ_PASS} sslpassword='${LIBPQ_SSL_PASS}' dbname=${PG_DB}",
		},
	}
	assert.ElementsMatch(t, []string{"LIBPQ_PASS", "LIBPQ_SSL_PASS"}, libpqCfg.DaemonSecretEnvKeys())

	t.Setenv("PG_COMBINED_CREDS", "app:secretpw")
	userinfoCfg := &Config{
		Sync: SyncConfig{
			Enabled:     true,
			PostgresURL: "postgres://${PG_COMBINED_CREDS}@db.${AWS_REGION}.rds.amazonaws.com/db",
		},
	}
	assert.Equal(t, []string{"PG_COMBINED_CREDS"}, userinfoCfg.DaemonSecretEnvKeys())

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
		{"claude-code", "sonnet@https://user:secret/pass@proxy.example"},
		{"claude-code", "sonnet@https://user:secret#pass@proxy.example"},
		{"claude-code", "sonnet@https://user:1234#secretpass@proxy.example"},
		{"claude-code", "sonnet@https://user:secret%zzpass@proxy.example"},
		{"claude-code", "sonnet@https://:443"},
	} {
		err := ValidateModelSpec(tc.agent, tc.spec)
		require.ErrorIs(t, err, ErrInvalidModelSpec, "agent=%q spec=%q", tc.agent, tc.spec)
		assert.NotContains(t, err.Error(), "secret")
		assert.NotContains(t, err.Error(), "pass")
	}

	require.NoError(t, ValidateModelSpec("claude-code", "sonnet@HTTPS://proxy.example:8443"))
	require.NoError(t, ValidateModelSpec("claude-code", "sonnet@HTTP://127.0.0.1:8080"))
}
