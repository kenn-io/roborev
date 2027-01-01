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
		"VOYAGE_API_KEY",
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

	// Shared AI provider credentials (such as OPENAI_API_KEY) referenced by
	// search.embeddings.api_key must NOT be stripped so coding agents keep their login.
	for _, providerVar := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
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

func TestConfigLoadRejectsInvalidBackupAndReasoningModels(t *testing.T) {
	// Global loader (startup and hot reload) rejects invalid backup and reasoning models.
	for _, body := range []string{
		"review_backup_agent = \"claude-code\"\nreview_backup_model = \"sonnet@\"\n",
		"review_agent = \"claude-code\"\nreview_model_high = \"sonnet@http://user:pw@127.0.0.1:1\"\n",
		"review_agent = \"codex\"\nreview_agent_high = \"claude-code\"\nreview_model_high = \"sonnet@\"\n",
		"review_agent = \"codex\"\nreview_agent_thorough = \"claude-code\"\nreview_model_high = \"sonnet@\"\n",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(body), 0o600))
		_, err := LoadGlobalFrom(cfgPath)
		require.ErrorIs(t, err, ErrInvalidModelSpec, "global config: %s", body)
	}

	// Repo config loader rejects invalid reasoning models too, including when
	// only the level-specific agent (or its legacy alias) is Claude.
	for _, body := range []string{
		"review_agent = \"claude-code\"\nreview_model_high = \"sonnet@\"\n",
		"review_agent = \"codex\"\nreview_agent_high = \"claude-code\"\nreview_model_high = \"sonnet@\"\n",
		"review_agent = \"codex\"\nreview_agent_thorough = \"claude-code\"\nreview_model_high = \"sonnet@\"\n",
	} {
		repoDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(body), 0o600))
		_, err := LoadRepoConfig(repoDir)
		require.ErrorIs(t, err, ErrInvalidModelSpec, "repo config: %s", body)
	}
}
