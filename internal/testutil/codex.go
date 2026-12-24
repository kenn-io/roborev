package testutil

import "go.kenn.io/roborev/internal/config"

// OpenRouterConfig returns a synthetic Codex provider profile.
func OpenRouterConfig() config.CodexConfig {
	return config.CodexConfig{Providers: map[string]config.CodexProviderProfile{"openrouter": {ModelProvider: "openrouter", BaseURL: "https://example.invalid", WireAPI: "responses", EnvKey: "OPENROUTER_API_KEY"}}}
}
