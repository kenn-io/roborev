// PostgreSQL sync configuration.

package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/secretfile"
)

// SyncConfig holds configuration for PostgreSQL sync
type SyncConfig struct {
	// Enabled enables sync to PostgreSQL
	Enabled bool `toml:"enabled"`

	// PostgresURL is the connection string for PostgreSQL.
	// Supports ${VAR} environment-variable expansion and ${file:/path}
	// references whose (trimmed) file contents are URL-encoded and substituted
	// as the password — the latter lets a credential live in a 0600 file instead
	// of inline in this config, and lets a daemon started outside the process
	// that set the env still resolve the password.
	PostgresURL string `toml:"postgres_url" sensitive:"true"`

	// Interval is how often to sync (e.g., "5m", "1h"). Default: 1h
	Interval string `toml:"interval"`

	// MachineName is a friendly name for this machine (optional)
	MachineName string `toml:"machine_name"`

	// ConnectTimeout is the connection timeout (e.g., "5s"). Default: 5s
	ConnectTimeout string `toml:"connect_timeout"`

	// RepoNames provides custom display names for synced repos by identity.
	// Example: {"git@github.com:org/repo.git": "my-project"}
	RepoNames map[string]string `toml:"repo_names"`
}

// EffectiveInterval returns the interval the sync worker uses, as text and as a
// duration. A missing, invalid or non-positive Interval means one hour.
func (c *SyncConfig) EffectiveInterval() (string, time.Duration) {
	if d, err := time.ParseDuration(c.Interval); err == nil && d > 0 {
		return c.Interval, d
	}
	return "1h", time.Hour
}

// PostgresURLExpanded returns the PostgreSQL URL with ${file:/path} references
// resolved to the trimmed, URL-encoded password file contents and ${VAR}
// environment variables expanded. Returns empty string if URL is not set. An
// unset ${VAR} expands to empty. A ${file:/path} that is missing, empty, or not
// private is an error, so the caller never dials without the configured secret.
func (c *SyncConfig) PostgresURLExpanded() (string, error) {
	if c.PostgresURL == "" {
		return "", nil
	}
	var fileErr error
	expanded := os.Expand(c.PostgresURL, func(key string) string {
		if path, ok := strings.CutPrefix(key, "file:"); ok {
			password, err := postgresPasswordFile(path)
			if err != nil {
				fileErr = err
				return ""
			}
			return strings.TrimPrefix(url.UserPassword("", password).String(), ":")
		}
		return os.Getenv(key)
	})
	if fileErr != nil {
		return "", fmt.Errorf("sync.postgres_url: %w", fileErr)
	}
	return expanded, nil
}

func postgresPasswordFile(path string) (string, error) {
	path = strings.TrimSpace(path)
	// An empty Ref resolves without error, so reject ${file:} here.
	if path == "" {
		return "", &secretref.SourceError{Source: "file:", Reason: "file selector is empty"}
	}
	secret, err := secretfile.Resolve(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(secret.Value), nil
}

// GetRepoDisplayName returns the configured display name for a repo identity,
// or empty string if no override is configured.
func (c *SyncConfig) GetRepoDisplayName(identity string) string {
	if c == nil || c.RepoNames == nil {
		return ""
	}
	return c.RepoNames[identity]
}

// Validate checks the sync configuration for common issues.
// Returns a list of warnings (non-fatal issues).
func (c *SyncConfig) Validate() []string {
	var warnings []string

	if !c.Enabled {
		return warnings
	}

	if c.PostgresURL == "" {
		warnings = append(warnings, "sync.enabled is true but sync.postgres_url is not set")
		return warnings
	}

	// Flag references that cannot be resolved: an unset ${VAR} expands to empty,
	// and a refused ${file:/path} stops the connection before dialing.
	if strings.Contains(c.PostgresURL, "${") {
		re := regexp.MustCompile(`\$\{([^}]+)\}`)
		for _, match := range re.FindAllStringSubmatch(c.PostgresURL, -1) {
			if len(match) < 2 {
				continue
			}
			if path, ok := strings.CutPrefix(match[1], "file:"); ok {
				if _, err := postgresPasswordFile(path); err != nil {
					warnings = append(warnings, "sync.postgres_url references a file that cannot be read: "+err.Error())
					break
				}
			} else if os.Getenv(match[1]) == "" {
				warnings = append(warnings, "sync.postgres_url may contain unexpanded environment variables")
				break
			}
		}
	}

	return warnings
}
