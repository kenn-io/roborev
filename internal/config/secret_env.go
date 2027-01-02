package config

import (
	"os"
	"strings"
)

// nonDaemonEnvKeys are system/path variables that must never be stripped even
// when referenced inside daemon settings (for example "$HOME/.config/app.pem").
var nonDaemonEnvKeys = map[string]struct{}{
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
// daemon-only secret settings (enabled PostgreSQL sync credentials and inline
// GitHub App private key). Agent subprocesses strip these variables so reviews
// of untrusted code cannot read daemon credentials from the inherited
// environment. Non-secret components such as sync hostnames (e.g. AWS_REGION)
// and search embeddings API keys (search.embeddings.api_key) are left intact.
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
		if _, skip := nonDaemonEnvKeys[strings.ToUpper(key)]; skip {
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
		collectPostgresSecretEnvKeys(c.Sync.PostgresURL, func(raw string) {
			collectExpanded(raw, true)
		})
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

// collectPostgresSecretEnvKeys passes only credential-bearing portions of a
// PostgreSQL connection string (a whole-URL env var, URI userinfo password,
// password/sslpassword query parameters, or libpq password/sslpassword fields)
// to collect. Non-secret components such as hostnames, regions, ports, or
// database names are skipped.
func collectPostgresSecretEnvKeys(raw string, collect func(string)) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "$") {
		return
	}

	if _, rest, ok := strings.Cut(raw, "://"); ok {
		authority, query, _ := strings.Cut(rest, "?")
		query, _, _ = strings.Cut(query, "#")
		if slashIdx := strings.IndexAny(authority, "/#"); slashIdx >= 0 {
			authority = authority[:slashIdx]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			userinfo := authority[:atIdx]
			if _, pass, hasColon := strings.Cut(userinfo, ":"); hasColon {
				collect(pass)
			} else if strings.Contains(os.ExpandEnv(userinfo), ":") {
				collect(userinfo)
			}
		}
		collectPostgresQuerySecretEnvKeys(query, collect)
		return
	}

	// Variable supplying the start of a connection string or URI, optionally
	// followed by query parameters, path, or libpq options (for example
	// "${DATABASE_URL}?sslmode=require" or "$PG_DSN sslmode=require"). Collect
	// the leading variable(s) plus any secret query/libpq parameters while
	// leaving harmless trailing host/region/sslmode variables intact.
	if strings.HasPrefix(raw, "$") {
		if idx := strings.IndexAny(raw, "?&"); idx >= 0 {
			collect(leadingPostgresAddressPrefix(raw[:idx]))
			query, _, _ := strings.Cut(raw[idx+1:], "#")
			collectPostgresQuerySecretEnvKeys(query, collect)
			return
		}
		if idx := strings.IndexAny(raw, " \t\n\r"); idx >= 0 {
			collect(leadingPostgresAddressPrefix(raw[:idx]))
			collectPostgresLibpqSecretEnvKeys(raw[idx+1:], collect)
			return
		}
		collect(leadingPostgresAddressPrefix(raw))
		return
	}

	// Libpq key=value DSN (e.g. "host=db.${AWS_REGION}.example password=${PG_PASS}").
	if strings.Contains(raw, "=") {
		collectPostgresLibpqSecretEnvKeys(raw, collect)
		return
	}

	// Whole connection string stored in an env var (e.g. "$POSTGRES_URL" or "${DATABASE_URL}").
	collect(raw)
}

func leadingPostgresAddressPrefix(s string) string {
	if idx := strings.IndexAny(s, "/@#"); idx >= 0 {
		return s[:idx]
	}
	return s
}

func collectPostgresQuerySecretEnvKeys(query string, collect func(string)) {
	if query == "" {
		return
	}
	for param := range strings.SplitSeq(query, "&") {
		k, v, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}
		if isPostgresSecretParam(k) {
			collect(v)
		}
	}
}

func collectPostgresLibpqSecretEnvKeys(dsn string, collect func(string)) {
	for _, pair := range parseLibpqPairs(dsn) {
		if isPostgresSecretParam(pair.key) {
			collect(pair.val)
		}
	}
}

func isPostgresSecretParam(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "password", "sslpassword":
		return true
	default:
		return false
	}
}

type libpqPair struct {
	key, val string
}

func parseLibpqPairs(s string) []libpqPair {
	var pairs []libpqPair
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		keyStart := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
			i++
		}
		key := s[keyStart:i]
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			continue
		}
		i++ // skip '='
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val strings.Builder
		if i < len(s) && s[i] == '\'' {
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					val.WriteByte(s[i])
					i++
					continue
				}
				if s[i] == '\'' {
					i++
					break
				}
				val.WriteByte(s[i])
				i++
			}
		} else {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				val.WriteByte(s[i])
				i++
			}
		}
		if key != "" {
			pairs = append(pairs, libpqPair{key: key, val: val.String()})
		}
	}
	return pairs
}
