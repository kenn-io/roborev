package config

import (
	"os"
	"strings"
)

// standardSystemEnvKeys are non-secret host/path variables that must never be
// stripped from agent environments even if referenced in a config path such as
// `$HOME/.config/review/app.pem`.
var standardSystemEnvKeys = map[string]struct{}{
	"HOME":             {},
	"USERPROFILE":      {},
	"PATH":             {},
	"TMPDIR":           {},
	"TEMP":             {},
	"TMP":              {},
	"XDG_CONFIG_HOME":  {},
	"XDG_DATA_HOME":    {},
	"XDG_STATE_HOME":   {},
	"XDG_CACHE_HOME":   {},
	"PWD":              {},
	"USER":             {},
	"USERNAME":         {},
	"SHELL":            {},
	"LANG":             {},
	"TERM":             {},
	"ROBOREV_DATA_DIR": {},
}

// DaemonSecretEnvKeys returns the names of environment variables referenced by
// daemon-only secret settings (PostgreSQL sync URL, inline GitHub App private
// key, search embeddings API key). Agent subprocesses strip these variables so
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
		if _, sys := standardSystemEnvKeys[strings.ToUpper(key)]; sys {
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
	// github_app_private_key can be either a file path (e.g.,
	// "$HOME/.config/review/app.pem" or "${KEY_FILE_PATH}") or an inline PEM /
	// env var holding PEM content (e.g., "${GH_APP_PEM_KEY}"). Match
	// GitHubAppPrivateKeyResolved: only values expanding to "-----BEGIN" (or
	// currently unset non-path placeholders) hold inline key material.
	if rawKey := strings.TrimSpace(c.CI.GitHubAppPrivateKey); rawKey != "" {
		expanded := strings.TrimSpace(os.ExpandEnv(rawKey))
		looksLikePath := strings.ContainsAny(rawKey, `/\`) || strings.HasPrefix(rawKey, "~")
		if strings.HasPrefix(expanded, "-----BEGIN") || (expanded == "" && !looksLikePath) {
			collectExpanded(rawKey, false)
		}
	}
	if c.Search.Embeddings != nil {
		add(c.Search.Embeddings.APIKey.Env)
	}
	return keys
}
