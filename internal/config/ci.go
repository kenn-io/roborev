// CI poller configuration and review-matrix resolution.

package config

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/secretfile"
)

// GitHubAppConfig holds GitHub App authentication settings.
// Extracted from CIConfig for cohesion; embedded so TOML keys remain flat under [ci].
type GitHubAppConfig struct {
	// GitHubAPIURL is the REST API base URL. GitHub Enterprise Server uses
	// https://HOST/api/v3. Empty uses GITHUB_API_URL, GH_HOST, or public GitHub.
	GitHubAPIURL            string `toml:"github_api_url"`
	GitHubAppID             int64  `toml:"github_app_id"`
	GitHubAppPrivateKey     string `toml:"github_app_private_key" sensitive:"true"` // PEM file path or inline; supports ${ENV_VAR}
	GitHubAppInstallationID int64  `toml:"github_app_installation_id"`

	// Multi-installation: map of owner → installation_id
	GitHubAppInstallations map[string]int64 `toml:"github_app_installations"`
}

// GitHubAppConfigured returns true if GitHub App authentication can be used.
// Requires app ID, private key, and at least one installation ID (singular or map).
func (c *GitHubAppConfig) GitHubAppConfigured() bool {
	return c.GitHubAppID != 0 && c.GitHubAppPrivateKey != "" &&
		(c.GitHubAppInstallationID != 0 || len(c.GitHubAppInstallations) > 0)
}

// InstallationIDForOwner returns the installation ID for a GitHub owner.
// Checks the normalized installations map first (skipping non-positive values),
// then falls back to the singular field. Owner comparison is case-insensitive.
func (c *GitHubAppConfig) InstallationIDForOwner(owner string) int64 {
	if id, ok := c.GitHubAppInstallations[strings.ToLower(owner)]; ok && id > 0 {
		return id
	}
	return c.GitHubAppInstallationID
}

// NormalizeInstallations lowercases all keys in GitHubAppInstallations
// so lookups are case-insensitive via direct map access.
// Returns an error if two keys collide after lowercasing (e.g., "wesm" and "Wesm").
func (c *GitHubAppConfig) NormalizeInstallations() error {
	if len(c.GitHubAppInstallations) == 0 {
		return nil
	}
	normalized := make(map[string]int64, len(c.GitHubAppInstallations))
	for k, v := range c.GitHubAppInstallations {
		lower := strings.ToLower(k)
		if _, exists := normalized[lower]; exists {
			return fmt.Errorf("case-colliding github_app_installations keys for %q", lower)
		}
		normalized[lower] = v
	}
	c.GitHubAppInstallations = normalized
	return nil
}

// GitHubAppPrivateKeyResolved expands env vars in the private key value,
// reads the file if it's a path, and returns the PEM content.
func (c *GitHubAppConfig) GitHubAppPrivateKeyResolved() (string, error) {
	val := os.ExpandEnv(c.GitHubAppPrivateKey)
	if val == "" {
		return "", fmt.Errorf("github_app_private_key is empty after expansion")
	}

	// If it looks like PEM content, return directly
	// TrimSpace handles leading whitespace/newlines in inline PEM content
	trimmed := strings.TrimSpace(val)
	if strings.HasPrefix(trimmed, "-----BEGIN") {
		return trimmed, nil
	}

	// Otherwise treat as file path
	secret, err := secretfile.Resolve(val)
	if err != nil {
		return "", fmt.Errorf("read github_app_private_key file: %w", err)
	}
	return secret.Value, nil
}

// AgentReviewType pairs an agent name with a review type for the review matrix.
type AgentReviewType struct {
	Agent      string
	ReviewType string
}

// CIConfig holds configuration for the CI poller that watches GitHub PRs
type CIConfig struct {
	// Check runs a sandboxed Codex check before storing CI findings.
	Check          bool   `toml:"check"`
	CheckLogDir    string `toml:"check_log_dir"`
	CheckModel     string `toml:"check_model"`
	CheckReasoning string `toml:"check_reasoning"`
	Label          bool   `toml:"label"`
	LabelModel     string `toml:"label_model"`
	LabelReasoning string `toml:"label_reasoning"`
	Rewrite        bool   `toml:"rewrite"`

	// SandboxReviews runs CI reviewers and synthesis in the checker's sandbox,
	// where they cannot read the host's files or logins. A review that cannot
	// be sandboxed fails instead of running outside it.
	SandboxReviews bool `toml:"sandbox_reviews"`

	// Enabled enables the CI poller
	Enabled bool `toml:"enabled"`

	// PollInterval is how often to poll for PRs (e.g., "5m", "10m"). Default: 5m
	PollInterval string `toml:"poll_interval"`

	// RepoRefreshInterval is how often wildcard repository discovery and
	// exact-repo canonicalization re-query GitHub (e.g., "5m", "15m").
	// Default: "5m" (minimum "30s").
	RepoRefreshInterval string `toml:"repo_refresh_interval"`

	// Repos is the list of GitHub repos to poll in "owner/repo" format.
	// Supports glob patterns (e.g., "myorg/*", "myorg/api-*") using path.Match syntax.
	// The owner part must be literal — no wildcards before the "/".
	Repos []string `toml:"repos"`

	// ExcludeRepos is a list of glob patterns to exclude from the resolved repo list.
	// Applies to both exact entries and wildcard-expanded entries.
	ExcludeRepos []string `toml:"exclude_repos"`

	// SkipLabels is a list of GitHub PR labels that prevent CI reviews.
	// Label matching is case-insensitive.
	SkipLabels []string `toml:"skip_labels"`

	// SkipDrafts prevents CI reviews of draft pull requests. Default: false.
	SkipDrafts bool `toml:"skip_drafts"`

	// ReviewDefaultBranch also reviews each commit that lands on a polled
	// repository's default branch. Default: false.
	ReviewDefaultBranch bool `toml:"review_default_branch"`

	// AllowedAuthors and AllowedAuthorAssociations limit CI reviews to PRs
	// from trusted authors. When either is set, a PR is reviewed only if its
	// author's login is in AllowedAuthors (case-insensitive) or its GitHub
	// author_association (OWNER, MEMBER, COLLABORATOR, ...) is in
	// AllowedAuthorAssociations. Both empty reviews every author.
	AllowedAuthors            []string `toml:"allowed_authors"`
	AllowedAuthorAssociations []string `toml:"allowed_author_associations"`

	// AllowCodeowners also admits PR authors that the repository's
	// CODEOWNERS file on the PR base branch names as owners, directly or
	// through a team. Setting it turns the author filter on.
	AllowCodeowners bool `toml:"allow_codeowners"`

	// IncludeBranches and ExcludeBranches filter PRs by head branch name
	// using glob patterns in which * also matches "/". When IncludeBranches
	// is set, only matching branches are reviewed. ExcludeBranches wins
	// over IncludeBranches.
	IncludeBranches []string `toml:"include_branches"`
	ExcludeBranches []string `toml:"exclude_branches"`

	// MaxRepos is a safety cap on the total number of expanded repos. Default: 100.
	MaxRepos int `toml:"max_repos"`

	// ReviewTypes is the list of review types to run for each PR (e.g., ["security", "default"]).
	// Defaults to ["security"] if empty.
	ReviewTypes []string `toml:"review_types"`

	// Agents is the list of agents to run for each PR (e.g., ["codex", "gemini"]).
	// Defaults to auto-detection if empty.
	Agents []string `toml:"agents"`

	// Reviews maps agent names to review type lists. When set, replaces
	// the ReviewTypes x Agents cross-product with a granular matrix.
	// Example: {"codex": ["security", "review"], "gemini": ["review"]}
	Reviews map[string][]string `toml:"reviews"`

	// ThrottleInterval is the minimum time between reviews of the same PR.
	// If a PR was reviewed within this interval, new pushes are deferred.
	// Default: "1h". Set to "0" to disable throttling.
	ThrottleInterval string `toml:"throttle_interval"`

	// ThrottleBypassUsers is a list of GitHub usernames whose PRs
	// bypass the throttle interval and are always reviewed immediately.
	ThrottleBypassUsers []string `toml:"throttle_bypass_users"`

	// QuietHours configures a recurring daily window during which a
	// stronger per-PR throttle applies to all users, including
	// ThrottleBypassUsers. In-flight reviews still complete and post;
	// only new review enqueues are throttled.
	QuietHours QuietHoursConfig `toml:"quiet_hours"`

	// Model overrides the model for CI reviews (empty = use workflow resolution)
	Model string `toml:"model"`

	// SynthesisAgent is the agent used to synthesize multiple review outputs into one comment.
	// Defaults to the first available agent.
	SynthesisAgent string `toml:"synthesis_agent"`

	// SynthesisBackupAgent is tried when the primary synthesis
	// agent fails. Empty means no backup — failures fall through
	// to raw formatting.
	SynthesisBackupAgent string `toml:"synthesis_backup_agent"`

	// SynthesisModel overrides the model used for synthesis.
	SynthesisModel string `toml:"synthesis_model"`

	// MinSeverity filters out findings below this severity level during synthesis.
	// Valid values: critical, high, medium, low. Empty means no filter (include all).
	MinSeverity string `toml:"min_severity"`

	// CommentMinConfidence filters stated confidence in synthesized GitHub daemon comments.
	// Nil disables the filter; zero includes every confidence.
	CommentMinConfidence *float64 `toml:"comment_min_confidence"`

	// CommentMaxFindings caps structured findings in synthesized GitHub daemon
	// comments. Zero (the default) is unlimited. Stored reviews remain complete.
	CommentMaxFindings int `toml:"comment_max_findings"`

	// CommentShowAll displays all structured findings in CI comments.
	CommentShowAll bool `toml:"comment_show_all"`

	// CommentWhenClean controls new comments when display filters leave no
	// findings. Unset defaults to true, including a zero-valued CIConfig.
	CommentWhenClean *bool `toml:"comment_when_clean"`

	// Panel names a [review.panels.X] panel to run for CI reviews. When set,
	// the CI poller resolves the panel (members + synthesis) from the config
	// loaded off the PR's default branch instead of the agents x review_types
	// matrix. Empty means use the matrix.
	Panel string `toml:"panel"`

	// DiscordWebhookURL posts best-effort Discord notifications for CI job failures.
	// Empty disables Discord notifications.
	DiscordWebhookURL string `toml:"discord_webhook_url" sensitive:"true"`

	// UpsertComments enables updating existing PR comments instead of
	// creating new ones. When true, roborev searches for its marker
	// comment and patches it. Default: false (create a new comment each run).
	UpsertComments bool `toml:"upsert_comments"`

	// IncludeCosts includes token cost estimates in CI PR comment footers.
	// Default: false (omit costs from GitHub comments).
	IncludeCosts bool `toml:"include_costs"`

	// BatchTimeout is how long to wait for all batch jobs to complete before
	// posting results with available reviews. Jobs still running after this
	// timeout are canceled. Default: "15m". Set to "0" to disable.
	BatchTimeout string `toml:"batch_timeout"`

	// CompleteMergedReviews allows in-flight CI panel runs and due review
	// attempts to finish and post their review comment even after the PR
	// merges. Closed unmerged PRs are still canceled. Default: false.
	CompleteMergedReviews bool `toml:"complete_merged_reviews"`

	// GitHub App authentication (optional — comments appear as bot instead of personal account)
	GitHubAppConfig
}

// ResolvedReviewTypes returns the list of review types to use.
// Defaults to ["security"] if empty.
func (c *CIConfig) ResolvedReviewTypes() []string {
	if len(c.ReviewTypes) > 0 {
		return c.ReviewTypes
	}
	return []string{ReviewTypeSecurity}
}

// ResolvedAgents returns the list of agents to use.
// Defaults to [""] (empty = auto-detect) if empty.
func (c *CIConfig) ResolvedAgents() []string {
	if len(c.Agents) > 0 {
		return c.Agents
	}
	return []string{""}
}

// ResolvedReviewMatrix returns (agent, reviewType) pairs.
// If Reviews is set, uses it directly. Otherwise falls back to
// the cross-product of ResolvedAgents() x ResolvedReviewTypes().
func (c *CIConfig) ResolvedReviewMatrix() []AgentReviewType {
	if len(c.Reviews) > 0 {
		return reviewsMapToMatrix(c.Reviews)
	}
	agents := c.ResolvedAgents()
	reviewTypes := c.ResolvedReviewTypes()
	matrix := make(
		[]AgentReviewType, 0, len(agents)*len(reviewTypes),
	)
	for _, rt := range reviewTypes {
		for _, ag := range agents {
			matrix = append(matrix, AgentReviewType{
				Agent:      ag,
				ReviewType: rt,
			})
		}
	}
	return matrix
}

// ResolvedReviewMatrixForRepo returns the review matrix for a RepoCIConfig.
// If Reviews is set, uses it directly. Otherwise falls back to
// the cross-product of Agents x ReviewTypes (which may be empty,
// meaning "use global").
func (c *RepoCIConfig) ResolvedReviewMatrix() []AgentReviewType {
	if c.Reviews != nil {
		// Reviews map is configured — return the resolved matrix
		// even when empty (signals "disable reviews for this repo").
		m := reviewsMapToMatrix(c.Reviews)
		if m == nil {
			return []AgentReviewType{}
		}
		return m
	}
	return nil
}

// ResolveCIReviewMatrix returns the (agent, reviewType) pairs the CI poller
// reviews a pull request with when no CI panel is configured, applying repo
// overrides over global config. Review types are canonicalized and pairs that
// collapse to the same (agent, type) are deduplicated. A repo [ci.reviews] is
// authoritative even when empty (disables reviews).
func ResolveCIReviewMatrix(
	repoCfg *RepoConfig, rawRepoCfg map[string]any, globalCfg *Config,
) []AgentReviewType {
	var matrix []AgentReviewType
	if globalCfg != nil {
		matrix = globalCfg.CI.ResolvedReviewMatrix()
	}
	if repoCfg != nil {
		switch {
		case ExperimentOverridesCIReviews(repoCfg):
			matrix = repoCfg.CI.ResolvedReviewMatrix()
		case ExperimentOverridesCIFlatMatrix(repoCfg):
			matrix = matrixFromFlatOverrides(repoCfg, globalCfg)
		case IsKeyInTOMLFile(rawRepoCfg, "ci.reviews"):
			matrix = repoCfg.CI.ResolvedReviewMatrix()
		case IsKeyInTOMLFile(rawRepoCfg, "ci.agents") ||
			IsKeyInTOMLFile(rawRepoCfg, "ci.review_types"):
			matrix = matrixFromFlatOverrides(repoCfg, globalCfg)
		}
	}
	return CanonicalizeMatrix(matrix)
}

// ResolveCIMatrixMemberReasoning returns the reasoning level the CI poller
// runs one review type of the CI matrix at. A repo [ci].reasoning applies to
// every type, falling back to "thorough" when it is invalid, unless a project
// panel reasoning override is set; otherwise each type resolves its own level.
func ResolveCIMatrixMemberReasoning(
	repoCfg *RepoConfig, globalCfg *Config, reviewType string,
) (string, error) {
	if globalCfg.PanelReasoningOverride() == "" && repoCfg != nil &&
		strings.TrimSpace(repoCfg.CI.Reasoning) != "" {
		reasoning, err := ResolveCIReasoning("", repoCfg, globalCfg)
		if err != nil {
			return "thorough", nil
		}
		return reasoning, nil
	}
	return ResolveCIReviewReasoningForType("", repoCfg, globalCfg, reviewType)
}

// matrixFromFlatOverrides builds the matrix from the repo's flat agents/
// review_types lists, falling back to global lists for the unset dimension.
func matrixFromFlatOverrides(repoCfg *RepoConfig, globalCfg *Config) []AgentReviewType {
	reviewTypes := ResolveCIReviewTypes("", repoCfg, globalCfg)
	agents := ResolveCIAgents("", repoCfg, globalCfg)
	matrix := make([]AgentReviewType, 0, len(reviewTypes)*len(agents))
	for _, rt := range reviewTypes {
		for _, ag := range agents {
			matrix = append(matrix, AgentReviewType{Agent: ag, ReviewType: rt})
		}
	}
	return matrix
}

// CanonicalizeMatrix canonicalizes review types (e.g. "review" -> "default")
// and removes entries that collapse to the same (agent, type) pair.
func CanonicalizeMatrix(matrix []AgentReviewType) []AgentReviewType {
	seen := make(map[string]bool, len(matrix))
	canonical := matrix[:0]
	for _, m := range matrix {
		rt := m.ReviewType
		if rt != "" && IsDefaultReviewType(rt) {
			rt = ReviewTypeDefault
		}
		key := m.Agent + "|" + rt
		if seen[key] {
			continue
		}
		seen[key] = true
		canonical = append(canonical, AgentReviewType{Agent: m.Agent, ReviewType: rt})
	}
	return canonical
}

// reviewsMapToMatrix converts a Reviews map to a sorted slice of
// AgentReviewType pairs. Agents are sorted alphabetically; review
// types preserve their declared order within each agent.
func reviewsMapToMatrix(
	reviews map[string][]string,
) []AgentReviewType {
	agents := make([]string, 0, len(reviews))
	for agent := range reviews {
		agents = append(agents, agent)
	}
	slices.Sort(agents)

	var matrix []AgentReviewType
	for _, agent := range agents {
		for _, rt := range reviews[agent] {
			matrix = append(matrix, AgentReviewType{
				Agent:      agent,
				ReviewType: rt,
			})
		}
	}
	return matrix
}

// ResolvedThrottleInterval returns the minimum time between reviews
// of the same PR. Defaults to 1h if empty or unparseable.
// Returns 0 (disabled) if explicitly set to "0".
func (c *CIConfig) ResolvedThrottleInterval() time.Duration {
	if c.ThrottleInterval == "" {
		return time.Hour
	}
	if c.ThrottleInterval == "0" {
		return 0
	}
	d, err := time.ParseDuration(c.ThrottleInterval)
	if err != nil || d < 0 {
		return time.Hour
	}
	return d
}

// ResolvedBatchTimeout returns how long to wait for all batch jobs
// before posting early with available results. Default: 15 minutes.
// Returns 0 (disabled) if explicitly set to "0".
func (c *CIConfig) ResolvedBatchTimeout() time.Duration {
	const defaultTimeout = 15 * time.Minute
	if c.BatchTimeout == "" {
		return defaultTimeout
	}
	if c.BatchTimeout == "0" {
		return 0
	}
	d, err := time.ParseDuration(c.BatchTimeout)
	if err != nil || d < 0 {
		return defaultTimeout
	}
	return d
}

// QuietHoursConfig configures the [ci.quiet_hours] window. The feature is
// enabled only when both Start and End are set.
type QuietHoursConfig struct {
	// Start is the window start as "HH:MM" (24-hour clock).
	Start string `toml:"start"`

	// End is the window end as "HH:MM". When Start > End the window
	// wraps past midnight (e.g. 23:00-05:00).
	End string `toml:"end"`

	// Timezone is an IANA location name (e.g. "US/Central") in which
	// the window is evaluated. Empty means machine local time.
	Timezone string `toml:"timezone"`

	// ThrottleInterval is the per-PR minimum time between reviews while
	// the window is active. Default: "1h". "0" makes quiet hours a
	// no-op (a zero interval never exceeds the base throttle).
	ThrottleInterval string `toml:"throttle_interval"`

	// BypassUsers lists GitHub usernames that bypass the additional
	// quiet-hours throttle. Matching is case-insensitive.
	BypassUsers []string `toml:"bypass_users"`
}

// QuietHoursWindow is a parsed, validated quiet-hours window.
type QuietHoursWindow struct {
	start int // minutes since midnight
	end   int
	loc   *time.Location

	// Interval is the per-PR minimum time between reviews while the
	// window is active.
	Interval time.Duration
}

// Resolve parses and validates the quiet-hours config. It returns
// (nil, nil) when the feature is disabled: Start and End both unset, or
// Start == End (a zero-length window, not 24h). Invalid values return an
// error; callers should treat an error as disabled so a typo never
// throttles harder than configured.
func (q *QuietHoursConfig) Resolve() (*QuietHoursWindow, error) {
	if q.Start == "" && q.End == "" {
		return nil, nil
	}
	if q.Start == "" || q.End == "" {
		return nil, fmt.Errorf(
			"start and end must both be set (start=%q end=%q)",
			q.Start, q.End)
	}
	start, err := parseClockMinutes(q.Start)
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	end, err := parseClockMinutes(q.End)
	if err != nil {
		return nil, fmt.Errorf("end: %w", err)
	}
	if start == end {
		return nil, nil
	}
	// time.LoadLocation("") returns UTC, so empty must be special-cased
	// to machine local time.
	loc := time.Local
	if q.Timezone != "" {
		loc, err = time.LoadLocation(q.Timezone)
		if err != nil {
			return nil, fmt.Errorf("timezone: %w", err)
		}
	}
	interval := time.Hour
	if q.ThrottleInterval != "" {
		interval, err = time.ParseDuration(q.ThrottleInterval)
		if err != nil {
			return nil, fmt.Errorf("throttle_interval: %w", err)
		}
		if interval < 0 {
			return nil, fmt.Errorf(
				"throttle_interval: negative duration %q",
				q.ThrottleInterval)
		}
	}
	return &QuietHoursWindow{
		start: start, end: end, loc: loc, Interval: interval,
	}, nil
}

// Active reports whether t falls inside the window: start inclusive, end
// exclusive, evaluated on the wall clock in the window's timezone.
func (w *QuietHoursWindow) Active(t time.Time) bool {
	lt := t.In(w.loc)
	m := lt.Hour()*60 + lt.Minute()
	if w.start < w.end {
		return m >= w.start && m < w.end
	}
	return m >= w.start || m < w.end
}

// parseClockMinutes parses a "HH:MM" 24-hour clock time into minutes
// since midnight.
func parseClockMinutes(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("invalid clock time %q (want HH:MM)", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// IsBypassed reports whether the given GitHub login bypasses the additional
// quiet-hours throttle. Comparison is case-insensitive.
func (q *QuietHoursConfig) IsBypassed(login string) bool {
	return containsUsername(q.BypassUsers, login)
}

func containsUsername(users []string, login string) bool {
	lower := strings.ToLower(login)
	for _, user := range users {
		if strings.ToLower(user) == lower {
			return true
		}
	}
	return false
}

// IsThrottleBypassed reports whether the given GitHub login is in
// the ThrottleBypassUsers list. Comparison is case-insensitive.
func (c *CIConfig) IsThrottleBypassed(login string) bool {
	return containsUsername(c.ThrottleBypassUsers, login)
}

// ciAuthorAssociations lists GitHub's author_association values.
var ciAuthorAssociations = []string{
	"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR",
	"FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE",
}

// IsPRAuthorAllowed reports whether AllowedAuthors or
// AllowedAuthorAssociations admit this author. With no author filter
// configured, every author is allowed. When AllowCodeowners is set, an
// author this reports as not allowed may still be a code owner; the caller
// checks CODEOWNERS.
func (c *CIConfig) IsPRAuthorAllowed(login, association string) bool {
	if len(c.AllowedAuthors) == 0 && len(c.AllowedAuthorAssociations) == 0 && !c.AllowCodeowners {
		return true
	}
	if login != "" && containsUsername(c.AllowedAuthors, login) {
		return true
	}
	return association != "" && slices.ContainsFunc(c.AllowedAuthorAssociations, func(a string) bool {
		return strings.EqualFold(strings.TrimSpace(a), association)
	})
}

// IsPRBranchAllowed reports whether CI may review a PR whose head branch is
// branch. ExcludeBranches wins over IncludeBranches; an empty
// IncludeBranches allows every branch that is not excluded.
func (c *CIConfig) IsPRBranchAllowed(branch string) bool {
	if matchCIBranch(c.ExcludeBranches, branch) {
		return false
	}
	return len(c.IncludeBranches) == 0 || matchCIBranch(c.IncludeBranches, branch)
}

// matchCIBranch reports whether branch matches any pattern. Patterns use
// path.Match syntax, except that * and ? also match "/", as in
// `git branch --list`, so "dependabot/*" matches "dependabot/npm/lodash".
// Git forbids NUL in ref names, so it stands in for "/" on both sides.
func matchCIBranch(patterns []string, branch string) bool {
	if branch == "" {
		return false
	}
	name := strings.ReplaceAll(branch, "/", "\x00")
	for _, pattern := range patterns {
		pattern = strings.ReplaceAll(strings.TrimSpace(pattern), "/", "\x00")
		if ok, err := path.Match(pattern, name); err == nil && ok {
			return true
		}
	}
	return false
}

func validateCIPRFilters(ci CIConfig) error {
	if err := validateCIRepoPatterns(ci); err != nil {
		return err
	}
	for _, filter := range []struct {
		key      string
		patterns []string
	}{
		{"include_branches", ci.IncludeBranches},
		{"exclude_branches", ci.ExcludeBranches},
	} {
		for _, pattern := range filter.patterns {
			if _, err := path.Match(strings.TrimSpace(pattern), ""); err != nil {
				return fmt.Errorf("%s: invalid pattern %q: %w", filter.key, pattern, err)
			}
		}
	}
	for _, association := range ci.AllowedAuthorAssociations {
		if !slices.Contains(ciAuthorAssociations, strings.ToUpper(strings.TrimSpace(association))) {
			return fmt.Errorf("allowed_author_associations: unknown value %q (valid: %s)",
				association, strings.Join(ciAuthorAssociations, ", "))
		}
	}
	return nil
}

func validateCIRepoPatterns(ci CIConfig) error {
	for _, entry := range ci.Repos {
		owner, repo, ok := strings.Cut(entry, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(entry, " \t\r\n") {
			return fmt.Errorf("repos: invalid entry %q (expected owner/repo)", entry)
		}
		if strings.ContainsAny(owner, "*?[") {
			return fmt.Errorf("repos: invalid entry %q (owner must not contain wildcards)", entry)
		}
		if _, err := path.Match(repo, ""); err != nil {
			return fmt.Errorf("repos: invalid pattern %q: %w", entry, err)
		}
	}
	for _, entry := range ci.ExcludeRepos {
		owner, repo, ok := strings.Cut(entry, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(entry, " \t\r\n") {
			return fmt.Errorf("exclude_repos: invalid entry %q (expected owner/repo)", entry)
		}
		if _, err := path.Match(entry, ""); err != nil {
			return fmt.Errorf("exclude_repos: invalid pattern %q: %w", entry, err)
		}
	}
	return nil
}

// ResolvedMaxRepos returns the maximum number of repos to poll.
// Defaults to 100 if not set or non-positive.
func (c *CIConfig) ResolvedMaxRepos() int {
	if c.MaxRepos > 0 {
		return c.MaxRepos
	}
	return 100
}

const (
	defaultPollInterval        = 5 * time.Minute
	minPollInterval            = 30 * time.Second
	defaultRepoRefreshInterval = 5 * time.Minute
	minRepoRefreshInterval     = 30 * time.Second
)

// ResolvedPollInterval returns how often the CI poller checks for PRs.
// Defaults to 5m if empty, unparseable, or below the 30s minimum.
func (c *CIConfig) ResolvedPollInterval() time.Duration {
	if c == nil || c.PollInterval == "" {
		return defaultPollInterval
	}
	d, err := time.ParseDuration(c.PollInterval)
	if err != nil || d < minPollInterval {
		return defaultPollInterval
	}
	return d
}

// ResolvedRepoRefreshInterval returns how often wildcard repository discovery
// and exact-repo canonicalization re-query GitHub. Defaults to 5m if empty,
// unparseable, or below the 30s minimum.
func (c *CIConfig) ResolvedRepoRefreshInterval() time.Duration {
	if c == nil || c.RepoRefreshInterval == "" {
		return defaultRepoRefreshInterval
	}
	d, err := time.ParseDuration(c.RepoRefreshInterval)
	if err != nil || d < minRepoRefreshInterval {
		return defaultRepoRefreshInterval
	}
	return d
}

// RepoCIConfig holds per-repo CI overrides (used by the CI poller for this repo).
// These override the global [ci] settings when reviewing this specific repo.
type RepoCIConfig struct {
	Check   *bool `toml:"check" comment:"Check CI findings before posting."`
	Label   *bool `toml:"label" comment:"Label checked CI findings for folding."`
	Rewrite *bool `toml:"rewrite" comment:"Rewrite checked CI findings in plain words."`

	// ReviewDefaultBranch can turn off default-branch commit reviews for this repo.
	ReviewDefaultBranch *bool `toml:"review_default_branch" comment:"Set false to skip CI reviews of commits landing on this repo's default branch."`

	// Agents overrides the list of agents for CI reviews of this repo.
	Agents []string `toml:"agents" comment:"Override the agents used by CI for this repo."`

	// ReviewTypes overrides the list of review types for CI reviews of this repo.
	ReviewTypes []string `toml:"review_types" comment:"Override the review types used by CI for this repo."`

	// Reviews maps agent names to review type lists. When set, replaces
	// the ReviewTypes x Agents cross-product for this repo.
	Reviews map[string][]string `toml:"reviews" comment:"Explicit CI review matrix for this repo: agent name to review types."`

	// Panel names a [review.panels.X] panel to run for CI reviews of this repo,
	// overriding the agents x review_types matrix.
	Panel string `toml:"panel" comment:"Named [review.panels.X] panel for CI."`

	// Reasoning overrides the reasoning level for CI reviews.
	Reasoning string `toml:"reasoning" comment:"Override the CI reasoning level for this repo. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`

	// MinSeverity overrides the minimum severity filter for CI synthesis.
	MinSeverity string `toml:"min_severity" comment:"Override the minimum CI severity included in synthesized output."`

	// CommentMinConfidence overrides the global floor; zero disables it.
	CommentMinConfidence *float64 `toml:"comment_min_confidence" comment:"Minimum recorded synthesis confidence in GitHub daemon comments (0..1). Unset inherits the global floor. Zero disables filtering."`

	// CommentMaxFindings overrides the global cap; an explicit zero disables it.
	CommentMaxFindings *int `toml:"comment_max_findings" comment:"Maximum structured findings in synthesized GitHub daemon comments; zero is unlimited."`

	// CommentShowAll overrides whether structured comments show all findings.
	CommentShowAll *bool `toml:"comment_show_all" comment:"Show all findings in CI comments."`

	// CommentWhenClean overrides whether display-clean synthesis creates comments.
	CommentWhenClean *bool `toml:"comment_when_clean" comment:"Post synthesized GitHub daemon comments when no findings survive display filters. Default: true."`

	// UpsertComments overrides the global ci.upsert_comments setting.
	// Use a pointer so we can distinguish "not set" from "explicitly false".
	UpsertComments *bool `toml:"upsert_comments" comment:"Override whether CI updates an existing PR comment instead of creating a new one."`

	// IncludeCosts overrides the global ci.include_costs setting.
	// Use a pointer so we can distinguish "not set" from "explicitly false".
	IncludeCosts *bool `toml:"include_costs" comment:"Override whether CI PR comments include token cost estimates."`
}

func validateCIReviewTypes(
	reviewTypes []string,
	reviews map[string][]string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) error {
	if len(reviewTypes) > 0 {
		if _, err := ValidateReviewTypesFromConfig(
			reviewTypes, repoCfg, globalCfg,
		); err != nil {
			return fmt.Errorf("ci.review_types: %w", err)
		}
	}
	for _, agentName := range slices.Sorted(maps.Keys(reviews)) {
		if len(reviews[agentName]) == 0 {
			continue
		}
		if _, err := ValidateReviewTypesFromConfig(
			reviews[agentName], repoCfg, globalCfg,
		); err != nil {
			return fmt.Errorf("ci.reviews.%s: %w", agentName, err)
		}
	}
	return nil
}

// ResolveCIAgents determines which agents to use for CI review execution.
// Priority: explicit CSV flag > repo [ci].agents > global [ci].agents > [""].
func ResolveCIAgents(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) []string {
	if explicit != "" {
		return splitTrimmedCSV(explicit)
	}
	if _, ok := experimentOverlayValue(repoCfg, "ci", "agents"); ok {
		if len(repoCfg.CI.Agents) == 0 {
			return []string{""}
		}
		return repoCfg.CI.Agents
	}
	var repoAgents []string
	if repoCfg != nil {
		repoAgents = repoCfg.CI.Agents
	}
	var globalAgents []string
	if globalCfg != nil {
		globalAgents = globalCfg.CI.Agents
	}
	return resolveSlice([]string{""}, repoAgents, globalAgents)
}

// ResolveCIReviewTypes determines which review types to use for CI review execution.
// Priority: explicit CSV flag > repo [ci].review_types > global [ci].review_types > ["security"].
func ResolveCIReviewTypes(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) []string {
	if explicit != "" {
		return splitTrimmedCSV(explicit)
	}
	if _, ok := experimentOverlayValue(repoCfg, "ci", "review_types"); ok {
		if len(repoCfg.CI.ReviewTypes) == 0 {
			return []string{ReviewTypeSecurity}
		}
		return repoCfg.CI.ReviewTypes
	}
	var repoTypes []string
	if repoCfg != nil {
		repoTypes = repoCfg.CI.ReviewTypes
	}
	var globalTypes []string
	if globalCfg != nil {
		globalTypes = globalCfg.CI.ReviewTypes
	}
	return resolveSlice([]string{ReviewTypeSecurity}, repoTypes, globalTypes)
}

// ResolveCIReasoning determines the reasoning level for CI review execution.
// Priority: explicit > project panel override > repo [ci].reasoning > project default > "thorough".
func ResolveCIReasoning(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (string, error) {
	var repoVal string
	if repoCfg != nil {
		repoVal = repoCfg.CI.Reasoning
	}
	if value, ok := experimentOverlayString(repoCfg, "ci", "reasoning"); ok {
		return resolveNormalized("thorough", NormalizeReasoning, explicit,
			globalCfg.PanelReasoningOverride(), value)
	}
	var projectVal string
	if globalCfg != nil {
		projectVal = globalCfg.project.ReviewReasoning
	}
	return resolveNormalized("thorough", NormalizeReasoning, explicit,
		globalCfg.PanelReasoningOverride(), repoVal, projectVal)
}

// ResolveCIReviewReasoningForType determines the reasoning level for one CI
// review. An explicit CLI value or repository [ci].reasoning applies to every
// type. A project panel policy overrides repository and type defaults. Otherwise
// a custom type may supply its own reasoning before the project default and
// CI fallback to "thorough".
func ResolveCIReviewReasoningForType(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
	reviewType string,
) (string, error) {
	var repoVal string
	if repoCfg != nil {
		repoVal = repoCfg.CI.Reasoning
	}
	if strings.TrimSpace(explicit) != "" || globalCfg.PanelReasoningOverride() != "" || strings.TrimSpace(repoVal) != "" {
		return ResolveCIReasoning(explicit, repoCfg, globalCfg)
	}
	if resolved, ok := ResolveCustomReviewTypeFromConfig(
		reviewType, repoCfg, globalCfg,
	); ok && strings.TrimSpace(resolved.Spec.Reasoning) != "" {
		return NormalizeReasoning(resolved.Spec.Reasoning)
	}
	return ResolveCIReasoning("", repoCfg, globalCfg)
}

// ResolveCIMinSeverity determines the synthesis severity filter for CI review execution.
// Priority: explicit > repo [ci].min_severity > global [ci].min_severity > "".
func ResolveCIMinSeverity(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (string, error) {
	var repoVal string
	if repoCfg != nil {
		repoVal = repoCfg.CI.MinSeverity
	}
	if value, ok := experimentOverlayString(repoCfg, "ci", "min_severity"); ok {
		if value == "" {
			return "", nil
		}
		return NormalizeMinSeverity(value)
	}
	var globalVal string
	if globalCfg != nil {
		globalVal = globalCfg.CI.MinSeverity
	}
	return resolveNormalized("", NormalizeMinSeverity, explicit, repoVal, globalVal)
}

// ResolveCIPanelName resolves the named CI panel while preserving an explicit
// empty experiment value, which selects the implicit matrix.
func ResolveCIPanelName(repoCfg *RepoConfig, globalCfg *Config) string {
	if value, ok := experimentOverlayString(repoCfg, "ci", "panel"); ok {
		return value
	}
	if repoCfg != nil && strings.TrimSpace(repoCfg.CI.Panel) != "" {
		return strings.TrimSpace(repoCfg.CI.Panel)
	}
	if globalCfg != nil {
		return strings.TrimSpace(globalCfg.CI.Panel)
	}
	return ""
}

// ResolveCISynthesisAgent determines the synthesis agent for CI review execution.
// Priority: explicit > global [ci].synthesis_agent > "".
func ResolveCISynthesisAgent(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) string {
	var globalVal string
	if globalCfg != nil {
		globalVal = strings.TrimSpace(globalCfg.CI.SynthesisAgent)
	}
	_ = repoCfg
	return resolve("", strings.TrimSpace(explicit), globalVal)
}

// ResolveCISynthesisModel returns the synthesis model override.
// Priority: explicit > scoped project override > global [ci].synthesis_model.
// An empty result leaves model selection to the synthesis agent.
func ResolveCISynthesisModel(explicit string, globalCfg *Config) string {
	if globalCfg == nil {
		return strings.TrimSpace(explicit)
	}
	return resolve("", strings.TrimSpace(explicit),
		strings.TrimSpace(globalCfg.project.SynthesisModel),
		strings.TrimSpace(globalCfg.CI.SynthesisModel))
}

func resolveCIBool(
	defaultVal bool,
	repoCfg *RepoConfig,
	globalCfg *Config,
	repoField func(*RepoCIConfig) *bool,
	globalField func(*CIConfig) *bool,
) bool {
	var repoVal, globalVal *bool
	if repoCfg != nil {
		repoVal = repoField(&repoCfg.CI)
	}
	if globalCfg != nil {
		globalVal = globalField(&globalCfg.CI)
	}
	return resolveBool(defaultVal, repoVal, globalVal)
}

// ResolveCIUpsertComments determines whether CI should update an existing PR comment.
// Priority: repo [ci].upsert_comments > global [ci].upsert_comments > false.
func ResolveCIUpsertComments(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.UpsertComments },
		func(c *CIConfig) *bool { return &c.UpsertComments })
}

// ResolveCIIncludeCosts determines whether CI PR comments should include costs.
// Priority: repo [ci].include_costs > global [ci].include_costs > false.
func ResolveCIIncludeCosts(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.IncludeCosts },
		func(c *CIConfig) *bool { return &c.IncludeCosts })
}

// ResolveCIWorkflowAgents determines which agents to encode into a generated CI workflow.
// Priority: explicit CSV flag > repo [ci].agents > repo agent > global [ci].agents > global default_agent > ["codex"].
func ResolveCIWorkflowAgents(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) []string {
	if agents := splitTrimmedCSV(explicit); len(agents) > 0 {
		return agents
	}
	var repoCIAgents []string
	var repoAgent []string
	if repoCfg != nil {
		repoCIAgents = repoCfg.CI.Agents
		repoAgent = singleTrimmedValue(repoCfg.Agent)
	}
	var globalCIAgents []string
	var globalAgent []string
	if globalCfg != nil {
		globalCIAgents = globalCfg.CI.Agents
		globalAgent = singleTrimmedValue(globalCfg.DefaultAgent)
	}
	return resolveSlice(
		[]string{"codex"},
		repoCIAgents,
		repoAgent,
		globalCIAgents,
		globalAgent,
	)
}

// ResolveCICheck lets the repository override the global checker switch.
func ResolveCICheck(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.Check },
		func(c *CIConfig) *bool { return &c.Check })
}

// ResolveCIReviewDefaultBranch reports whether the CI poller reviews commits
// that land on the repository's default branch. The global switch enables the
// feature; a repository can only turn it off.
func ResolveCIReviewDefaultBranch(repoCfg *RepoConfig, globalCfg *Config) bool {
	if globalCfg == nil || !globalCfg.CI.ReviewDefaultBranch {
		return false
	}
	if repoCfg != nil && repoCfg.CI.ReviewDefaultBranch != nil {
		return *repoCfg.CI.ReviewDefaultBranch
	}
	return true
}

// ResolveCIRewrite lets the repository override the global rewrite switch.
func ResolveCIRewrite(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.Rewrite },
		func(c *CIConfig) *bool { return &c.Rewrite })
}

// ResolveCILabel lets the repository override the global label switch.
func ResolveCILabel(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.Label },
		func(c *CIConfig) *bool { return &c.Label })
}

// ResolveCICommentMaxFindings resolves the display cap. A repository zero
// explicitly restores unlimited findings instead of inheriting the global cap.
func ResolveCICommentMaxFindings(repoCfg *RepoConfig, globalCfg *Config) int {
	if repoCfg != nil && repoCfg.CI.CommentMaxFindings != nil {
		return *repoCfg.CI.CommentMaxFindings
	}
	if globalCfg != nil {
		return globalCfg.CI.CommentMaxFindings
	}
	return 0
}

// ResolveCICommentWhenClean resolves the display-clean publication policy.
func ResolveCICommentWhenClean(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(true, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.CommentWhenClean },
		func(c *CIConfig) *bool { return c.CommentWhenClean })
}

// validateCICommentMaxFindings is shared by explicit validation and global
// daemon-section loading, saving, and watcher reloads.
func validateCICommentMaxFindings(value int) error {
	if value < 0 {
		return fmt.Errorf("ci.comment_max_findings must be non-negative")
	}
	return nil
}

// ResolveCICommentMinConfidence resolves the publication floor; repo zero resets it.
func ResolveCICommentMinConfidence(repoCfg *RepoConfig, globalCfg *Config) float64 {
	if repoCfg != nil && repoCfg.CI.CommentMinConfidence != nil {
		return *repoCfg.CI.CommentMinConfidence
	}
	if globalCfg != nil && globalCfg.CI.CommentMinConfidence != nil {
		return *globalCfg.CI.CommentMinConfidence
	}
	return 0
}

func validateCICommentMinConfidence(value *float64) error {
	if value != nil && (math.IsNaN(*value) || *value < 0 || *value > 1) {
		return fmt.Errorf("ci.comment_min_confidence must be finite and between 0 and 1")
	}
	return nil
}

// ResolveCICommentShowAll resolves the comment display override.
func ResolveCICommentShowAll(repoCfg *RepoConfig, globalCfg *Config) bool {
	return resolveCIBool(false, repoCfg, globalCfg,
		func(c *RepoCIConfig) *bool { return c.CommentShowAll },
		func(c *CIConfig) *bool { return &c.CommentShowAll })
}
