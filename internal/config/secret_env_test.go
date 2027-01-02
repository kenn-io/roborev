package config

import (
	"os"
	"path/filepath"
	"runtime"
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
		"PG_DB",
		"SSL_MODE",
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

	// Every variable referenced anywhere in an enabled sync address is stripped
	// regardless of URI or libpq syntax, except the fixed non-secret list
	// agents need (and ${file:...} selectors).
	syncAddressCases := []struct {
		name string
		url  string
		want []string
	}{
		{
			name: "whole URL var",
			url:  "${ROBOREV_POSTGRES_URL}",
			want: []string{"ROBOREV_POSTGRES_URL"},
		},
		{
			name: "leading var with query param",
			url:  "${DATABASE_URL}?sslmode=require",
			want: []string{"DATABASE_URL"},
		},
		{
			name: "leading var with quoted ampersand in libpq value and password",
			url:  "${PG_DSN} application_name='R&D' password=${PASS}",
			want: []string{"PG_DSN", "PASS"},
		},
		{
			name: "leading var with query params",
			url:  "$DATABASE_URL?sslmode=${SSL_MODE}&password=${EXTRA_PASS}",
			want: []string{"DATABASE_URL", "SSL_MODE", "EXTRA_PASS"},
		},
		{
			name: "URI with query and userinfo vars keeps AWS_REGION",
			url:  "postgres://${PG_USER}@db.${AWS_REGION}.rds.amazonaws.com/db?password=${PG_QUERY_PASS}&sslpassword=${PG_SSL_PASS}&sslmode=${SSL_MODE}",
			want: []string{"PG_USER", "PG_QUERY_PASS", "PG_SSL_PASS", "SSL_MODE"},
		},
		{
			name: "libpq DSN keeps allowlisted vars and strips private key or passfile paths",
			url:  "host=db.${AWS_DEFAULT_REGION}.rds.amazonaws.com port=${PG_PORT} user=${USER} password=${LIBPQ_PASS} sslrootcert=$XDG_CONFIG_HOME/pg/ca.pem sslkey=${PG_SSL_KEY} passfile=${PGPASSFILE} dbname=${PG_DB}",
			want: []string{"PG_PORT", "LIBPQ_PASS", "PG_SSL_KEY", "PGPASSFILE", "PG_DB"},
		},
		{
			name: "allowlisted non-secret and CA variables stay intact",
			url:  "host=${AWS_REGION}.${AWS_DEFAULT_REGION} user=${USER}:${USERNAME}:${LOGNAME} home=${HOME}:${USERPROFILE} path=${PATH} tmp=${TMPDIR}:${TEMP}:${TMP} env=${PWD}:${SHELL}:${LANG}:${TERM} xdg=${XDG_CONFIG_HOME}:${XDG_DATA_HOME}:${XDG_STATE_HOME}:${XDG_CACHE_HOME}:${ROBOREV_DATA_DIR} ca=${SSL_CERT_FILE}:${SSL_CERT_DIR}:${REQUESTS_CA_BUNDLE}:${NODE_EXTRA_CA_CERTS}:${CURL_CA_BUNDLE}",
			want: nil,
		},
	}
	for _, tc := range syncAddressCases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{Sync: SyncConfig{Enabled: true, PostgresURL: tc.url}}
			assert.ElementsMatch(t, tc.want, c.DaemonSecretEnvKeys())
		})
	}

	// Lowercase variable names matching allowlisted uppercase names are
	// case-distinct on Unix and must still be stripped there.
	lowercaseCfg := &Config{
		Sync: SyncConfig{
			Enabled:     true,
			PostgresURL: "${tmp} user=${user} host=${aws_region} ca=${ssl_cert_file}",
		},
	}
	if runtime.GOOS == "windows" {
		assert.Empty(t, lowercaseCfg.DaemonSecretEnvKeys())
	} else {
		assert.ElementsMatch(t, []string{"tmp", "user", "aws_region", "ssl_cert_file"}, lowercaseCfg.DaemonSecretEnvKeys())
	}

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

	// Sync-URL-only exceptions (CA bundle vars, LOGNAME, AWS regions) must NOT
	// exempt github_app_private_key if someone stores inline key material there.
	for _, syncOnlyVar := range []string{
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
		"NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE", "LOGNAME",
		"AWS_REGION", "AWS_DEFAULT_REGION",
	} {
		t.Run("github_app_private_key strips "+syncOnlyVar, func(t *testing.T) {
			t.Setenv(syncOnlyVar, "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----")
			keyCfg := &Config{
				Sync: SyncConfig{
					Enabled:     true,
					PostgresURL: "host=db.${" + syncOnlyVar + "}.example/db",
				},
				CI: CIConfig{
					GitHubAppConfig: GitHubAppConfig{
						GitHubAppPrivateKey: "${" + syncOnlyVar + "}",
					},
				},
			}
			assert.Equal(t, []string{syncOnlyVar}, keyCfg.DaemonSecretEnvKeys())
		})
	}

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
