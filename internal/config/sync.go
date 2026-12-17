// PostgreSQL sync configuration.

package config

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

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

	// PullRepos limits imports by repository identity. Nil pulls all, [] publishes only.
	PullRepos []string `toml:"pull_repos,omitzero"`

	ConfirmDatabaseID string                `toml:"confirm_database_id"`
	Targets           map[string]SyncTarget `toml:"targets" sensitive:"true"`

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

	if c.Named() {
		for _, name := range slices.Sorted(maps.Keys(c.Targets)) {
			target := c.ForTarget(name)
			for _, warning := range target.Validate() {
				warnings = append(warnings, name+": "+warning)
			}
		}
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

// SyncTarget selects the repositories published to one push-only destination.
type SyncTarget struct {
	PostgresURL       string   `toml:"postgres_url" sensitive:"true" json:"-"`
	Repos             []string `toml:"repos"`
	ConfirmDatabaseID string   `toml:"confirm_database_id" json:"-"`
}

func (c SyncConfig) Named() bool { return len(c.Targets) != 0 }

func (c SyncConfig) ForTarget(name string) SyncConfig {
	t := c.Targets[name]
	c.Targets = nil
	c.PostgresURL = t.PostgresURL
	c.ConfirmDatabaseID = t.ConfirmDatabaseID
	return c
}

// IdentityListed matches exact repository identities and equivalent remotes.
func IdentityListed(repos []string, identity string) bool {
	return slices.ContainsFunc(repos, func(repo string) bool {
		repo = strings.TrimSpace(repo)
		return repo == identity || SameRemoteIdentity(repo, identity)
	})
}

// TargetFor fails closed if an identity matches more than one destination.
func (c SyncConfig) TargetFor(identity, source string) string {
	if identity == "" {
		return ""
	}
	var match string
	for name, target := range c.Targets {
		for _, repo := range target.Repos {
			repo = strings.TrimSpace(repo)
			if repo == identity || (source == "remote" && SameRemoteIdentity(repo, identity)) {
				if match != "" {
					return ""
				}
				match = name
				break
			}
			match = name
		}
	}
	return match
}

var syncTargetName = regexp.MustCompile(`^[a-z0-9_-]+$`)

func (c SyncConfig) ValidateTargets() error {
	if c.Named() && c.PullRepos != nil {
		return fmt.Errorf("pull_repos cannot be used with named targets because they are push only")
	}
	for _, repo := range c.PullRepos {
		if strings.TrimSpace(repo) == "" {
			return fmt.Errorf("pull_repos has an empty repository identity")
		}
	}
	if c.Named() && c.PostgresURL != "" {
		return fmt.Errorf("postgres_url and named targets cannot be used together")
	}
	seen := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(c.Targets)) {
		target := c.Targets[name]
		if !syncTargetName.MatchString(name) {
			return fmt.Errorf("invalid sync target name %q (use lowercase letters, digits, _ or -)", name)
		}
		if strings.TrimSpace(target.PostgresURL) == "" || len(target.Repos) == 0 {
			return fmt.Errorf("targets.%s requires postgres_url and a nonempty repos list", name)
		}
		for _, repo := range target.Repos {
			repo = strings.TrimSpace(repo)
			if repo == "" {
				return fmt.Errorf("targets.%s has an empty repository identity", name)
			}
			for previous, other := range seen {
				if previous == repo || SameRemoteIdentity(previous, repo) {
					return fmt.Errorf("overlapping repositories in targets.%s and targets.%s", other, name)
				}
			}
			seen[repo] = name
		}
	}
	return nil
}
