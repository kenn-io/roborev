package config

import (
	"os"
	"strings"
)

// DaemonSecretEnvKeys returns the names of environment variables referenced by
// daemon-only secret settings (PostgreSQL sync URL, GitHub App private key,
// search embeddings API key). Agent subprocesses strip these variables so
// reviews of untrusted code cannot read daemon credentials from the inherited
// environment.
func (c *Config) DaemonSecretEnvKeys() []string {
	if c == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var keys []string
	add := func(key string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	collectExpanded := func(raw string, skipFileSelector bool) {
		if raw == "" || !strings.Contains(raw, "$") {
			return
		}
		os.Expand(raw, func(name string) string {
			if skipFileSelector && strings.HasPrefix(name, "file:") {
				return ""
			}
			add(name)
			return ""
		})
	}
	collectExpanded(c.Sync.PostgresURL, true)
	collectExpanded(c.CI.GitHubAppPrivateKey, false)
	if c.Search.Embeddings != nil {
		add(c.Search.Embeddings.APIKey.Env)
	}
	return keys
}
