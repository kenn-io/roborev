package config

import (
	"os"
	"runtime"
	"strings"
)

// nonDaemonEnvKeys are non-secret environment variables that agent
// subprocesses may need and that must never be stripped even when referenced
// inside daemon settings (such as sync.postgres_url or github_app_private_key).
var nonDaemonEnvKeys = map[string]struct{}{
	"HOME":                {},
	"USERPROFILE":         {},
	"USER":                {},
	"USERNAME":            {},
	"LOGNAME":             {},
	"PATH":                {},
	"TMPDIR":              {},
	"TEMP":                {},
	"TMP":                 {},
	"PWD":                 {},
	"SHELL":               {},
	"LANG":                {},
	"TERM":                {},
	"XDG_CONFIG_HOME":     {},
	"XDG_DATA_HOME":       {},
	"XDG_STATE_HOME":      {},
	"XDG_CACHE_HOME":      {},
	"ROBOREV_DATA_DIR":    {},
	"AWS_REGION":          {},
	"AWS_DEFAULT_REGION":  {},
	"SSL_CERT_FILE":       {},
	"SSL_CERT_DIR":        {},
	"REQUESTS_CA_BUNDLE":  {},
	"NODE_EXTRA_CA_CERTS": {},
	"CURL_CA_BUNDLE":      {},
}

// DaemonSecretEnvKeys returns the names of environment variables referenced by
// daemon-only secret settings (enabled PostgreSQL sync address and inline
// GitHub App private key). Agent subprocesses strip these variables so reviews
// of untrusted code cannot read daemon credentials from the inherited
// environment. Every variable referenced anywhere in sync.postgres_url is
// stripped except the fixed non-secret list in nonDaemonEnvKeys. Search
// embeddings API keys (search.embeddings.api_key) are left intact.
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
		lookupKey := key
		if runtime.GOOS == "windows" {
			lookupKey = strings.ToUpper(key)
		}
		if _, skip := nonDaemonEnvKeys[lookupKey]; skip {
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
	if c.Sync.Enabled {
		collectExpanded(c.Sync.PostgresURL, true)
	}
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
	return keys
}
