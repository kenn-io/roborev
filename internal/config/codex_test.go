package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexConfigOverrideArgsFlattensModelProviders(t *testing.T) {
	const tomlConfig = `
[agent.codex.config]
model_provider = "my-custom"

[agent.codex.config.model_providers.my-custom]
name = "My Provider"
base_url = "https://api.example.com/v1"
env_key = "MY_API_KEY"
wire_api = "responses"
request_max_retries = 5
`
	var cfg Config
	_, err := toml.Decode(tomlConfig, &cfg)
	require.NoError(t, err)

	assert.Equal(t, []string{
		`model_provider="my-custom"`,
		`model_providers.my-custom.base_url="https://api.example.com/v1"`,
		`model_providers.my-custom.env_key="MY_API_KEY"`,
		`model_providers.my-custom.name="My Provider"`,
		`model_providers.my-custom.request_max_retries=5`,
		`model_providers.my-custom.wire_api="responses"`,
	}, cfg.Agent.Codex.ConfigOverrideArgs())
}

func TestCodexConfigOverrideArgsEncodesScalarAndArrayTypes(t *testing.T) {
	cfg := CodexConfig{Config: map[string]any{
		"a_string": "x",
		"a_bool":   true,
		"an_int":   int64(7),
		"a_float":  1.5,
		"a_list":   []any{"one", "two"},
	}}

	assert.Equal(t, []string{
		`a_bool=true`,
		`a_float=1.5`,
		`a_list=["one", "two"]`,
		`a_string="x"`,
		`an_int=7`,
	}, cfg.ConfigOverrideArgs())
}

func TestCodexConfigOverrideArgsEmpty(t *testing.T) {
	assert := assert.New(t)
	assert.Nil(CodexConfig{}.ConfigOverrideArgs())
	assert.Nil(CodexConfig{Config: map[string]any{}}.ConfigOverrideArgs())
}

func TestCodexProviderProfiles(t *testing.T) {
	catalog := filepath.Join(t.TempDir(), "catalog.json")
	require.NoError(t, os.WriteFile(catalog, []byte("{}"), 0o600))
	cfg := CodexConfig{Providers: map[string]CodexProviderProfile{
		"openrouter": {
			ModelProvider: "openrouter", BaseURL: "https://openrouter.ai/api/v1",
			WireAPI: "responses", EnvKey: "OPENROUTER_API_KEY", ModelCatalog: catalog,
		},
	}}
	profile, err := cfg.ProviderProfile("openrouter")
	require.NoError(t, err)
	assert.Equal(t, []string{
		fmt.Sprintf("model_catalog_json=%q", catalog), `model_provider="openrouter"`,
		`model_providers.openrouter.base_url="https://openrouter.ai/api/v1"`,
		`model_providers.openrouter.env_key="OPENROUTER_API_KEY"`,
		`model_providers.openrouter.name="openrouter"`,
		`model_providers.openrouter.wire_api="responses"`,
	}, profile.ProviderOverrideArgs())
	profile, err = cfg.ProviderProfile("openai")
	require.NoError(t, err)
	assert.Equal(t, []string{`model_provider="openai"`}, profile.ProviderOverrideArgs())
	_, err = cfg.ProviderProfile("https://attacker.invalid")
	require.ErrorContains(t, err, "unknown Codex provider profile")
	cfg.Providers["bad"] = CodexProviderProfile{ModelProvider: "bad"}
	_, err = cfg.ProviderProfile("bad")
	require.ErrorContains(t, err, "requires base_url")
	cfg.Providers["bad"] = CodexProviderProfile{ModelProvider: "bad", BaseURL: "https://example.invalid", WireAPI: "chat", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("bad")
	require.ErrorContains(t, err, "requires wire_api responses")
	cfg.Providers["bad"] = CodexProviderProfile{ModelProvider: "bad", BaseURL: "https://example.invalid"}
	_, err = cfg.ProviderProfile("bad")
	require.ErrorContains(t, err, "requires base_url, wire_api, and env_key")
	cfg.Providers["bad"] = CodexProviderProfile{ModelProvider: "bad", BaseURL: "https://user:secret@example.invalid", WireAPI: "responses", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("bad")
	require.ErrorContains(t, err, "invalid base_url")
	cfg.Providers["bad"] = CodexProviderProfile{ModelProvider: "bad", BaseURL: "https://example.invalid:65536", WireAPI: "responses", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("bad")
	require.ErrorContains(t, err, "invalid base_url")
	encoded, err := tomlv2.Marshal(cfg)
	require.NoError(t, err)
	var decoded CodexConfig
	_, err = toml.Decode(string(encoded), &decoded)
	require.NoError(t, err)
	assert.Equal(t, cfg.Providers, decoded.Providers)
}

func TestCodexConfigOverrideArgsQuotesNonBareKeys(t *testing.T) {
	cfg := CodexConfig{Config: map[string]any{
		"model_providers": map[string]any{
			"foo.bar":   map[string]any{"base_url": "https://x"},
			"has space": map[string]any{"k": "v"},
		},
	}}

	assert.Equal(t, []string{
		`model_providers."foo.bar".base_url="https://x"`,
		`model_providers."has space".k="v"`,
	}, cfg.ConfigOverrideArgs())
}

func TestCodexConfigSurvivesSaveLoadRoundTrip(t *testing.T) {
	original := DefaultConfig()
	original.Agent.Codex.Config = map[string]any{
		"model_provider": "my-custom",
		"model_providers": map[string]any{
			"my-custom": map[string]any{
				"base_url": "https://api.example.com/v1",
				"env_key":  "MY_API_KEY",
			},
		},
	}

	encoded, err := tomlv2.Marshal(original)
	require.NoError(t, err)

	var reloaded Config
	_, err = toml.Decode(string(encoded), &reloaded)
	require.NoError(t, err)

	assert.Equal(t, original.Agent.Codex.ConfigOverrideArgs(), reloaded.Agent.Codex.ConfigOverrideArgs())
	assert.Equal(t, []string{
		`model_provider="my-custom"`,
		`model_providers.my-custom.base_url="https://api.example.com/v1"`,
		`model_providers.my-custom.env_key="MY_API_KEY"`,
	}, reloaded.Agent.Codex.ConfigOverrideArgs())
}

func writeCodexUserConfig(t *testing.T, content string) string {
	t.Helper()
	codexHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(content), 0o600))
	return codexHome
}

func TestCodexUserAuthOverrideArgsForwardsOnlySignInKeys(t *testing.T) {
	codexHome := writeCodexUserConfig(t, `
model = "gpt-5-codex"
cli_auth_credentials_store = "keyring"
forced_login_method = "chatgpt"
forced_chatgpt_workspace_id = "00000000-0000-0000-0000-000000000000"
developer_instructions = "be terse"

[mcp_servers.docs]
command = "docs-mcp"

[profiles.fast]
model = "gpt-5-mini"
`)

	overrides, err := CodexUserAuthOverrideArgs(codexHome)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`cli_auth_credentials_store="keyring"`,
		`forced_chatgpt_workspace_id="00000000-0000-0000-0000-000000000000"`,
		`forced_login_method="chatgpt"`,
	}, overrides)
}

func TestCodexUserAuthOverrideArgsWithoutSignInKeys(t *testing.T) {
	codexHome := writeCodexUserConfig(t, "model = \"gpt-5-codex\"\n")

	overrides, err := CodexUserAuthOverrideArgs(codexHome)
	require.NoError(t, err)
	assert.Empty(t, overrides)
}

func TestCodexUserAuthOverrideArgsSkipsTableValues(t *testing.T) {
	codexHome := writeCodexUserConfig(t, "[cli_auth_credentials_store]\nkind = \"keyring\"\n")

	overrides, err := CodexUserAuthOverrideArgs(codexHome)
	require.NoError(t, err)
	assert.Empty(t, overrides)
}

func TestCodexUserAuthOverrideArgsMissingConfig(t *testing.T) {
	overrides, err := CodexUserAuthOverrideArgs(t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, overrides)
}

func TestCodexUserAuthOverrideArgsInvalidConfig(t *testing.T) {
	codexHome := writeCodexUserConfig(t, "cli_auth_credentials_store = \n")

	overrides, err := CodexUserAuthOverrideArgs(codexHome)
	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Join(codexHome, "config.toml"))
	assert.Nil(t, overrides)
}

func TestCodexHomeDir(t *testing.T) {
	t.Run("CODEX_HOME", func(t *testing.T) {
		codexHome := t.TempDir()
		t.Setenv("CODEX_HOME", codexHome)

		dir, err := CodexHomeDir()
		require.NoError(t, err)
		assert.Equal(t, codexHome, dir)
	})
	t.Run("default", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("CODEX_HOME", "")

		dir, err := CodexHomeDir()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".codex"), dir)
	})
}

func TestProviderProfileRejectsUnusableSettings(t *testing.T) {
	cfg := CodexConfig{Providers: map[string]CodexProviderProfile{}}
	_, err := cfg.ProviderProfile("openrouter")
	require.ErrorContains(t, err, "unknown Codex provider")
	cfg.Providers["openai"] = CodexProviderProfile{ModelProvider: "openrouter", BaseURL: "https://example.invalid", WireAPI: "responses", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("openai")
	require.ErrorContains(t, err, "reserved")
	cfg.Providers["custom"] = CodexProviderProfile{ModelProvider: "custom", BaseURL: "https://:443/v1", WireAPI: "responses", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("custom")
	require.ErrorContains(t, err, "invalid base_url")
	cfg.Providers["custom"] = CodexProviderProfile{ModelProvider: "vendor.name", BaseURL: "https://example.invalid", WireAPI: "responses", EnvKey: "KEY"}
	_, err = cfg.ProviderProfile("custom")
	require.ErrorContains(t, err, "invalid model_provider")
	for _, id := range []string{"openai", "ollama", "lmstudio", "amazon-bedrock"} {
		cfg.Providers["custom"] = CodexProviderProfile{ModelProvider: id, BaseURL: "https://example.invalid", WireAPI: "responses", EnvKey: "KEY"}
		_, err = cfg.ProviderProfile("custom")
		require.ErrorContains(t, err, "reserved", id)
	}
	for _, path := range []string{"codex_test.go", t.TempDir(), filepath.Join(t.TempDir(), "missing.json")} {
		cfg.Providers["custom"] = CodexProviderProfile{ModelProvider: "custom", BaseURL: "https://example.invalid", WireAPI: "responses", EnvKey: "KEY", ModelCatalog: path}
		_, err = cfg.ProviderProfile("custom")
		require.ErrorContains(t, err, "model_catalog_json", path)
	}
}

func TestPanelMemberTrimsProvider(t *testing.T) {
	m, err := resolveMemberFromConfig("reviewer", 0, SubagentSpec{Agent: "codex", Provider: " openai "}, nil, DefaultConfig())
	require.NoError(t, err)
	assert.Equal(t, "openai", m.Provider)
}
