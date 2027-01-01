package config

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
	tomlv2 "github.com/pelletier/go-toml/v2"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/configedit"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/requestsigning"
	"go.kenn.io/roborev/internal/secretfile"
)

// ConfigParseError is returned when .roborev.toml exists but
// contains invalid TOML. Callers can check with errors.As.
type ConfigParseError struct {
	Ref string
	Err error
}

func (e *ConfigParseError) Error() string {
	return fmt.Sprintf("parse .roborev.toml at %s: %v", e.Ref, e.Err)
}

func (e *ConfigParseError) Unwrap() error { return e.Err }

// IsConfigParseError reports whether err (or any error in its chain)
// is a ConfigParseError.
func IsConfigParseError(err error) bool {
	if _, ok := errors.AsType[*ConfigParseError](err); ok {
		return true
	}
	var syntaxErr toml.ParseError
	return errors.As(err, &syntaxErr)
}

type experimentConfigError struct {
	err error
}

func (e *experimentConfigError) Error() string { return e.err.Error() }
func (e *experimentConfigError) Unwrap() error { return e.err }

// IsExperimentConfigError reports whether err identifies an invalid
// experiment definition or an invalid materialized experiment overlay.
func IsExperimentConfigError(err error) bool {
	var configErr *experimentConfigError
	return errors.As(err, &configErr)
}

func markExperimentConfigError(err error) error {
	if err == nil || IsExperimentConfigError(err) {
		return err
	}
	return &experimentConfigError{err: err}
}

type configValidationError struct {
	err error
}

func (e *configValidationError) Error() string { return e.err.Error() }
func (e *configValidationError) Unwrap() error { return e.err }

// IsConfigValidationError reports whether err came from Config.Validate or
// RepoConfig.Validate rather than from parsing or reading a config file.
func IsConfigValidationError(err error) bool {
	var validationErr *configValidationError
	return errors.As(err, &validationErr)
}

func markConfigValidationError(err error) error {
	if err == nil || IsConfigValidationError(err) {
		return err
	}
	return &configValidationError{err: err}
}

// Kata hook finding publication modes.
const (
	KataFindingsComments = "comments"
	KataFindingsSummary  = "summary"
)

// HookConfig defines a hook that runs on review events
type HookConfig struct {
	Event    string   `toml:"event"`                // "review.failed", "review.completed", "review.*"
	Branches []string `toml:"branches"`             // optional branch globs (path.Match); empty = all branches
	Sources  []string `toml:"sources"`              // optional job sources such as "ci"; empty = every review
	Command  string   `toml:"command"`              // shell command with {var} templates
	Type     string   `toml:"type"`                 // "beads", "kata", or "webhook"; empty or "command" runs Command
	URL      string   `toml:"url" sensitive:"true"` // webhook destination URL when Type is "webhook"
	Project  string   `toml:"project"`              // kata: project name (defaults to .kata.toml binding)
	Labels   []string `toml:"labels"`               // kata: extra labels (roborev is always added)
	Priority *int     `toml:"priority"`             // kata: issue priority (0..4); nil = kata default
	Findings string   `toml:"findings"`             // kata: "" (legacy issue body), "comments" (one comment per finding), or "summary"
}

func validateHooks(hooks []HookConfig) error {
	for i, h := range hooks {
		f := strings.TrimSpace(h.Findings)
		if f == "" {
			continue
		}
		if h.Type != "kata" {
			return fmt.Errorf("hooks[%d].findings is only valid when type = \"kata\"", i)
		}
		if f != KataFindingsComments && f != KataFindingsSummary {
			return fmt.Errorf("hooks[%d].findings must be %q or %q, got %q", i, KataFindingsComments, KataFindingsSummary, h.Findings)
		}
	}
	return nil
}

type AdvancedConfig struct {
	TasksEnabled bool `toml:"tasks_enabled" comment:"Enable the advanced Tasks workflow in the TUI."` // Enables advanced TUI tasks workflow
}

type AgentHookConfig struct {
	TurnThreshold         int    `toml:"turn_threshold" comment:"Stop hook threshold; 0 disables Stop-based prompting."`
	CommitThreshold       int    `toml:"commit_threshold" comment:"PostToolUse commit threshold; 0 disables commit-based prompting."`
	FailedReviewThreshold int    `toml:"failed_review_threshold" comment:"Open failed roborev review threshold; 0 disables review-based prompting."`
	Instruction           string `toml:"instruction" comment:"Instruction emitted when the agent hook decides a review/fix pass is needed. Empty uses the built-in instruction."`
}

type DroidHookConfig struct {
	TurnThreshold         int    `toml:"turn_threshold" comment:"Stop hook threshold; 0 disables Stop-based prompting."`
	CommitThreshold       int    `toml:"commit_threshold" comment:"PostToolUse commit threshold; 0 disables commit-based prompting."`
	FailedReviewThreshold int    `toml:"failed_review_threshold" comment:"Open failed roborev review threshold; 0 disables review-based prompting."`
	Instruction           string `toml:"instruction" comment:"Instruction emitted when the Droid hook decides a review/fix pass is needed. Empty uses the built-in instruction."`
}
type CodexConfig struct {
	DisableReviewSkills    bool `toml:"disable_review_skills" comment:"Disable Codex skill instructions for review jobs."`
	IgnoreReviewUserConfig bool `toml:"ignore_review_user_config" comment:"Pass --ignore-user-config to Codex for reviews and non-agentic stored-prompt jobs."`
	// Config holds passthrough Codex options that ConfigOverrideArgs flattens
	// into `-c key=value` overrides on every Codex job (see ConfigOverrideArgs).
	Config map[string]any `toml:"config" comment:"Codex config injected as -c overrides on every Codex job (e.g. model_provider and [agent.codex.config.model_providers.*]). Survives --ignore-user-config."`
}

type PiConfig struct {
	JSONSchemaExtension string   `toml:"jsonschemaextension" comment:"Pi extension source for classifier JSON schema output."`
	LaunchArgs          []string `toml:"launch_args" comment:"Additional arguments prepended to every Pi invocation."`
}

type GrokConfig struct {
	Sandbox string `toml:"sandbox" comment:"Grok sandbox profile for non-agentic reviews: read-only, workspace, off, or a custom ~/.grok/sandbox.toml profile. Unset uses read-only and retries under workspace if Grok refuses to start it."`
}

type AgentConfig struct {
	Codex CodexConfig `toml:"codex"`
	Grok  GrokConfig  `toml:"grok"`
	Pi    PiConfig    `toml:"pi"`
}

type CostConfig struct {
	Endpoint string `toml:"endpoint" comment:"HTTP usage endpoint template for cost/token lookup. Use {session_id}; leave empty for the AgentsView URL or CLI provider."`
	Timeout  string `toml:"timeout" comment:"Timeout for HTTP usage endpoint lookups."`
}

const WebAuthModeProxy = "proxy"

// TUIConfig holds terminal UI preferences. Unset filters default to on.
type TUIConfig struct {
	FilterRepo     *bool  `toml:"filter_repo" comment:"Filter the TUI queue to the current repo on startup (default: true)."`
	FilterBranch   *bool  `toml:"filter_branch" comment:"Filter the TUI queue to the current branch on startup (default: true)."`
	SplitListWidth int    `toml:"split_list_width" comment:"Border-box width of the split-screen queue pane; 0 uses the automatic width."`
	Layout         string `toml:"layout" comment:"Queue layout on startup: split, stacked, or empty to choose by terminal size. L still switches it for the session."`
}

type WebConfig struct {
	Enabled        bool     `toml:"enabled" comment:"Serve the browser application on a separate listener."`
	Listen         string   `toml:"listen" comment:"Browser listener address. Port 0 reuses the last automatic port for this data directory when available, or picks a free one. Non-loopback requires allowed_origins and a token or auth_key."`
	PublicOrigin   string   `toml:"public_origin" comment:"Exact HTTPS browser origin used by a reverse proxy."`
	AllowedOrigins []string `toml:"allowed_origins" comment:"Exact HTTP or HTTPS browser origins. Requires a token or auth_key."`
	BasePath       string   `toml:"base_path" comment:"Optional browser routing prefix; not a same-origin security boundary."`
	AuthMode       string   `toml:"auth_mode" comment:"Browser admission mode. Set proxy to trust an external access boundary."`
	AuthToken      string   `toml:"auth_token" sensitive:"true" comment:"Token exchanged for a process-local browser session."`
	AuthTokenFile  string   `toml:"auth_token_file" comment:"Host-local file containing the browser auth token."`
}

// DaemonTLSConfig enables mutual TLS on the daemon's TCP API listener with
// operator-supplied certificates.
type DaemonTLSConfig struct {
	CAFile         string `toml:"ca_file" comment:"Absolute path to the CA certificate that signs the daemon and client certificates. Setting it enables mutual TLS on the daemon's TCP listener. Requires daemon restart."`
	CertFile       string `toml:"cert_file" comment:"Absolute path to the daemon's TLS server certificate."`
	KeyFile        string `toml:"key_file" comment:"Absolute or ~/ path to the daemon's TLS server private key."`
	ClientCertFile string `toml:"client_cert_file" comment:"Absolute path to the client certificate roborev commands present to the daemon."`
	ClientKeyFile  string `toml:"client_key_file" comment:"Absolute or ~/ path to the private key for client_cert_file."`
}

// Enabled reports whether mutual TLS is configured.
func (c DaemonTLSConfig) Enabled() bool {
	return c.CAFile != ""
}

// Validate rejects partial mutual TLS settings. The daemon checks cert_file
// and key_file when it starts, because a client-only config omits them.
func (c DaemonTLSConfig) Validate() error {
	// Key files are private secret files, which also accept ~/ for the home directory.
	for _, file := range []struct {
		key, path string
		homeOK    bool
	}{
		{"ca_file", c.CAFile, false},
		{"cert_file", c.CertFile, false},
		{"key_file", c.KeyFile, true},
		{"client_cert_file", c.ClientCertFile, false},
		{"client_key_file", c.ClientKeyFile, true},
	} {
		if file.homeOK && strings.HasPrefix(file.path, "~/") {
			continue
		}
		if file.path != "" && !filepath.IsAbs(file.path) {
			return fmt.Errorf("daemon_tls.%s must be an absolute path", file.key)
		}
	}
	if !c.Enabled() {
		if c.CertFile != "" || c.KeyFile != "" || c.ClientCertFile != "" || c.ClientKeyFile != "" {
			return errors.New("daemon_tls.ca_file is required when certificate files are set")
		}
		return nil
	}
	if c.ClientCertFile == "" || c.ClientKeyFile == "" {
		return errors.New("daemon_tls.client_cert_file and client_key_file are required with ca_file")
	}
	if (c.CertFile == "") != (c.KeyFile == "") {
		return errors.New("daemon_tls.cert_file and key_file must be set together")
	}
	return nil
}

// MCPConfig controls the Model Context Protocol endpoint served by
// the daemon.
type MCPConfig struct {
	Enabled bool `toml:"enabled" comment:"Serve the MCP endpoint at /mcp on the daemon API listener. Requires a daemon restart."`
}

// ResolvedTimeout returns the HTTP usage lookup timeout.
func (c CostConfig) ResolvedTimeout() time.Duration {
	const defaultTimeout = 10 * time.Second
	if c.Timeout == "" {
		return defaultTimeout
	}
	d, err := time.ParseDuration(c.Timeout)
	if err != nil || d <= 0 {
		return defaultTimeout
	}
	return d
}

// Config holds the daemon configuration
type Config struct {
	// project holds the remote-specific defaults selected by ForRepo.
	project                       ProjectConfig
	daemonErrs                    []error
	resolvedAuthKey               string
	legacyEmbeddingsEnvName       string
	legacyEmbeddingsEnvNote       string
	legacyEmbeddingsEnvRaw        any
	hasInvalidLegacyEmbeddingsEnv bool
	deprecationWarnings           []string

	Projects                   map[string]ProjectConfig        `toml:"projects"`
	AuthKey                    string                          `toml:"auth_key" json:"-" sensitive:"true" comment:"Shared daemon key (64 lowercase hex characters). Takes precedence over auth_key_file, then ROBOREV_AUTH_KEY or ROBOREV_AUTH_KEY_FILE. Requires daemon restart."`
	AuthKeyFile                string                          `toml:"auth_key_file" comment:"Owner-only file holding the shared daemon key. Use an absolute path or ~/. Requires daemon restart."`
	Remote                     RemoteConfig                    `toml:"remote"`
	RemoteClient               RemoteClientConfig              `toml:"remote_client"`
	DaemonTLS                  DaemonTLSConfig                 `toml:"daemon_tls"`
	ServerAddr                 string                          `toml:"server_addr"`
	DaemonManaged              bool                            `toml:"daemon_managed" comment:"A service manager (launchd, systemd) owns the daemon: commands never start a detached daemon. ROBOREV_NO_AUTOSTART=1 does the same."`
	DaemonServiceUnit          string                          `toml:"daemon_service_unit" comment:"Service to start when a managed daemon is down: a launchd label (macOS) or systemd user unit (Linux)."`
	DisablePromo               bool                            `toml:"disable_promo" comment:"Never show the one-time notice about the Kenn app. KENN_NO_PROMO=1 does the same."`
	MaxWorkers                 int                             `toml:"max_workers"`
	AgentMemoryMaxMB           int                             `toml:"agent_memory_max_mb" comment:"Fail a job when its processes' resident memory (RSS), added together, exceeds this many MiB. Shared pages count once per process, so the sum can read well above the memory actually used. 0 or unset disables the limit. Linux and macOS only."`
	ReviewContextCount         int                             `toml:"review_context_count"`
	ReuseReviewSessionLookback int                             `toml:"reuse_review_session_lookback"` // 0 means no candidate cap
	Experiments                map[string]ExperimentDefinition `toml:"experiments"`
	ReviewGuidelines           string                          `toml:"review_guidelines" comment:"Extra review instructions added to prompts globally."`
	FixGuidelines              string                          `toml:"fix_guidelines" comment:"Policy for evaluating review findings during automated fixes."`
	DefaultAgent               string                          `toml:"default_agent" comment:"Default agent when no workflow-specific agent is set."`
	DefaultModel               string                          `toml:"default_model"` // Default model for agents (format varies by agent)
	DefaultBackupAgent         string                          `toml:"default_backup_agent"`
	DefaultBackupModel         string                          `toml:"default_backup_model"`
	JobTimeoutMinutes          int                             `toml:"job_timeout_minutes"`
	IsolateReviews             bool                            `toml:"isolate_reviews" comment:"Run committed reviews in daemon-owned detached checkouts."`
	ReviewAvoidAuthorAgent     bool                            `toml:"review_avoid_author_agent" comment:"Use the backup agent for reviews when the review agent wrote the commits."`
	PostCommitBatchSize        int                             `toml:"post_commit_batch_size" comment:"Enqueue an automatic post-commit review after this many commits. Values below 2 disable the count threshold."`
	PostCommitQuietPeriod      string                          `toml:"post_commit_quiet_period" comment:"Enqueue pending post-commit reviews after this long without a new commit, such as 5m. Empty or 0 disables the timer."`
	HookTimeoutSeconds         int                             `toml:"hook_timeout_seconds" comment:"Post-commit hook request timeout in seconds. 0 or negative uses the platform default (3 on most systems, 30 on Windows where git subprocess spawns are slow)."`
	PromptRetentionDays        int                             `toml:"prompt_retention_days" comment:"Delete stored prompts of finished review and range jobs after this many days; reviews are kept. 0 or negative keeps prompts forever."`
	JobLogRetentionDays        int                             `toml:"job_log_retention_days" comment:"Delete job log files after this many days. 0 or negative keeps logs forever."`
	AgentQuotaCooldown         string                          `toml:"agent_quota_cooldown" comment:"Maximum daemon-wide cooldown after an agent quota error, as a Go duration such as 30m."`
	ReviewReasoning            string                          `toml:"review_reasoning" comment:"Default reasoning for reviews. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	RefineReasoning            string                          `toml:"refine_reasoning" comment:"Default reasoning for refine. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	FixReasoning               string                          `toml:"fix_reasoning" comment:"Default reasoning for fix. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`

	// Analysis-type-specific agent/model configuration
	Analyze          map[string]AnalyzeConfig `toml:"analyze"`
	AnalyzeAgent     string                   `toml:"analyze_agent"`
	AnalyzeModel     string                   `toml:"analyze_model"`
	AnalyzeReasoning string                   `toml:"analyze_reasoning"`
	Schedule         ScheduleConfig           `toml:"schedule"`

	// Workflow-specific agent/model configuration
	ReviewAgent           string `toml:"review_agent"`
	ReviewAgentFast       string `toml:"review_agent_fast"`
	ReviewAgentLow        string `toml:"review_agent_low"`
	ReviewAgentStandard   string `toml:"review_agent_standard"`
	ReviewAgentMedium     string `toml:"review_agent_medium"`
	ReviewAgentThorough   string `toml:"review_agent_thorough"`
	ReviewAgentHigh       string `toml:"review_agent_high"`
	ReviewAgentXHigh      string `toml:"review_agent_xhigh"`
	ReviewAgentMaximum    string `toml:"review_agent_maximum"`
	ReviewAgentMax        string `toml:"review_agent_max"`
	RefineAgent           string `toml:"refine_agent"`
	RefineAgentFast       string `toml:"refine_agent_fast"`
	RefineAgentLow        string `toml:"refine_agent_low"`
	RefineAgentStandard   string `toml:"refine_agent_standard"`
	RefineAgentMedium     string `toml:"refine_agent_medium"`
	RefineAgentThorough   string `toml:"refine_agent_thorough"`
	RefineAgentHigh       string `toml:"refine_agent_high"`
	RefineAgentXHigh      string `toml:"refine_agent_xhigh"`
	RefineAgentMaximum    string `toml:"refine_agent_maximum"`
	RefineAgentMax        string `toml:"refine_agent_max"`
	ReviewModel           string `toml:"review_model"`
	ReviewModelFast       string `toml:"review_model_fast"`
	ReviewModelLow        string `toml:"review_model_low"`
	ReviewModelStandard   string `toml:"review_model_standard"`
	ReviewModelMedium     string `toml:"review_model_medium"`
	ReviewModelThorough   string `toml:"review_model_thorough"`
	ReviewModelHigh       string `toml:"review_model_high"`
	ReviewModelXHigh      string `toml:"review_model_xhigh"`
	ReviewModelMaximum    string `toml:"review_model_maximum"`
	ReviewModelMax        string `toml:"review_model_max"`
	RefineModel           string `toml:"refine_model"`
	RefineModelFast       string `toml:"refine_model_fast"`
	RefineModelLow        string `toml:"refine_model_low"`
	RefineModelStandard   string `toml:"refine_model_standard"`
	RefineModelMedium     string `toml:"refine_model_medium"`
	RefineModelThorough   string `toml:"refine_model_thorough"`
	RefineModelHigh       string `toml:"refine_model_high"`
	RefineModelXHigh      string `toml:"refine_model_xhigh"`
	RefineModelMaximum    string `toml:"refine_model_maximum"`
	RefineModelMax        string `toml:"refine_model_max"`
	FixAgent              string `toml:"fix_agent"`
	FixAgentFast          string `toml:"fix_agent_fast"`
	FixAgentLow           string `toml:"fix_agent_low"`
	FixAgentStandard      string `toml:"fix_agent_standard"`
	FixAgentMedium        string `toml:"fix_agent_medium"`
	FixAgentThorough      string `toml:"fix_agent_thorough"`
	FixAgentHigh          string `toml:"fix_agent_high"`
	FixAgentXHigh         string `toml:"fix_agent_xhigh"`
	FixAgentMaximum       string `toml:"fix_agent_maximum"`
	FixAgentMax           string `toml:"fix_agent_max"`
	FixModel              string `toml:"fix_model"`
	FixModelFast          string `toml:"fix_model_fast"`
	FixModelLow           string `toml:"fix_model_low"`
	FixModelStandard      string `toml:"fix_model_standard"`
	FixModelMedium        string `toml:"fix_model_medium"`
	FixModelThorough      string `toml:"fix_model_thorough"`
	FixModelHigh          string `toml:"fix_model_high"`
	FixModelXHigh         string `toml:"fix_model_xhigh"`
	FixModelMaximum       string `toml:"fix_model_maximum"`
	FixModelMax           string `toml:"fix_model_max"`
	SecurityAgent         string `toml:"security_agent"`
	SecurityAgentFast     string `toml:"security_agent_fast"`
	SecurityAgentLow      string `toml:"security_agent_low"`
	SecurityAgentStandard string `toml:"security_agent_standard"`
	SecurityAgentMedium   string `toml:"security_agent_medium"`
	SecurityAgentThorough string `toml:"security_agent_thorough"`
	SecurityAgentHigh     string `toml:"security_agent_high"`
	SecurityAgentXHigh    string `toml:"security_agent_xhigh"`
	SecurityAgentMaximum  string `toml:"security_agent_maximum"`
	SecurityAgentMax      string `toml:"security_agent_max"`
	SecurityModel         string `toml:"security_model"`
	SecurityModelFast     string `toml:"security_model_fast"`
	SecurityModelLow      string `toml:"security_model_low"`
	SecurityModelStandard string `toml:"security_model_standard"`
	SecurityModelMedium   string `toml:"security_model_medium"`
	SecurityModelThorough string `toml:"security_model_thorough"`
	SecurityModelHigh     string `toml:"security_model_high"`
	SecurityModelXHigh    string `toml:"security_model_xhigh"`
	SecurityModelMaximum  string `toml:"security_model_maximum"`
	SecurityModelMax      string `toml:"security_model_max"`
	DesignAgent           string `toml:"design_agent"`
	DesignAgentFast       string `toml:"design_agent_fast"`
	DesignAgentLow        string `toml:"design_agent_low"`
	DesignAgentStandard   string `toml:"design_agent_standard"`
	DesignAgentMedium     string `toml:"design_agent_medium"`
	DesignAgentThorough   string `toml:"design_agent_thorough"`
	DesignAgentHigh       string `toml:"design_agent_high"`
	DesignAgentXHigh      string `toml:"design_agent_xhigh"`
	DesignAgentMaximum    string `toml:"design_agent_maximum"`
	DesignAgentMax        string `toml:"design_agent_max"`
	DesignModel           string `toml:"design_model"`
	DesignModelFast       string `toml:"design_model_fast"`
	DesignModelLow        string `toml:"design_model_low"`
	DesignModelStandard   string `toml:"design_model_standard"`
	DesignModelMedium     string `toml:"design_model_medium"`
	DesignModelThorough   string `toml:"design_model_thorough"`
	DesignModelHigh       string `toml:"design_model_high"`
	DesignModelXHigh      string `toml:"design_model_xhigh"`
	DesignModelMaximum    string `toml:"design_model_maximum"`
	DesignModelMax        string `toml:"design_model_max"`

	// Classify workflow (routing classifier for auto design review)
	ClassifyAgent       string `toml:"classify_agent" comment:"Agent for the design-review routing classifier. Must implement SchemaAgent capability."`
	ClassifyModel       string `toml:"classify_model" comment:"Model for the classifier agent. Empty = agent default."`
	ClassifyReasoning   string `toml:"classify_reasoning" comment:"Reasoning for the classifier. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	ClassifyBackupAgent string `toml:"classify_backup_agent" comment:"Fallback classifier agent on quota exhaustion / failure."`
	ClassifyBackupModel string `toml:"classify_backup_model" comment:"Fallback classifier model."`

	// Backup agents for failover
	ReviewBackupAgent   string `toml:"review_backup_agent"`
	RefineBackupAgent   string `toml:"refine_backup_agent"`
	FixBackupAgent      string `toml:"fix_backup_agent"`
	SecurityBackupAgent string `toml:"security_backup_agent"`
	DesignBackupAgent   string `toml:"design_backup_agent"`

	// Backup models for failover (used when failing over to backup agent)
	ReviewBackupModel   string `toml:"review_backup_model"`
	RefineBackupModel   string `toml:"refine_backup_model"`
	FixBackupModel      string `toml:"fix_backup_model"`
	SecurityBackupModel string `toml:"security_backup_model"`
	DesignBackupModel   string `toml:"design_backup_model"`

	// Minimum severity thresholds (global defaults)
	ReviewMinSeverity string `toml:"review_min_severity" comment:"Minimum severity for reviews: critical, high, medium, or low. Empty disables filtering."`
	RefineMinSeverity string `toml:"refine_min_severity" comment:"Minimum severity for refine: critical, high, medium, or low. Empty disables filtering."`
	FixMinSeverity    string `toml:"fix_min_severity" comment:"Minimum severity for fix: critical, high, medium, or low. Empty disables filtering."`

	// Fix commit metadata
	FixCommitAuthor       string   `toml:"fix_commit_author" comment:"Author for roborev-owned fix commits, formatted as Name <email>."`
	FixCommitCoAuthoredBy []string `toml:"fix_commit_co_authored_by" comment:"Co-authored-by trailers for roborev-owned fix commits, each formatted as Name <email>."`

	AllowUnsafeAgents   *bool `toml:"allow_unsafe_agents"`   // nil = not set, allows commands to choose their own default
	DisableCodexSandbox bool  `toml:"disable_codex_sandbox"` // use --full-auto instead of --sandbox read-only (for systems where bwrap is broken)
	ReuseReviewSession  *bool `toml:"reuse_review_session"`  // nil = not set; when true, reuse prior branch review sessions when possible

	// Agent commands
	CodexCmd      string `toml:"codex_cmd"`
	ClaudeCodeCmd string `toml:"claude_code_cmd"`
	GeminiCmd     string `toml:"gemini_cmd"`
	CursorCmd     string `toml:"cursor_cmd"`
	PiCmd         string `toml:"pi_cmd"`
	OpenCodeCmd   string `toml:"opencode_cmd"`
	MuseCmd       string `toml:"muse_cmd"`
	OmpCmd        string `toml:"omp_cmd"`
	GrokCmd       string `toml:"grok_cmd"`
	DroidCmd      string `toml:"droid_cmd"`

	// API keys (optional - agents use subscription auth by default)
	AnthropicAPIKey string `toml:"anthropic_api_key" sensitive:"true"`

	// Hooks configuration
	Hooks []HookConfig `toml:"hooks,omitempty"`

	// Sync configuration for PostgreSQL
	Sync SyncConfig `toml:"sync"`

	// CI poller configuration
	CI CIConfig `toml:"ci"`

	// Cost/token usage lookup configuration
	Cost       CostConfig       `toml:"cost"`
	AgentsView AgentsViewConfig `toml:"agentsview"`

	// Browser application configuration
	Web WebConfig `toml:"web"`

	// Terminal UI configuration
	TUI TUIConfig `toml:"tui"`

	// Read-only MCP endpoint served on the daemon API listener
	MCP MCPConfig `toml:"mcp"`

	// Review-history search configuration
	Search SearchConfig `toml:"search"`

	Budget BudgetConfig `toml:"budget"`

	// Agent-specific behavior
	Agent AgentConfig `toml:"agent"`

	// Auto design review configuration (opt-in)
	AutoDesignReview AutoDesignReviewConfig `toml:"auto_design_review"`

	// Subagent review panels (opt-in)
	Review ReviewConfig `toml:"review"`

	// Strict review tool authority. Global-only: repositories cannot grant
	// themselves MCP tools the operator never approved.
	ReviewMCPConfig       string   `toml:"review_mcp_config" comment:"MCP server definitions file for strict reviews."`
	ReviewMCPAllowedTools []string `toml:"review_mcp_allowed_tools" comment:"Exact server/tool MCP grants strict reviews may request."`

	// Optional agent harness hook integration
	AgentHook AgentHookConfig `toml:"agent_hook"`
	// Optional Factory Droid harness hook integration
	DroidHook DroidHookConfig `toml:"droid_hook"`

	// Kata task-context integration for review prompts
	KataContext KataContextConfig `toml:"kata_context"`
	// Agent session context for review prompts. Repos may only set "off".
	SessionContext SessionContextConfig `toml:"session_context"`
	KataRubrics    KataRubricsConfig    `toml:"kata_rubrics"`
	// Optional connections to other services. Global-only: credentials and
	// endpoints are the daemon owner's choice, never a repository's.
	Integrations IntegrationsConfig `toml:"integrations"`
	// Candidate-gate policy. Keep this global so checkout config cannot weaken it.
	GoalReview GoalReviewPolicyConfig `toml:"goal_review"`

	// Diff exclusion patterns (filenames or glob patterns to exclude from review diffs)
	ExcludePatterns []string `toml:"exclude_patterns" comment:"Filenames or glob patterns to exclude from review diffs globally."`

	// Analysis settings
	DefaultMaxPromptSize int `toml:"default_max_prompt_size"` // Max prompt size in bytes before falling back to paths (default: 200KB)

	// Behavior
	AutoClosePassingReviews bool `toml:"auto_close_passing_reviews" comment:"Automatically close reviews that pass with no findings."`

	// UI preferences
	HideClosedByDefault    bool     `toml:"hide_closed_by_default" comment:"Hide closed reviews by default in the TUI queue."`
	HideAddressedByDefault bool     `toml:"hide_addressed_by_default"` // deprecated: use hide_closed_by_default
	ShowClassifyJobs       bool     `toml:"show_classify_jobs" comment:"Show auto-design-review classifier rows (and skipped design rows) in the TUI queue. Off by default to reduce noise."`
	MouseEnabled           bool     `toml:"mouse_enabled" comment:"Enable mouse support in the TUI."`          // Enable mouse capture and mouse-driven TUI interactions
	TabWidth               int      `toml:"tab_width"`                                                         // Tab expansion width for TUI rendering (default: 2)
	HiddenColumns          []string `toml:"hidden_columns" comment:"Queue columns to hide in the TUI."`        // Column names to hide in queue table (e.g. ["branch", "agent"])
	ColumnBorders          bool     `toml:"column_borders" comment:"Show column borders in the TUI queue."`    // Show ▕ separators between columns
	ColumnOrder            []string `toml:"column_order" comment:"Custom queue column order in the TUI."`      // Custom queue column display order
	TaskColumnOrder        []string `toml:"task_column_order" comment:"Custom Tasks column order in the TUI."` // Custom task column display order
	ColumnConfigVersion    int      `toml:"column_config_version"`                                             // Tracks column migration version to avoid re-running one-shot migrations

	// Advanced feature flags
	Advanced AdvancedConfig `toml:"advanced"`

	// ACP (Agent Client Protocol) configurations keyed by agent name
	ACP ACPAgentConfigs `toml:"acp,omitempty"`
}

// ACPAgentConfigs holds ACP configurations keyed by the <name> portion of the
// canonical acp.<name> agent identity.
type ACPAgentConfigs map[string]ACPAgentConfig

// ACPAgentConfig holds configuration for a single ACP agent.
type ACPAgentConfig struct {
	Command         string   `toml:"command"`           // ACP agent command (required)
	Args            []string `toml:"args"`              // Additional arguments for the agent
	ReadOnlyMode    string   `toml:"read_only_mode"`    // Read-only mode. Valid values depend on the underlying agent, e.g. "plan"
	AutoApproveMode string   `toml:"auto_approve_mode"` // Auto-approve mode. Valid values depend on the underlying agent, e.g. "auto-approve"
	Mode            string   `toml:"mode"`              // Default agent mode. Use read_only_mode for review flows unless explicitly opting in.
	// DisableModeNegotiation skips ACP SetSessionMode while keeping
	// authorization behavior based on agentic/read-only mode selection.
	DisableModeNegotiation bool   `toml:"disable_mode_negotiation"`
	Model                  string `toml:"model"`   // Default model to use
	Timeout                int    `toml:"timeout"` // Command timeout in seconds (default: 600)
}

// ValidateACPAgentConfig validates one named ACP entry. Agent construction
// calls the same function so loading and runtime selection cannot disagree.
func ValidateACPAgentConfig(name string, cfg ACPAgentConfig) error {
	rawName := name
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("empty ACP agent name")
	}
	if name != rawName {
		return fmt.Errorf("ACP agent name %q must not contain surrounding whitespace", rawName)
	}
	if strings.Contains(name, ".") {
		return fmt.Errorf("ACP agent name %q must not contain dots", name)
	}
	if strings.TrimSpace(cfg.Command) == "" {
		return fmt.Errorf("ACP agent %q requires a command", name)
	}
	return nil
}

func validateACPAgentConfigs(configs ACPAgentConfigs) error {
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		if err := ValidateACPAgentConfig(name, configs[name]); err != nil {
			return err
		}
	}
	return nil
}

func validateAgentReferences(cfg any) error {
	return checkAgentReferences(cfg, false)
}

func checkAgentReferences(cfg any, reasoningOnly bool) error {
	return walkAgentReferences(reflect.ValueOf(cfg), "", func(path, name string, reasoning bool) error {
		if reasoning != reasoningOnly {
			return nil
		}
		if err := agentname.ValidateReference(name); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		return nil
	})
}

// walkAgentReferences calls visit for every agent name a config struct sets:
// agent settings (including reasoning overrides), "agents" slices, and the keys of
// "reviews" maps. The path is the dotted TOML key that holds the name.
func walkAgentReferences(value reflect.Value, path string, visit func(path, name string, reasoning bool) error) error {
	if !value.IsValid() {
		return nil
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		return walkAgentReferences(value.Elem(), path, visit)
	}
	if value.Kind() != reflect.Struct {
		return nil
	}

	typeOfValue := value.Type()
	for i := range value.NumField() {
		fieldType := typeOfValue.Field(i)
		tag, _, _ := strings.Cut(fieldType.Tag.Get("toml"), ",")
		if tag == "" || tag == "-" {
			continue
		}
		fieldPath := tag
		if path != "" {
			fieldPath = path + "." + tag
		}
		field := value.Field(i)

		reasoning := strings.Contains(tag, "_agent_")
		if field.Kind() == reflect.String && (tag == "agent" || strings.HasSuffix(tag, "_agent") || reasoning) {
			if err := visit(fieldPath, field.String(), reasoning); err != nil {
				return err
			}
			continue
		}
		if field.Kind() == reflect.Slice && tag == "agents" {
			for j := range field.Len() {
				if err := visit(fmt.Sprintf("%s[%d]", fieldPath, j), field.Index(j).String(), false); err != nil {
					return err
				}
			}
			continue
		}
		if field.Kind() == reflect.Map {
			keys := field.MapKeys()
			slices.SortFunc(keys, func(a, b reflect.Value) int {
				return strings.Compare(fmt.Sprint(a.Interface()), fmt.Sprint(b.Interface()))
			})
			for _, key := range keys {
				entryPath := fmt.Sprintf("%s.%v", fieldPath, key.Interface())
				if tag == "reviews" {
					if err := visit(entryPath, fmt.Sprint(key.Interface()), false); err != nil {
						return err
					}
				}
				if err := walkAgentReferences(field.MapIndex(key), entryPath, visit); err != nil {
					return err
				}
			}
			continue
		}
		if err := walkAgentReferences(field, fieldPath, visit); err != nil {
			return err
		}
	}
	return nil
}

func validateConfig(cfg any, acp ACPAgentConfigs) error {
	if global, ok := cfg.(*Config); ok {
		if err := ValidateAuthKey(global.AuthKey); err != nil {
			return err
		}
		if global.AuthKey == "" && global.AuthKeyFile != "" {
			if err := validateAuthKeyPath(global.AuthKeyFile); err != nil {
				return fmt.Errorf("auth_key_file: %w", err)
			}
		}
		if err := global.DaemonTLS.Validate(); err != nil {
			return err
		}
		if err := validateGoalReviewGate(global.GoalReview.KataGate); err != nil {
			return err
		}
	}
	if repo, ok := cfg.(*RepoConfig); ok {
		if err := validateGoalReview(repo.GoalReview); err != nil {
			return err
		}
	}
	if err := validateACPAgentConfigs(acp); err != nil {
		return err
	}
	var review ReviewConfig
	switch typed := cfg.(type) {
	case *Config:
		for identity, project := range typed.Projects {
			if project.OverridePanelReasoning && strings.TrimSpace(project.ReviewReasoning) == "" {
				return fmt.Errorf("projects.%q: override_panel_reasoning requires review_reasoning", identity)
			}
			for key, value := range map[string]string{"review_reasoning": project.ReviewReasoning, "synthesis_reasoning": project.SynthesisReasoning} {
				if _, err := NormalizeReasoning(value); err != nil {
					return fmt.Errorf("projects.%q.%s: %w", identity, key, err)
				}
			}
			if project.OverridePanelModels && strings.TrimSpace(project.ReviewModel) == "" {
				return fmt.Errorf("projects.%q: override_panel_models requires review_model", identity)
			}
		}
		review = typed.Review
	case *RepoConfig:
		review = typed.Review
	}
	for _, name := range slices.Sorted(maps.Keys(review.Panels)) {
		if _, err := NormalizeReasoning(review.Panels[name].SynthesisReasoning); err != nil {
			return fmt.Errorf("review.panels.%q.synthesis_reasoning: %w", name, err)
		}
	}
	if err := validateCustomReviewTypes(review.Types); err != nil {
		return err
	}
	return validateAgentReferences(cfg)
}

type namedConfigValue struct {
	key   string
	value string
}

func validateReasoningValues(settings ...namedConfigValue) error {
	return validateNamedConfigValues(NormalizeReasoning, settings...)
}

func validateMinSeverityValues(settings ...namedConfigValue) error {
	return validateNamedConfigValues(NormalizeMinSeverity, settings...)
}

func validateNamedConfigValues(
	normalize func(string) (string, error), settings ...namedConfigValue,
) error {
	for _, setting := range settings {
		if _, err := normalize(setting.value); err != nil {
			return fmt.Errorf("%s: %w", setting.key, err)
		}
	}
	return nil
}

func analyzeReasoningValues(configs map[string]AnalyzeConfig) []namedConfigValue {
	settings := make([]namedConfigValue, 0, len(configs))
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		settings = append(settings, namedConfigValue{
			key:   fmt.Sprintf("analyze.%s.reasoning", name),
			value: configs[name].Reasoning,
		})
	}
	return settings
}

// Validate checks global values that cannot be constrained by TOML decoding
// alone, including the effective global review configuration.
func (c *Config) Validate() (err error) {
	if c == nil {
		return nil
	}
	defer func() {
		err = markConfigValidationError(err)
	}()
	if err := c.Schedule.Validate(); err != nil {
		return err
	}
	if err := validateKataRubricsMode(c.KataRubrics.Mode, true, false); err != nil {
		return err
	}
	if err := validateExperimentEntries(c.Experiments, true); err != nil {
		return markExperimentConfigError(err)
	}
	if err := validateConfig(c, c.ACP); err != nil {
		return err
	}
	if c.AuthKey == "" && c.AuthKeyFile == "" {
		if _, err := resolveAuthKey("", ""); err != nil {
			return err
		}
	}
	if err := c.SessionContext.Validate(); err != nil {
		return err
	}
	if err := c.AgentsView.Validate(c.Cost); err != nil {
		return err
	}
	if err := c.Budget.Validate(); err != nil {
		return err
	}
	if err := validateSearchConfig(c.Search); err != nil {
		return err
	}
	if err := c.Integrations.Kata.Validate(); err != nil {
		return fmt.Errorf("integrations.kata: %w", err)
	}
	if err := validateHooks(c.Hooks); err != nil {
		return err
	}
	if err := c.ValidateValues(); err != nil {
		return err
	}
	return ValidateEffectiveReviewConfig(c, nil)
}

// ValidateValues checks independent settings, so config set can validate
// a single assignment without requiring its companion settings.
func (c *Config) ValidateValues() error {
	if err := validateAgentMemoryMaxMB(c.AgentMemoryMaxMB); err != nil {
		return err
	}
	if err := validateReviewMCPAllowedTools(c.ReviewMCPAllowedTools); err != nil {
		return err
	}
	if _, err := parsePostCommitQuietPeriod(c.PostCommitQuietPeriod); err != nil {
		return err
	}
	if c.AuthKey != "" || c.AuthKeyFile != "" {
		if _, err := resolveAuthKey(c.AuthKey, c.AuthKeyFile); err != nil {
			return err
		}
	}
	if err := c.validateDaemonValues(); err != nil {
		return err
	}
	if err := c.validateReasoningSettings(); err != nil {
		return err
	}
	return validateMinSeverityValues(
		namedConfigValue{key: "review_min_severity", value: c.ReviewMinSeverity},
		namedConfigValue{key: "refine_min_severity", value: c.RefineMinSeverity},
		namedConfigValue{key: "fix_min_severity", value: c.FixMinSeverity},
		namedConfigValue{key: "ci.min_severity", value: c.CI.MinSeverity},
	)
}

// validateDaemonValues checks settings the daemon rejects on their own.
func (c *Config) validateDaemonValues() error {
	if err := validateServerAddr(c.ServerAddr); err != nil {
		return err
	}
	if err := validateCICheckLogDir(c.CI.CheckLogDir); err != nil {
		return err
	}
	if err := validateCICommentMinConfidence(c.CI.CommentMinConfidence); err != nil {
		return err
	}
	return validateCICommentMaxFindings(c.CI.CommentMaxFindings)
}

// validateServerAddr rejects an address that neither the daemon nor its
// clients can use. https:// addresses name a remote daemon.
func validateServerAddr(addr string) error {
	if strings.HasPrefix(addr, "https://") {
		return validateRemoteServerAddr(addr)
	}
	return validateLocalServerAddr(addr)
}

func validateRemoteServerAddr(addr string) error {
	u, err := requestsigning.ValidateBase(addr)
	if err != nil {
		return fmt.Errorf("server_addr: %w", err)
	}
	if _, err := kitdaemon.ParseEndpoint(net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443")), kitdaemon.ParseEndpointOptions{}); err != nil {
		return fmt.Errorf("server_addr: %w", err)
	}
	return nil
}

// validateLocalServerAddr rejects a local address the daemon cannot listen on.
func validateLocalServerAddr(addr string) error {
	if addr == "" {
		return nil
	}
	_, err := kitdaemon.ParseEndpoint(addr, kitdaemon.ParseEndpointOptions{
		DefaultUnixPath: kitdaemon.DefaultSocketPath("roborev"),
		TCPPolicy:       kitdaemon.RequireLoopback,
	})
	if err != nil {
		return fmt.Errorf("server_addr %q must be a loopback or unix socket address: %w", addr, err)
	}
	return nil
}

func (c *Config) validateReasoningSettings() error {
	reasoning := []namedConfigValue{
		{key: "ci.check_reasoning", value: c.CI.CheckReasoning},
		{key: "ci.label_reasoning", value: c.CI.LabelReasoning},
		{key: "analyze_reasoning", value: c.AnalyzeReasoning},
		{key: "review_reasoning", value: c.ReviewReasoning},
		{key: "refine_reasoning", value: c.RefineReasoning},
		{key: "fix_reasoning", value: c.FixReasoning},
		{key: "classify_reasoning", value: c.ClassifyReasoning},
	}
	reasoning = append(reasoning, analyzeReasoningValues(c.Analyze)...)
	return validateReasoningValues(reasoning...)
}

// RepoAgentHookConfig holds optional repository reminder settings.
type RepoAgentHookConfig struct {
	ReviewFlow string `toml:"review_flow,omitempty"`
	// ActOnFirstFailedReview makes the hook act on the first failed review of
	// the agent's own commits and hold Stop until their reviews finish.
	ActOnFirstFailedReview bool `toml:"act_on_first_failed_review,omitempty" comment:"Act on the first failed review of the agent's own commits and hold the agent's Stop until Roborev finishes reviewing them. Every commit is reviewed at once."`
}

// RepoConfig holds per-repo overrides
type RepoConfig struct {
	AgentHook                       RepoAgentHookConfig `toml:"agent_hook,omitempty"`
	experimentOverlay               map[string]any
	Agent                           string                          `toml:"agent" comment:"Default agent for this repo when no workflow-specific agent is set."`
	Model                           string                          `toml:"model" comment:"Default model for this repo when no workflow-specific model is set."` // Model for agents (format varies by agent)
	BackupAgent                     string                          `toml:"backup_agent" comment:"Backup agent for this repo if the primary agent fails."`
	BackupModel                     string                          `toml:"backup_model" comment:"Backup model for this repo if the primary model fails."`
	ReviewContextCount              *int                            `toml:"review_context_count" comment:"Number of earlier reviews to include as context for this repo. Unset uses the global value; 0 leaves out earlier reviews, including earlier attempts at the same review and their comments, but a range review still includes reviews of the commits inside it."`
	ReviewGuidelines                string                          `toml:"review_guidelines" comment:"Extra review instructions added to prompts for this repo."`
	ReviewMDFallback                *bool                           `toml:"review_md_fallback" comment:"Use REVIEW.md when review_guidelines is empty or unset."`
	ReviewGuidelinesSupersedeGlobal bool                            `toml:"review_guidelines_supersede_global" comment:"Use repo review_guidelines instead of appending global review_guidelines."`
	JobTimeoutMinutes               int                             `toml:"job_timeout_minutes" comment:"Override the review job timeout in minutes for this repo."`
	IsolateReviews                  *bool                           `toml:"isolate_reviews" comment:"Run committed reviews in daemon-owned detached checkouts for this repo."`
	ReviewAvoidAuthorAgent          *bool                           `toml:"review_avoid_author_agent" comment:"Use the backup agent for reviews in this repo when the review agent wrote the commits."`
	HookTimeoutSeconds              int                             `toml:"hook_timeout_seconds" comment:"Override the post-commit hook request timeout (in seconds) for this repo. Useful for large repos where the enqueue handler's git calls are slow. 0 or negative inherits the global / platform default."`
	ExcludedBranches                []string                        `toml:"excluded_branches" comment:"Branches that should be skipped for automatic review in this repo."`
	ExcludedBranchPatterns          []string                        `toml:"excluded_branch_patterns" comment:"Branch glob patterns that should be skipped for automatic post-commit review in this repo."`
	ExcludedCommitPatterns          []string                        `toml:"excluded_commit_patterns" comment:"Commit message substrings that should skip review for this repo."`
	DisplayName                     string                          `toml:"display_name" comment:"Display name shown for this repo in the TUI and output."`
	ReviewReasoning                 string                          `toml:"review_reasoning" comment:"Reasoning for reviews in this repo. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	RefineReasoning                 string                          `toml:"refine_reasoning" comment:"Reasoning for refine in this repo. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	FixReasoning                    string                          `toml:"fix_reasoning" comment:"Reasoning for fix in this repo. Legacy: fast, standard, thorough, maximum. Exact: low, medium, high, xhigh, max."`
	FixMinSeverity                  string                          `toml:"fix_min_severity" comment:"Minimum severity for fix in this repo: critical, high, medium, or low."`     // Minimum severity for fix: critical, high, medium, low
	RefineMinSeverity               string                          `toml:"refine_min_severity" comment:"Minimum severity for refine in this repo: critical, high, medium, low."`  // Minimum severity for refine: critical, high, medium, low
	ReviewMinSeverity               string                          `toml:"review_min_severity" comment:"Minimum severity for reviews in this repo: critical, high, medium, low."` // Minimum severity for review: critical, high, medium, low
	FixCommitAuthor                 string                          `toml:"fix_commit_author" comment:"Author for roborev-owned fix commits in this repo, formatted as Name <email>."`
	FixCommitCoAuthoredBy           []string                        `toml:"fix_commit_co_authored_by" comment:"Co-authored-by trailers for roborev-owned fix commits in this repo, each formatted as Name <email>."`
	ExcludePatterns                 []string                        `toml:"exclude_patterns" comment:"Filenames or glob patterns to exclude from review diffs for this repo."`
	SnapshotDir                     string                          `toml:"snapshot_dir" comment:"Repo-local directory for temporary diff and prior-review snapshots."`
	PostCommitReview                string                          `toml:"post_commit_review" comment:"Automatic post-commit review mode for this repo: commit or branch."` // "commit" (default) or "branch"
	PostCommitBatchSize             int                             `toml:"post_commit_batch_size" comment:"Override the global post-commit batch size. Values below 2 disable the count threshold."`
	PostCommitQuietPeriod           string                          `toml:"post_commit_quiet_period" comment:"Override the global post-commit quiet period, such as 5m. Empty or 0 disables the timer for this repo."`
	ReuseReviewSession              *bool                           `toml:"reuse_review_session"`
	ReuseReviewSessionLookback      int                             `toml:"reuse_review_session_lookback"` // 0 means no candidate cap
	Experiments                     map[string]ExperimentDefinition `toml:"experiments"`

	// CI-specific overrides (used by CI poller for this repo)
	CI RepoCIConfig `toml:"ci"`

	// Auto design review overrides for this repo (opt-in)
	AutoDesignReview AutoDesignReviewRepoConfig `toml:"auto_design_review"`

	// Subagent review panel overrides for this repo (opt-in)
	Review ReviewConfig `toml:"review"`

	// Analysis-type-specific agent/model configuration
	Analyze          map[string]AnalyzeConfig `toml:"analyze"`
	AnalyzeAgent     string                   `toml:"analyze_agent"`
	AnalyzeModel     string                   `toml:"analyze_model"`
	AnalyzeReasoning string                   `toml:"analyze_reasoning"`
	Schedule         ScheduleConfig           `toml:"schedule"`

	// Workflow-specific agent/model configuration
	ReviewAgent           string `toml:"review_agent" comment:"Agent override for standard review in this repo."`
	ReviewAgentFast       string `toml:"review_agent_fast" comment:"Agent override for fast review in this repo."`
	ReviewAgentLow        string `toml:"review_agent_low" comment:"Agent override for low review in this repo."`
	ReviewAgentStandard   string `toml:"review_agent_standard" comment:"Agent override for standard review in this repo."`
	ReviewAgentMedium     string `toml:"review_agent_medium" comment:"Agent override for medium review in this repo."`
	ReviewAgentThorough   string `toml:"review_agent_thorough" comment:"Agent override for thorough review in this repo."`
	ReviewAgentHigh       string `toml:"review_agent_high" comment:"Agent override for high review in this repo."`
	ReviewAgentXHigh      string `toml:"review_agent_xhigh" comment:"Agent override for xhigh review in this repo."`
	ReviewAgentMaximum    string `toml:"review_agent_maximum" comment:"Agent override for maximum review in this repo."`
	ReviewAgentMax        string `toml:"review_agent_max" comment:"Agent override for max review in this repo."`
	RefineAgent           string `toml:"refine_agent" comment:"Agent override for refine in this repo."`
	RefineAgentFast       string `toml:"refine_agent_fast" comment:"Agent override for fast refine in this repo."`
	RefineAgentLow        string `toml:"refine_agent_low" comment:"Agent override for low refine in this repo."`
	RefineAgentStandard   string `toml:"refine_agent_standard" comment:"Agent override for standard refine in this repo."`
	RefineAgentMedium     string `toml:"refine_agent_medium" comment:"Agent override for medium refine in this repo."`
	RefineAgentThorough   string `toml:"refine_agent_thorough" comment:"Agent override for thorough refine in this repo."`
	RefineAgentHigh       string `toml:"refine_agent_high" comment:"Agent override for high refine in this repo."`
	RefineAgentXHigh      string `toml:"refine_agent_xhigh" comment:"Agent override for xhigh refine in this repo."`
	RefineAgentMaximum    string `toml:"refine_agent_maximum" comment:"Agent override for maximum refine in this repo."`
	RefineAgentMax        string `toml:"refine_agent_max" comment:"Agent override for max refine in this repo."`
	ReviewModel           string `toml:"review_model" comment:"Model override for standard review in this repo."`
	ReviewModelFast       string `toml:"review_model_fast" comment:"Model override for fast review in this repo."`
	ReviewModelLow        string `toml:"review_model_low" comment:"Model override for low review in this repo."`
	ReviewModelStandard   string `toml:"review_model_standard" comment:"Model override for standard review in this repo."`
	ReviewModelMedium     string `toml:"review_model_medium" comment:"Model override for medium review in this repo."`
	ReviewModelThorough   string `toml:"review_model_thorough" comment:"Model override for thorough review in this repo."`
	ReviewModelHigh       string `toml:"review_model_high" comment:"Model override for high review in this repo."`
	ReviewModelXHigh      string `toml:"review_model_xhigh" comment:"Model override for xhigh review in this repo."`
	ReviewModelMaximum    string `toml:"review_model_maximum" comment:"Model override for maximum review in this repo."`
	ReviewModelMax        string `toml:"review_model_max" comment:"Model override for max review in this repo."`
	RefineModel           string `toml:"refine_model" comment:"Model override for standard refine in this repo."`
	RefineModelFast       string `toml:"refine_model_fast" comment:"Model override for fast refine in this repo."`
	RefineModelLow        string `toml:"refine_model_low" comment:"Model override for low refine in this repo."`
	RefineModelStandard   string `toml:"refine_model_standard" comment:"Model override for standard refine in this repo."`
	RefineModelMedium     string `toml:"refine_model_medium" comment:"Model override for medium refine in this repo."`
	RefineModelThorough   string `toml:"refine_model_thorough" comment:"Model override for thorough refine in this repo."`
	RefineModelHigh       string `toml:"refine_model_high" comment:"Model override for high refine in this repo."`
	RefineModelXHigh      string `toml:"refine_model_xhigh" comment:"Model override for xhigh refine in this repo."`
	RefineModelMaximum    string `toml:"refine_model_maximum" comment:"Model override for maximum refine in this repo."`
	RefineModelMax        string `toml:"refine_model_max" comment:"Model override for max refine in this repo."`
	FixAgent              string `toml:"fix_agent" comment:"Agent override for fix in this repo."`
	FixAgentFast          string `toml:"fix_agent_fast" comment:"Agent override for fast fix in this repo."`
	FixAgentLow           string `toml:"fix_agent_low" comment:"Agent override for low fix in this repo."`
	FixAgentStandard      string `toml:"fix_agent_standard" comment:"Agent override for standard fix in this repo."`
	FixAgentMedium        string `toml:"fix_agent_medium" comment:"Agent override for medium fix in this repo."`
	FixAgentThorough      string `toml:"fix_agent_thorough" comment:"Agent override for thorough fix in this repo."`
	FixAgentHigh          string `toml:"fix_agent_high" comment:"Agent override for high fix in this repo."`
	FixAgentXHigh         string `toml:"fix_agent_xhigh" comment:"Agent override for xhigh fix in this repo."`
	FixAgentMaximum       string `toml:"fix_agent_maximum" comment:"Agent override for maximum fix in this repo."`
	FixAgentMax           string `toml:"fix_agent_max" comment:"Agent override for max fix in this repo."`
	FixModel              string `toml:"fix_model" comment:"Model override for standard fix in this repo."`
	FixModelFast          string `toml:"fix_model_fast" comment:"Model override for fast fix in this repo."`
	FixModelLow           string `toml:"fix_model_low" comment:"Model override for low fix in this repo."`
	FixModelStandard      string `toml:"fix_model_standard" comment:"Model override for standard fix in this repo."`
	FixModelMedium        string `toml:"fix_model_medium" comment:"Model override for medium fix in this repo."`
	FixModelThorough      string `toml:"fix_model_thorough" comment:"Model override for thorough fix in this repo."`
	FixModelHigh          string `toml:"fix_model_high" comment:"Model override for high fix in this repo."`
	FixModelXHigh         string `toml:"fix_model_xhigh" comment:"Model override for xhigh fix in this repo."`
	FixModelMaximum       string `toml:"fix_model_maximum" comment:"Model override for maximum fix in this repo."`
	FixModelMax           string `toml:"fix_model_max" comment:"Model override for max fix in this repo."`
	SecurityAgent         string `toml:"security_agent" comment:"Agent override for security review in this repo."`
	SecurityAgentFast     string `toml:"security_agent_fast" comment:"Agent override for fast security review in this repo."`
	SecurityAgentLow      string `toml:"security_agent_low" comment:"Agent override for low security review in this repo."`
	SecurityAgentStandard string `toml:"security_agent_standard" comment:"Agent override for standard security review in this repo."`
	SecurityAgentMedium   string `toml:"security_agent_medium" comment:"Agent override for medium security review in this repo."`
	SecurityAgentThorough string `toml:"security_agent_thorough" comment:"Agent override for thorough security review in this repo."`
	SecurityAgentHigh     string `toml:"security_agent_high" comment:"Agent override for high security review in this repo."`
	SecurityAgentXHigh    string `toml:"security_agent_xhigh" comment:"Agent override for xhigh security review in this repo."`
	SecurityAgentMaximum  string `toml:"security_agent_maximum" comment:"Agent override for maximum security review in this repo."`
	SecurityAgentMax      string `toml:"security_agent_max" comment:"Agent override for max security review in this repo."`
	SecurityModel         string `toml:"security_model" comment:"Model override for standard security review in this repo."`
	SecurityModelFast     string `toml:"security_model_fast" comment:"Model override for fast security review in this repo."`
	SecurityModelLow      string `toml:"security_model_low" comment:"Model override for low security review in this repo."`
	SecurityModelStandard string `toml:"security_model_standard" comment:"Model override for standard security review in this repo."`
	SecurityModelMedium   string `toml:"security_model_medium" comment:"Model override for medium security review in this repo."`
	SecurityModelThorough string `toml:"security_model_thorough" comment:"Model override for thorough security review in this repo."`
	SecurityModelHigh     string `toml:"security_model_high" comment:"Model override for high security review in this repo."`
	SecurityModelXHigh    string `toml:"security_model_xhigh" comment:"Model override for xhigh security review in this repo."`
	SecurityModelMaximum  string `toml:"security_model_maximum" comment:"Model override for maximum security review in this repo."`
	SecurityModelMax      string `toml:"security_model_max" comment:"Model override for max security review in this repo."`
	DesignAgent           string `toml:"design_agent" comment:"Agent override for design review in this repo."`
	DesignAgentFast       string `toml:"design_agent_fast" comment:"Agent override for fast design review in this repo."`
	DesignAgentLow        string `toml:"design_agent_low" comment:"Agent override for low design review in this repo."`
	DesignAgentStandard   string `toml:"design_agent_standard" comment:"Agent override for standard design review in this repo."`
	DesignAgentMedium     string `toml:"design_agent_medium" comment:"Agent override for medium design review in this repo."`
	DesignAgentThorough   string `toml:"design_agent_thorough" comment:"Agent override for thorough design review in this repo."`
	DesignAgentHigh       string `toml:"design_agent_high" comment:"Agent override for high design review in this repo."`
	DesignAgentXHigh      string `toml:"design_agent_xhigh" comment:"Agent override for xhigh design review in this repo."`
	DesignAgentMaximum    string `toml:"design_agent_maximum" comment:"Agent override for maximum design review in this repo."`
	DesignAgentMax        string `toml:"design_agent_max" comment:"Agent override for max design review in this repo."`
	DesignModel           string `toml:"design_model" comment:"Model override for standard design review in this repo."`
	DesignModelFast       string `toml:"design_model_fast" comment:"Model override for fast design review in this repo."`
	DesignModelLow        string `toml:"design_model_low" comment:"Model override for low design review in this repo."`
	DesignModelStandard   string `toml:"design_model_standard" comment:"Model override for standard design review in this repo."`
	DesignModelMedium     string `toml:"design_model_medium" comment:"Model override for medium design review in this repo."`
	DesignModelThorough   string `toml:"design_model_thorough" comment:"Model override for thorough design review in this repo."`
	DesignModelHigh       string `toml:"design_model_high" comment:"Model override for high design review in this repo."`
	DesignModelXHigh      string `toml:"design_model_xhigh" comment:"Model override for xhigh design review in this repo."`
	DesignModelMaximum    string `toml:"design_model_maximum" comment:"Model override for maximum design review in this repo."`
	DesignModelMax        string `toml:"design_model_max" comment:"Model override for max design review in this repo."`

	// Classify workflow (per-repo overrides)
	ClassifyAgent       string `toml:"classify_agent" comment:"Override classifier agent for this repo."`
	ClassifyModel       string `toml:"classify_model" comment:"Override classifier model for this repo."`
	ClassifyReasoning   string `toml:"classify_reasoning" comment:"Override classifier reasoning for this repo."`
	ClassifyBackupAgent string `toml:"classify_backup_agent" comment:"Override classifier backup agent for this repo."`
	ClassifyBackupModel string `toml:"classify_backup_model" comment:"Override classifier backup model for this repo."`

	// Backup agents for failover
	ReviewBackupAgent   string `toml:"review_backup_agent" comment:"Backup agent for review in this repo."`
	RefineBackupAgent   string `toml:"refine_backup_agent" comment:"Backup agent for refine in this repo."`
	FixBackupAgent      string `toml:"fix_backup_agent" comment:"Backup agent for fix in this repo."`
	SecurityBackupAgent string `toml:"security_backup_agent" comment:"Backup agent for security review in this repo."`
	DesignBackupAgent   string `toml:"design_backup_agent" comment:"Backup agent for design review in this repo."`

	// Backup models for failover (used when failing over to backup agent)
	ReviewBackupModel   string `toml:"review_backup_model" comment:"Backup model for review in this repo."`
	RefineBackupModel   string `toml:"refine_backup_model" comment:"Backup model for refine in this repo."`
	FixBackupModel      string `toml:"fix_backup_model" comment:"Backup model for fix in this repo."`
	SecurityBackupModel string `toml:"security_backup_model" comment:"Backup model for security review in this repo."`
	DesignBackupModel   string `toml:"design_backup_model" comment:"Backup model for design review in this repo."`

	// Behavior
	AutoClosePassingReviews *bool `toml:"auto_close_passing_reviews" comment:"Automatically close reviews that pass with no findings in this repo."`
	ShowClassifyJobs        *bool `toml:"show_classify_jobs" comment:"Override whether the TUI queue shows auto-design-review classifier rows for this repo. Omit to inherit."`

	// Hooks configuration (per-repo)
	Hooks []HookConfig `toml:"hooks,omitempty"`

	// Kata task-context integration for review prompts (per-repo)
	KataContext KataContextConfig `toml:"kata_context"`
	// Agent session context can be disabled per repository.
	SessionContext SessionContextConfig `toml:"session_context"`
	KataRubrics    KataRubricsConfig    `toml:"kata_rubrics"`

	// Superpowers intent and open Kata graph review (per-repo, opt-in).
	GoalReview GoalReviewConfig `toml:"goal_review"`

	// Analysis settings
	MaxPromptSize int `toml:"max_prompt_size" comment:"Maximum prompt size for this repo before falling back to file paths."` // Max prompt size in bytes before falling back to paths (overrides global default)

	// ACP (Agent Client Protocol) configurations for this repo
	ACP ACPAgentConfigs `toml:"acp,omitempty"`
}

// Validate checks values that cannot be constrained by TOML decoding alone.
func (c *RepoConfig) Validate() (err error) {
	if c == nil {
		return nil
	}
	defer func() {
		err = markConfigValidationError(err)
	}()
	if err := c.Schedule.Validate(); err != nil {
		return err
	}
	if err := c.SessionContext.Validate(); err != nil {
		return err
	}
	if err := validateKataRubricsMode(c.KataRubrics.Mode, false, false); err != nil {
		return err
	}
	if err := validateHooks(c.Hooks); err != nil {
		return err
	}
	if err := validateConfig(c, c.ACP); err != nil {
		return err
	}
	if _, err := parsePostCommitQuietPeriod(c.PostCommitQuietPeriod); err != nil {
		return err
	}
	if err := validateCICommentMinConfidence(c.CI.CommentMinConfidence); err != nil {
		return err
	}
	if c.CI.CommentMaxFindings != nil && *c.CI.CommentMaxFindings < 0 {
		return fmt.Errorf("ci.comment_max_findings must be non-negative")
	}
	reasoning := []namedConfigValue{
		{key: "analyze_reasoning", value: c.AnalyzeReasoning},
		{key: "review_reasoning", value: c.ReviewReasoning},
		{key: "refine_reasoning", value: c.RefineReasoning},
		{key: "fix_reasoning", value: c.FixReasoning},
		{key: "classify_reasoning", value: c.ClassifyReasoning},
		{key: "ci.reasoning", value: c.CI.Reasoning},
	}
	reasoning = append(reasoning, analyzeReasoningValues(c.Analyze)...)
	if err := validateReasoningValues(reasoning...); err != nil {
		return err
	}
	return validateMinSeverityValues(
		namedConfigValue{key: "fix_min_severity", value: c.FixMinSeverity},
		namedConfigValue{key: "refine_min_severity", value: c.RefineMinSeverity},
		namedConfigValue{key: "review_min_severity", value: c.ReviewMinSeverity},
		namedConfigValue{key: "ci.min_severity", value: c.CI.MinSeverity},
	)
}

// UsesReviewMDFallback reports whether REVIEW.md may supply repo guidelines.
func (c *RepoConfig) UsesReviewMDFallback() bool {
	return c == nil || c.ReviewMDFallback == nil || *c.ReviewMDFallback
}

const (
	// DefaultReviewContextCount is how many earlier reviews go into a review
	// prompt when no config sets review_context_count.
	DefaultReviewContextCount    = 3
	DefaultPiJSONSchemaExtension = "npm:@nqbao/pi-json-schema@0.1.1"
	DefaultAgentQuotaCooldown    = 30 * time.Minute

	// DefaultHookTimeout bounds how long the post-commit hook waits for the
	// daemon's enqueue handler before giving up so a stalled daemon never
	// blocks a commit.
	DefaultHookTimeout = 3 * time.Second
	// DefaultHookTimeoutWindows is the Windows default. Each git subprocess
	// spawn costs ~250-750ms on Windows, so on a large repo the enqueue
	// handler's sequential git calls can exceed the non-Windows budget before
	// it can reply. The default is raised 10x to absorb that overhead. See #916.
	DefaultHookTimeoutWindows = 30 * time.Second
)

// DefaultConfig returns the default configuration
func DefaultConfig() *Config {
	cfg := &Config{
		ServerAddr:         "127.0.0.1:7373",
		MaxWorkers:         4,
		ReviewContextCount: DefaultReviewContextCount,
		DefaultAgent:       "codex",
		JobTimeoutMinutes:  30,
		AgentQuotaCooldown: DefaultAgentQuotaCooldown.String(),
		CodexCmd:           "codex",
		ClaudeCodeCmd:      "claude",
		CursorCmd:          "agent",
		PiCmd:              "pi",
		OpenCodeCmd:        "opencode",
		MuseCmd:            "muse",
		OmpCmd:             "omp",
		GrokCmd:            "grok",
		DroidCmd:           "droid",
		MouseEnabled:       true,
		Cost: CostConfig{
			Timeout: "10s",
		},
		Web: WebConfig{
			Enabled: true,
			Listen:  "127.0.0.1:0",
		},
		AgentHook: AgentHookConfig{
			TurnThreshold:         5,
			CommitThreshold:       0,
			FailedReviewThreshold: 4,
			Instruction:           "",
		},
		DroidHook: DroidHookConfig{
			TurnThreshold:         5,
			CommitThreshold:       0,
			FailedReviewThreshold: 4,
			Instruction:           "",
		},
		KataContext:  KataContextConfig{Mode: KataModeOff, MaxChars: defaultKataMaxChars},
		KataRubrics:  KataRubricsConfig{Mode: KataModeOff},
		Integrations: IntegrationsConfig{Kata: KataIntegrationConfig{Teammate: DefaultKataTeammate}},
		Agent: AgentConfig{
			Codex: CodexConfig{
				DisableReviewSkills:    true,
				IgnoreReviewUserConfig: true,
			},
			Pi: PiConfig{
				JSONSchemaExtension: DefaultPiJSONSchemaExtension,
			},
		},
	}
	cfg.CI.ThrottleBypassUsers = []string{
		"wesm", "mariusvniekerk",
	}
	return cfg
}

// DataDir returns the roborev data directory.
// Uses ROBOREV_DATA_DIR env var if set, otherwise ~/.roborev
func DataDir() string {
	if dir := os.Getenv("ROBOREV_DATA_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".roborev")
}

// GlobalConfigPath returns the path to the global config file
func GlobalConfigPath() string {
	return filepath.Join(DataDir(), "config.toml")
}

// LoadGlobal loads client/workflow configuration from the default path.
// Daemon-only sections are retained without requiring this process to serve
// them. Callers can report DaemonConfigWarnings; daemon and diagnostic
// callers must use the strict LoadGlobalFrom loader.
func LoadGlobal() (*Config, error) {
	return LoadGlobalClientFrom(GlobalConfigPath())
}

// LoadGlobalClientFrom loads workflow settings without rejecting unrelated
// daemon sections. The caller can report DaemonConfigWarnings separately.
func LoadGlobalClientFrom(path string) (*Config, error) {
	cfg, err := parseGlobalFrom(path)
	if err != nil {
		return nil, err
	}
	if err := normalizeClientConfig(cfg); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg.daemonErrs = applyDaemonSections(cfg)
	return cfg, nil
}

// LoadGlobalFrom loads and validates global configuration for a daemon or
// whole-file diagnostic. Unlike LoadGlobal, it validates daemon-only sections.
func LoadGlobalFrom(path string) (*Config, error) {
	cfg, err := LoadGlobalClientFrom(path)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(errors.Join(cfg.daemonErrs...), validateAgentMemoryMaxMB(cfg.AgentMemoryMaxMB)); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

func validateCICheckLogDir(path string) error {
	if path != "" && !filepath.IsAbs(path) {
		return fmt.Errorf("check_log_dir must be an absolute path")
	}
	return nil
}

func validateAgentMemoryMaxMB(mib int) error {
	if mib < 0 {
		return fmt.Errorf("agent_memory_max_mb must be 0 or more, got %d", mib)
	}
	return nil
}

// parseGlobalFrom decodes the global file and migrates deprecated keys.
func parseGlobalFrom(path string) (*Config, error) {
	cfg := DefaultConfig()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return cfg, nil
	}
	if err := rejectLegacyACPConfig(path); err != nil {
		return nil, safeGlobalConfigError(path, err)
	}
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, safeGlobalConfigError(path, err)
	}
	if err := validateKataRubricsMode(cfg.KataRubrics.Mode, true, md.IsDefined("kata_rubrics", "mode")); err != nil {
		return nil, safeGlobalConfigError(path, err)
	}
	cfg.migrateDeprecated(md)
	if err := cfg.migrateSearchEmbeddingsAPIKeyEnv(path, md); err != nil {
		return nil, safeGlobalConfigError(path, err)
	}
	return cfg, nil
}

func normalizeGlobalConfig(cfg *Config) error {
	if err := validateKataRubricsMode(cfg.KataRubrics.Mode, true, false); err != nil {
		return err
	}
	if err := normalizeClientConfig(cfg); err != nil {
		return err
	}
	cfg.daemonErrs = applyDaemonSections(cfg)
	return errors.Join(cfg.daemonErrs...)
}

// ValidateForDaemon validates workflow settings and daemon-only sections together.
func (c *Config) ValidateForDaemon() error {
	if err := normalizeGlobalConfig(c); err != nil {
		return err
	}
	return c.Validate()
}

func normalizeClientConfig(cfg *Config) error {
	if err := validateExperimentEntries(cfg.Experiments, true); err != nil {
		return markExperimentConfigError(err)
	}
	if err := validateConfig(cfg, cfg.ACP); err != nil {
		return err
	}
	return nil
}

// DaemonConfigWarnings returns daemon-section errors collected during loading.
func (c *Config) DaemonConfigWarnings() []error {
	return c.daemonErrs
}

// DeprecationWarnings returns human-readable deprecation notices recorded while
// loading the configuration file.
func (c *Config) DeprecationWarnings() []string {
	return slices.Clone(c.deprecationWarnings)
}

// SearchEmbeddingsLegacyAPIKeyEnv reports whether [search.embeddings] used the
// deprecated api_key_env key, returning the promoted env var name or a note when
// the legacy value had no usable variable name.
func (c *Config) SearchEmbeddingsLegacyAPIKeyEnv() (envName, invalidNote string) {
	return c.legacyEmbeddingsEnvName, c.legacyEmbeddingsEnvNote
}

func applyDaemonSections(c *Config) []error {
	var errs []error
	for _, section := range []struct {
		name     string
		validate func() error
	}{
		{"agentsview", func() error { return c.AgentsView.Validate(c.Cost) }},
		{"session_context", c.SessionContext.Validate},
		{"budget", c.Budget.Validate},
		{"ci", func() error {
			return errors.Join(
				validateCICommentMaxFindings(c.CI.CommentMaxFindings),
				validateCICommentMinConfidence(c.CI.CommentMinConfidence),
				validateCICheckLogDir(c.CI.CheckLogDir),
				c.CI.NormalizeInstallations(),
				validateCIPRFilters(c.CI),
			)
		}},
		{"schedule", c.Schedule.Validate},
		{"search", func() error { return validateSearchConfig(c.Search) }},
		{"remote", func() error { return validateRemoteConfig(c.Remote) }},
		{"web", func() error { return normalizeWebConfig(&c.Web, c.authKeyConfigured()) }},
		{"integrations.kata", c.Integrations.Kata.Validate},
	} {
		if err := section.validate(); err != nil {
			errs = append(errs, fmt.Errorf("[%s]: %w", section.name, err))
		}
	}
	return errs
}

func normalizeWebConfig(web *WebConfig, authKeyConfigured bool) error {
	if !web.Enabled {
		return nil
	}

	if web.Listen == "" {
		web.Listen = "127.0.0.1:0"
	}
	host, _, err := net.SplitHostPort(web.Listen)
	if err != nil {
		return fmt.Errorf("web listen address: %w", err)
	}
	if !isLoopbackHost(host) && len(web.AllowedOrigins) == 0 {
		return fmt.Errorf("non-loopback web listener requires allowed_origins")
	}

	if web.BasePath != "" {
		basePath, err := NormalizeWebBasePath(web.BasePath)
		if err != nil {
			return err
		}
		web.BasePath = basePath
	}
	if web.AuthMode != "" && web.AuthMode != WebAuthModeProxy {
		return fmt.Errorf("unsupported web auth mode %q", web.AuthMode)
	}
	if web.AuthMode == WebAuthModeProxy && (web.AuthToken != "" || web.AuthTokenFile != "") {
		return fmt.Errorf("web proxy auth mode must not configure auth_token or auth_token_file")
	}
	if web.AuthMode == WebAuthModeProxy && len(web.AllowedOrigins) != 0 {
		return fmt.Errorf("web proxy auth mode must not configure allowed_origins")
	}
	resolvedToken, err := web.ResolveAuthToken()
	if err != nil {
		return err
	}
	if len(web.AllowedOrigins) != 0 && resolvedToken == "" && !authKeyConfigured {
		return fmt.Errorf("web auth token or auth_key is required for allowed_origins")
	}
	var origins []string
	for i, raw := range web.AllowedOrigins {
		origin, err := normalizeWebOrigin(raw, true)
		if err != nil {
			return fmt.Errorf("allowed_origins[%d]: %w", i, err)
		}
		origins = append(origins, origin)
	}
	web.AllowedOrigins = origins

	if web.AuthMode == WebAuthModeProxy && web.PublicOrigin == "" {
		return fmt.Errorf("web proxy auth mode requires a public origin")
	}
	if web.PublicOrigin != "" {
		origin, err := normalizeWebOrigin(web.PublicOrigin, false)
		if err != nil {
			return err
		}
		web.PublicOrigin = origin
		parsedOrigin, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("web public origin: %w", err)
		}
		if web.AuthMode == WebAuthModeProxy && parsedOrigin.Scheme != "https" {
			return fmt.Errorf("web proxy auth mode requires an HTTPS public origin")
		}
		if web.AuthMode == "" && !isLoopbackHost(parsedOrigin.Hostname()) && resolvedToken == "" && !authKeyConfigured {
			return fmt.Errorf("web auth token or auth_key is required for a non-loopback public origin")
		}
	}
	return nil
}

// ResolveAuthToken validates and returns the effective browser auth token.
// Tokens configured in a file remain outside the serialized configuration.
func (web WebConfig) ResolveAuthToken() (string, error) {
	if web.AuthToken != "" && web.AuthTokenFile != "" {
		return "", fmt.Errorf("web auth_token and auth_token_file are mutually exclusive")
	}
	if web.AuthTokenFile == "" {
		if web.AuthToken != "" {
			if err := ValidateWebAuthToken(web.AuthToken); err != nil {
				return "", err
			}
		}
		return web.AuthToken, nil
	}

	secret, err := secretfile.Resolve(web.AuthTokenFile)
	if err != nil {
		return "", fmt.Errorf("read web auth token file: %w", err)
	}
	token := secret.Value
	if strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("web auth token file must contain a single token")
	}
	if err := ValidateWebAuthToken(token); err != nil {
		return "", err
	}
	return token, nil
}

// NormalizeWebBasePath validates the canonical external URL path prefix used
// by the browser application. The empty string means the origin root.
func NormalizeWebBasePath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("web base path must not have surrounding whitespace")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("web base path must be an absolute path")
	}
	if strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("web base path must not have a trailing slash")
	}
	if strings.ContainsAny(raw, "?#") {
		if strings.ContainsRune(raw, '?') {
			return "", fmt.Errorf("web base path must not contain a query")
		}
		return "", fmt.Errorf("web base path must not contain a fragment")
	}
	if strings.ContainsRune(raw, '%') {
		return "", fmt.Errorf("web base path must not contain percent escapes")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("web base path must not contain backslashes")
	}
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("web base path must not contain control characters")
	}
	if path.Clean(raw) != raw {
		return "", fmt.Errorf("web base path must be canonical")
	}
	return raw, nil
}

// ValidateWebAuthToken requires the canonical representation of a 256-bit
// browser token. Configuration docs direct users to generate these bytes with
// a cryptographically secure random source rather than choosing a password.
func ValidateWebAuthToken(token string) error {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		return fmt.Errorf("web auth token must be a base64url-encoded 32-byte random value")
	}
	return nil
}

func normalizeWebOrigin(raw string, listed bool) (string, error) {
	origin, err := url.Parse(raw)
	if err != nil || origin.Scheme == "" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return "", fmt.Errorf("web origin must be an exact HTTP or HTTPS origin")
	}
	scheme := strings.ToLower(origin.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("web origin must use HTTP or HTTPS")
	}
	hostname := strings.ToLower(origin.Hostname())
	if hostname == "" {
		return "", fmt.Errorf("web origin must include a hostname")
	}
	port := origin.Port()
	if listed {
		if addr, err := netip.ParseAddr(hostname); err == nil {
			hostname = addr.String()
		} else {
			for _, r := range hostname {
				if r > unicode.MaxASCII {
					return "", fmt.Errorf("use the punycode form for web origin hostnames")
				}
			}
		}
		if strings.ContainsAny(raw, "*?#") || strings.HasSuffix(origin.Host, ":") {
			return "", fmt.Errorf("expected an exact HTTP or HTTPS origin")
		}
		if port != "" {
			number, err := strconv.ParseUint(port, 10, 16)
			if err != nil {
				return "", fmt.Errorf("invalid web origin port")
			}
			port = strconv.FormatUint(number, 10)
		}
	} else if scheme == "http" && !isLoopbackHost(hostname) {
		return "", fmt.Errorf("web public origin must use HTTPS unless it is loopback")
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	authority := hostname
	if strings.Contains(hostname, ":") {
		authority = "[" + hostname + "]"
	}
	if port != "" {
		authority = net.JoinHostPort(hostname, port)
	}
	return scheme + "://" + authority, nil
}

func isLoopbackHost(host string) bool {
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// HiddenColumnsNoneSentinel is saved to hidden_columns when the
// user explicitly wants all columns visible. This distinguishes
// "hide nothing" from "never configured" (nil/empty slice).
const HiddenColumnsNoneSentinel = "_"

// migrateDeprecated promotes deprecated config keys to their
// replacements so the rest of the codebase only reads the new names.
// Uses TOML metadata to avoid overriding explicitly-set new keys.
func (c *Config) migrateDeprecated(md toml.MetaData) {
	// hide_addressed_by_default → hide_closed_by_default
	// Only promote if the new key wasn't explicitly set in the file.
	if c.HideAddressedByDefault && !md.IsDefined("hide_closed_by_default") {
		c.HideClosedByDefault = true
	}
	c.HideAddressedByDefault = false

	// Preserve explicit hidden_columns = [] as "hide nothing" before
	// the rename filter runs — otherwise a stale list that becomes
	// empty after filtering would be misinterpreted as "hide nothing"
	// instead of falling through to defaults.
	explicitlyEmpty := md.IsDefined("hidden_columns") &&
		len(c.HiddenColumns) == 0

	// hidden_columns: "handled"/"done" → "closed"
	filtered := c.HiddenColumns[:0]
	for _, name := range c.HiddenColumns {
		switch name {
		case "handled", "done":
			filtered = append(filtered, "closed")
		default:
			filtered = append(filtered, name)
		}
	}
	c.HiddenColumns = filtered

	if explicitlyEmpty {
		c.HiddenColumns = []string{HiddenColumnsNoneSentinel}
	}
}

func (c *Config) migrateSearchEmbeddingsAPIKeyEnv(path string, md toml.MetaData) error {
	if !md.IsDefined("search", "embeddings", "api_key_env") {
		return nil
	}
	raw := make(map[string]any)
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return err
	}
	searchTbl, _ := raw["search"].(map[string]any)
	embedTbl, _ := searchTbl["embeddings"].(map[string]any)
	rawVal, ok := embedTbl["api_key_env"]
	if !ok {
		return nil
	}
	envName, isString := rawVal.(string)
	envName = strings.TrimSpace(envName)
	rawAPIKey, hasAPIKeyEntry := embedTbl["api_key"]
	emptyAPIKeyTable := false
	if m, ok := rawAPIKey.(map[string]any); ok && len(m) == 0 {
		emptyAPIKeyTable = true
	}
	hasExplicitAPIKey := md.IsDefined("search", "embeddings", "api_key") && hasAPIKeyEntry && !emptyAPIKeyTable
	if isString && envName != "" {
		c.deprecationWarnings = append(
			c.deprecationWarnings,
			fmt.Sprintf(
				"search.embeddings.api_key_env is deprecated; use api_key = { env = %q } instead",
				envName,
			),
		)
		if !hasExplicitAPIKey && c.Search.Embeddings != nil && c.Search.Embeddings.APIKey.IsZero() {
			c.Search.Embeddings.APIKey = secretref.Ref{Env: envName}
			c.legacyEmbeddingsEnvName = envName
		}
		return nil
	}
	const note = `search.embeddings.api_key_env is deprecated and has no valid variable name; set api_key = { env = "NAME" }`
	c.deprecationWarnings = append(c.deprecationWarnings, note)
	if !hasExplicitAPIKey {
		c.legacyEmbeddingsEnvNote = note
		c.legacyEmbeddingsEnvRaw = rawVal
		c.hasInvalidLegacyEmbeddingsEnv = true
	}
	return nil
}

// RepoConfigPath returns the .roborev.toml path that should be read for
// repoPath, applying the linked-worktree fallback.
//
// A .roborev.toml that is gitignored (or otherwise untracked) lives only in
// the main checkout's working tree, so it is invisible from a worktree's
// directory. When repoPath has no .roborev.toml of its own, this resolves the
// main repository root via the git common dir and returns its config path.
//
// The fallback applies only when the main config is untracked. A tracked
// .roborev.toml is a versioned, branch-specific file: a worktree on a branch
// that removed it (or predates it) must not silently inherit the main
// checkout's branch copy, so in that case the worktree's own absence wins.
//
// Otherwise it returns repoPath's own (possibly nonexistent) config path, so
// callers keep their existing "file missing" behavior.
//
// All per-repo config loaders (decoded and raw) route through this so they
// agree on which file is authoritative.
func RepoConfigPath(repoPath string) string {
	return RepoConfigPathCtx(context.Background(), repoPath)
}

// RepoConfigPathCtx resolves the repo config path using ctx for git lookups.
func RepoConfigPathCtx(ctx context.Context, repoPath string) string {
	local := filepath.Join(repoPath, ".roborev.toml")
	if _, err := os.Stat(local); err == nil {
		return local
	}
	if info, err := os.Stat(filepath.Join(repoPath, ".git")); err == nil && info.IsDir() {
		return local
	}
	// Git cannot run in a missing directory, so the lookup below would fail
	// and fall back to local anyway. Skip the subprocesses. An empty path is
	// excluded because git runs in the current directory for it.
	if _, err := os.Stat(repoPath); err != nil && repoPath != "" {
		return local
	}

	// Most linked worktrees have no config to inherit. Their Git files name the
	// main checkout, so that takes no Git process. This runs for every config
	// read, and a review job reads the config many times.
	if mainRoot := mainRootFromGitFiles(repoPath); mainRoot != "" {
		if _, err := os.Stat(filepath.Join(mainRoot, ".roborev.toml")); errors.Is(err, os.ErrNotExist) {
			return local
		}
	}

	// Not present (or unreadable) at repoPath. If repoPath is a worktree, the
	// config may live only in the main checkout. Any resolution failure (not a
	// git repo, etc.) falls through to the local path.
	mainRoot, err := git.GetMainRepoRootCtx(ctx, repoPath)
	if err != nil || mainRoot == "" || mainRoot == repoPath {
		return local
	}
	mainPath := filepath.Join(mainRoot, ".roborev.toml")
	if _, err := os.Stat(mainPath); err != nil {
		return local
	}
	// Only inherit an untracked (gitignored/machine-local) main config. A
	// tracked file belongs to the main checkout's branch, not this worktree.
	tracked, err := git.HasTrackedFilesUnderCtx(ctx, mainRoot, mainPath)
	if err != nil || tracked {
		return local
	}
	return mainPath
}

// mainRootFromGitFiles returns the main checkout that a linked worktree's Git
// files name, or "" when only Git can tell. The files can hold relative paths,
// which are relative to the real directories, so symlinks are resolved first.
func mainRootFromGitFiles(worktree string) string {
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return ""
	}
	gitDir, commonDir, err := git.CheckoutGitDirs(root)
	if err != nil || filepath.Base(commonDir) != ".git" {
		return ""
	}
	if realGitDir, err := filepath.EvalSymlinks(gitDir); err != nil || realGitDir != gitDir {
		return ""
	}
	return filepath.Dir(commonDir)
}

// LoadRepoConfig loads per-repo config from .roborev.toml, applying the
// linked-worktree fallback via RepoConfigPath.
func LoadRepoConfig(repoPath string) (*RepoConfig, error) {
	cfg, _, err := LoadRepoConfigWithRaw(repoPath)
	return cfg, err
}

// LoadRepoConfigWithRaw loads typed and raw repository configuration from the
// same file contents. The raw map is authoritative for explicit zero-value
// presence when experiment overlays are merged.
func LoadRepoConfigWithRaw(repoPath string) (*RepoConfig, map[string]any, error) {
	return LoadRepoConfigWithRawCtx(context.Background(), repoPath)
}

// LoadRepoConfigWithRawCtx loads repository configuration using ctx for git lookups.
func LoadRepoConfigWithRawCtx(ctx context.Context, repoPath string) (*RepoConfig, map[string]any, error) {
	path := RepoConfigPathCtx(ctx, repoPath)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil, nil // No repo config
	}
	if err != nil {
		return nil, nil, err
	}
	return parseRepoConfig(data)
}

// parseRepoConfig decodes and validates repository config file contents. It
// depends on nothing but data, so equal bytes always give an equal result.
func parseRepoConfig(data []byte) (*RepoConfig, map[string]any, error) {
	raw := make(map[string]any)
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, nil, err
	}
	if err := rejectLegacyACPConfigRaw(raw); err != nil {
		return nil, nil, err
	}

	var cfg RepoConfig
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := validateKataRubricsMode(cfg.KataRubrics.Mode, false, md.IsDefined("kata_rubrics", "mode")); err != nil {
		return nil, nil, err
	}
	if err := validateRepoConfigScope(md); err != nil {
		return nil, nil, err
	}
	if err := validateExperimentEntries(cfg.Experiments, false); err != nil {
		return nil, nil, fmt.Errorf("config: %w", markExperimentConfigError(err))
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("config: %w", err)
	}

	return &cfg, raw, nil
}

func validateRepoConfigScope(md toml.MetaData) error {
	for _, key := range []string{"agentsview", "search", "review_mcp_config", "review_mcp_allowed_tools"} {
		if md.IsDefined(key) {
			return fmt.Errorf(
				"repository config key %q is global-only; move it to ~/.roborev/config.toml",
				key,
			)
		}
	}
	if md.IsDefined("fix_guidelines") {
		return fmt.Errorf(
			"repository config key %q is global-only; move it to ~/.roborev/config.toml",
			"fix_guidelines",
		)
	}
	if md.IsDefined("integrations", "kata") {
		return fmt.Errorf(
			"repository config key %q is global-only; move it to ~/.roborev/config.toml",
			"integrations.kata",
		)
	}
	if md.IsDefined("goal_review", "kata_gate") {
		return fmt.Errorf(
			"repository config key %q is global-only; move it to ~/.roborev/config.toml",
			"goal_review.kata_gate",
		)
	}
	for _, key := range []string{"check_model", "check_reasoning", "check_log_dir", "label_model", "label_reasoning", "complete_merged_reviews", "sandbox_reviews"} {
		if md.IsDefined("ci", key) {
			return fmt.Errorf(
				"repository config key %q is global-only; move it to ~/.roborev/config.toml",
				"ci."+key,
			)
		}
	}
	return nil
}

func rejectLegacyACPConfig(path string) error {
	raw := make(map[string]any)
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return err
	}
	return rejectLegacyACPConfigRaw(raw)
}

func rejectLegacyACPConfigRaw(raw map[string]any) error {
	acp, ok := raw["acp"].(map[string]any)
	if !ok {
		return nil
	}
	for _, value := range acp {
		if _, namedTable := value.(map[string]any); namedTable {
			continue
		}
		name, _ := acp["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "<name>"
		}
		return fmt.Errorf(
			"legacy [acp] configuration is no longer supported; move it to [acp.%s] and remove the name field",
			name,
		)
	}
	return nil
}

// ValidateRepoConfig returns any repo-config load or parse error for repoPath.
// Missing repo config is treated as valid.
func ValidateRepoConfig(repoPath string) error {
	if strings.TrimSpace(repoPath) == "" {
		return nil
	}
	_, err := LoadRepoConfig(repoPath)
	return err
}

// ResolvePostCommitReview returns the post-commit review mode for a repo.
// Returns "branch" when configured, otherwise "commit" (the default).
func ResolvePostCommitReview(repoPath string) string {
	cfg, err := LoadRepoConfig(repoPath)
	if err != nil || cfg == nil {
		return "commit"
	}
	if cfg.PostCommitReview == "branch" {
		return "branch"
	}
	return "commit"
}

// DefaultPostCommitBatchSize preserves the historical behavior of reviewing
// every commit when post-commit batching is unset or disabled.
const DefaultPostCommitBatchSize = 1

// ResolvePostCommitBatchSize returns the number of commits to accumulate
// before an automatic post-commit review. Values below 2 disable batching.
func ResolvePostCommitBatchSize(repoPath string) int {
	size, _ := ResolvePostCommitBatchSizeWithError(repoPath)
	return size
}

// ResolvePostCommitBatchSizeWithError preserves config load errors so hooks do
// not mistake a malformed batching config for an intentional disable.
func ResolvePostCommitBatchSizeWithError(repoPath string) (int, error) {
	if AgentHookActsOnFirstFailedReview(repoPath) {
		return DefaultPostCommitBatchSize, nil
	}
	return postCommitBatchSize(repoPath)
}

func postCommitBatchSize(repoPath string) (int, error) {
	cfg, raw, err := LoadRepoConfigWithRaw(repoPath)
	if err != nil {
		return DefaultPostCommitBatchSize, err
	}
	size := 0
	if IsKeyInTOMLFile(raw, "post_commit_batch_size") {
		size = cfg.PostCommitBatchSize
	} else {
		global, err := LoadGlobal()
		if err != nil {
			return DefaultPostCommitBatchSize, err
		}
		size = global.PostCommitBatchSize
	}
	if size < 2 {
		return DefaultPostCommitBatchSize, nil
	}
	return size, nil
}

// ResolvePostCommitQuietPeriod returns the repo quiet period, falling back to
// the global value. Explicit empty or zero repo values disable the timer. A
// repository that acts on its first failed review has no quiet period.
func ResolvePostCommitQuietPeriod(repoPath string) (time.Duration, error) {
	if AgentHookActsOnFirstFailedReview(repoPath) {
		return 0, nil
	}
	return postCommitQuietPeriod(repoPath)
}

func postCommitQuietPeriod(repoPath string) (time.Duration, error) {
	cfg, raw, err := LoadRepoConfigWithRaw(repoPath)
	if err != nil {
		return 0, err
	}
	value := ""
	if IsKeyInTOMLFile(raw, "post_commit_quiet_period") {
		value = cfg.PostCommitQuietPeriod
	} else {
		global, err := LoadGlobal()
		if err != nil {
			return 0, err
		}
		value = global.PostCommitQuietPeriod
	}
	return parsePostCommitQuietPeriod(value)
}

func parsePostCommitQuietPeriod(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	period, err := time.ParseDuration(value)
	if err != nil || period < 0 {
		return 0, fmt.Errorf("post_commit_quiet_period must be a non-negative duration, got %q", value)
	}
	return period, nil
}

// ResolveReuseReviewSessionFromConfig is the config-taking core used by
// experiment-aware enqueue paths.
func ResolveReuseReviewSessionFromConfig(repoCfg *RepoConfig, globalCfg *Config) bool {
	if repoCfg != nil && repoCfg.ReuseReviewSession != nil {
		return *repoCfg.ReuseReviewSession
	}
	if globalCfg != nil && globalCfg.ReuseReviewSession != nil {
		return *globalCfg.ReuseReviewSession
	}
	return false
}

// ResolveDisableCodexReviewSkills returns whether Codex review jobs should
// suppress Codex skill instructions. Priority: global > default true.
func ResolveDisableCodexReviewSkills(_ string, globalCfg *Config) bool {
	if globalCfg != nil {
		return globalCfg.Agent.Codex.DisableReviewSkills
	}
	return true
}

// ResolveIgnoreCodexReviewUserConfig returns whether Codex non-editing jobs should
// pass --ignore-user-config. Priority: global > default true.
func ResolveIgnoreCodexReviewUserConfig(_ string, globalCfg *Config) bool {
	if globalCfg != nil {
		return globalCfg.Agent.Codex.IgnoreReviewUserConfig
	}
	return true
}

// ResolveReuseReviewSessionLookbackFromConfig preserves explicit zero values
// through the raw map while avoiding a working-tree config reload.
func ResolveReuseReviewSessionLookbackFromConfig(
	repoCfg *RepoConfig, rawRepo map[string]any, globalCfg *Config,
) int {
	if repoCfg != nil && IsKeyInTOMLFile(rawRepo, "reuse_review_session_lookback") {
		if repoCfg.ReuseReviewSessionLookback <= 0 {
			return 0
		}
		return repoCfg.ReuseReviewSessionLookback
	}
	if globalCfg != nil && globalCfg.ReuseReviewSessionLookback > 0 {
		return globalCfg.ReuseReviewSessionLookback
	}
	return 0
}

// LoadRepoConfigFromRef loads per-repo config from .roborev.toml at a
// specific git ref (e.g., a commit SHA or "origin/main"). Returns
// (nil, nil) if the file doesn't exist at that ref. Returns an error
// for unexpected git failures (bad repo, corrupted objects, etc.).
func LoadRepoConfigFromRef(repoPath, ref string) (*RepoConfig, error) {
	cfg, _, err := LoadRepoConfigFromRefWithRaw(context.Background(), repoPath, ref)
	return cfg, err
}

// RepoCIReviewDefaultBranchAtRef reads only [ci] review_default_branch from
// the .roborev.toml at ref, so an explicit setting is found even when other
// settings in the file fail validation. It returns nil when the file or the
// key is absent, or when the file is not valid TOML.
func RepoCIReviewDefaultBranchAtRef(repoPath, ref string) *bool {
	data, err := git.ReadPolicyFile(context.Background(), repoPath, ref, ".roborev.toml")
	if err != nil {
		return nil
	}
	var file struct {
		CI struct {
			ReviewDefaultBranch *bool `toml:"review_default_branch"`
		} `toml:"ci"`
	}
	if _, err := toml.Decode(string(data), &file); err != nil {
		return nil
	}
	return file.CI.ReviewDefaultBranch
}

// LoadRepoConfigFromRefWithRaw loads typed and raw repository configuration
// from a git ref. The raw map preserves whether zero values were explicitly
// configured, which experiment overlays need for recursive merging.
func LoadRepoConfigFromRefWithRaw(ctx context.Context, repoPath, ref string) (*RepoConfig, map[string]any, error) {
	data, err := git.ReadPolicyFile(ctx, repoPath, ref, ".roborev.toml")
	if err != nil {
		if errors.Is(err, git.ErrUnresolvedLink) {
			return nil, nil, &ConfigParseError{Ref: ref, Err: err}
		}
		if errors.Is(err, git.ErrNotFile) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read .roborev.toml at %s: %w", ref, err)
	}

	var cfg RepoConfig
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, nil, &ConfigParseError{Ref: ref, Err: err}
	}
	if err := validateKataRubricsMode(cfg.KataRubrics.Mode, false, md.IsDefined("kata_rubrics", "mode")); err != nil {
		return nil, nil, &ConfigParseError{Ref: ref, Err: err}
	}
	if err := validateRepoConfigScope(md); err != nil {
		return nil, nil, &ConfigParseError{Ref: ref, Err: err}
	}
	if err := validateExperimentEntries(cfg.Experiments, false); err != nil {
		return nil, nil, fmt.Errorf(
			"experiment config at %s: %w", ref, markExperimentConfigError(err),
		)
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, &ConfigParseError{Ref: ref, Err: err}
	}
	raw := make(map[string]any)
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, nil, &ConfigParseError{Ref: ref, Err: err}
	}
	return &cfg, raw, nil
}

// RepoConfigSource keeps repository configuration paired with the location
// used to load its relative files. An empty Ref means Config came from the
// filesystem.
type RepoConfigSource struct {
	Config *RepoConfig
	Raw    map[string]any
	Ref    string
}

// LoadRepoConfigWithFallback loads repository configuration from ref, then
// falls back to the filesystem only when the ref has no .roborev.toml. Parse
// and Git errors retain ref so callers that continue with global settings read
// their relative custom-review files from the same trusted revision.
func LoadRepoConfigWithFallback(
	repoPath, ref string,
) (RepoConfigSource, error) {
	ref = strings.TrimSpace(ref)
	if ref != "" {
		cfg, raw, err := LoadRepoConfigFromRefWithRaw(context.Background(), repoPath, ref)
		if err != nil {
			return RepoConfigSource{Ref: ref}, err
		}
		if cfg != nil {
			return RepoConfigSource{Config: cfg, Raw: raw, Ref: ref}, nil
		}
	}
	cfg, raw, err := LoadRepoConfigWithRaw(repoPath)
	return RepoConfigSource{Config: cfg, Raw: raw}, err
}

// resolve returns the first non-zero value from the candidates, or defaultVal
// if all candidates are zero. This encapsulates the standard precedence logic
// (explicit > repo > global > default) used throughout config resolution.
func resolve[T comparable](defaultVal T, candidates ...T) T {
	var zero T
	for _, v := range candidates {
		if v != zero {
			return v
		}
	}
	return defaultVal
}

// resolveSlice returns the first non-empty slice from candidates, or defaultVal.
func resolveSlice[T any](defaultVal []T, candidates ...[]T) []T {
	for _, v := range candidates {
		if len(v) > 0 {
			return v
		}
	}
	return defaultVal
}

// resolveBool returns the first non-nil boolean from candidates, or defaultVal.
func resolveBool(defaultVal bool, candidates ...*bool) bool {
	for _, v := range candidates {
		if v != nil {
			return *v
		}
	}
	return defaultVal
}

func splitTrimmedCSV(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func singleTrimmedValue(value string) []string {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		return []string{trimmed}
	}
	return nil
}

func resolveNormalized(
	defaultVal string,
	normalize func(string) (string, error),
	explicit string,
	candidates ...string,
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return normalize(explicit)
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		if normalized, err := normalize(candidate); err == nil && normalized != "" {
			return normalized, nil
		}
	}
	return defaultVal, nil
}

// ResolveAgentFromConfig resolves the agent from the passed repoCfg and
// globalCfg, never reading the working tree.
func ResolveAgentFromConfig(explicit string, repoCfg *RepoConfig, globalCfg *Config) string {
	if value, ok := experimentOverlayString(repoCfg, "agent"); ok {
		return resolve("codex", explicit, value)
	}
	var repoVal string
	if repoCfg != nil {
		repoVal = repoCfg.Agent
	}
	var globalVal string
	if globalCfg != nil {
		globalVal = globalCfg.DefaultAgent
	}
	return resolve("codex", explicit, repoVal, globalVal)
}

// clampPositive returns v if v > 0, otherwise 0.
func clampPositive(v int) int {
	if v > 0 {
		return v
	}
	return 0
}

// ResolveJobTimeout determines job timeout based on config priority:
// 1. Per-repo config (if set and > 0)
// 2. Global config (if set and > 0)
// 3. Default (30 minutes)
func ResolveJobTimeout(repoPath string, globalCfg *Config) int {
	repoCfg, _ := LoadRepoConfig(repoPath)
	return ResolveJobTimeoutFromConfig(repoCfg, globalCfg)
}

// ResolveJobTimeoutFromConfig resolves runtime limits without reading repository files.
func ResolveJobTimeoutFromConfig(repoCfg *RepoConfig, globalCfg *Config) int {
	var repoVal int
	if repoCfg != nil {
		repoVal = clampPositive(repoCfg.JobTimeoutMinutes)
	}
	var globalVal int
	if globalCfg != nil {
		globalVal = clampPositive(globalCfg.JobTimeoutMinutes)
	}
	return resolve(30, repoVal, globalVal)
}

// DefaultHookTimeoutForOS returns the platform default post-commit hook
// timeout. Windows uses a longer default because each git subprocess spawn is
// costly there (see DefaultHookTimeoutWindows).
func DefaultHookTimeoutForOS() time.Duration {
	if runtime.GOOS == "windows" {
		return DefaultHookTimeoutWindows
	}
	return DefaultHookTimeout
}

// ResolveHookTimeout returns the post-commit hook request timeout.
// Priority: per-repo hook_timeout_seconds > global hook_timeout_seconds >
// platform default. Zero or negative values are ignored in favor of the next
// source.
//
// This runs inside the latency-sensitive post-commit hook, so it stays
// strictly filesystem-only: the per-repo lookup reads repoPath/.roborev.toml
// directly and deliberately skips LoadRepoConfig's linked-worktree fallback
// (RepoConfigPath), which would spawn git -- the exact Windows git-spawn cost
// this timeout exists to bound. A linked worktree without its own .roborev.toml
// therefore inherits the global / platform default rather than the main
// checkout's value.
func ResolveHookTimeout(repoPath string, globalCfg *Config) time.Duration {
	if repoCfg, err := loadRepoConfigFile(
		filepath.Join(repoPath, ".roborev.toml"),
	); err == nil && repoCfg != nil && repoCfg.HookTimeoutSeconds > 0 {
		return time.Duration(repoCfg.HookTimeoutSeconds) * time.Second
	}
	if globalCfg != nil && globalCfg.HookTimeoutSeconds > 0 {
		return time.Duration(globalCfg.HookTimeoutSeconds) * time.Second
	}
	return DefaultHookTimeoutForOS()
}

// loadRepoConfigFile decodes .roborev.toml from an explicit file path,
// returning (nil, nil) when the file is absent. Unlike LoadRepoConfig it does
// no linked-worktree fallback (RepoConfigPath), so it never spawns git.
func loadRepoConfigFile(path string) (*RepoConfig, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	var cfg RepoConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, err
	}
	if err := validateExperimentEntries(cfg.Experiments, false); err != nil {
		return nil, fmt.Errorf("config: %w", markExperimentConfigError(err))
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &cfg, nil
}

// ResolveAgentQuotaCooldown returns the maximum daemon-wide agent cooldown
// after a quota/session-limit error. Provider reset hints may shorten this
// value, but daemon scheduling must not lengthen beyond operator config.
func ResolveAgentQuotaCooldown(globalCfg *Config) time.Duration {
	d, err := parseAgentQuotaCooldown(globalCfg)
	if err != nil {
		return DefaultAgentQuotaCooldown
	}
	return d
}

func parseAgentQuotaCooldown(globalCfg *Config) (time.Duration, error) {
	if globalCfg == nil || strings.TrimSpace(globalCfg.AgentQuotaCooldown) == "" {
		return DefaultAgentQuotaCooldown, nil
	}
	d, err := time.ParseDuration(globalCfg.AgentQuotaCooldown)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("agent_quota_cooldown must be a positive duration such as \"30m\", got %q", globalCfg.AgentQuotaCooldown)
	}
	return d, nil
}

// ResolveIsolateReviews returns whether committed reviews use daemon-owned
// checkouts. Per-repo config overrides global; isolation is off by default.
func ResolveIsolateReviews(repoPath string, globalCfg *Config) bool {
	repoCfg, _ := LoadRepoConfig(repoPath)
	return ResolveIsolateReviewsFromConfig(repoCfg, globalCfg)
}

// ResolveIsolateReviewsFromConfig applies repo > global > default false.
func ResolveIsolateReviewsFromConfig(repoCfg *RepoConfig, globalCfg *Config) bool {
	if repoCfg != nil && repoCfg.IsolateReviews != nil {
		return *repoCfg.IsolateReviews
	}
	return globalCfg != nil && globalCfg.IsolateReviews
}

// ResolveReviewAvoidAuthorAgentFromConfig returns whether a review should avoid
// the agent that wrote the commits. It applies repo > global > default false.
func ResolveReviewAvoidAuthorAgentFromConfig(repoCfg *RepoConfig, globalCfg *Config) bool {
	if repoCfg != nil && repoCfg.ReviewAvoidAuthorAgent != nil {
		return *repoCfg.ReviewAvoidAuthorAgent
	}
	return globalCfg != nil && globalCfg.ReviewAvoidAuthorAgent
}

// ResolveAutoClosePassingReviews returns whether passing reviews should
// be automatically closed. Per-repo config overrides global.
func ResolveAutoClosePassingReviews(repoPath string, globalCfg *Config) bool {
	var repoVal *bool
	if repoCfg, err := LoadRepoConfig(repoPath); err == nil && repoCfg != nil {
		repoVal = repoCfg.AutoClosePassingReviews
	}
	var globalVal bool
	if globalCfg != nil {
		globalVal = globalCfg.AutoClosePassingReviews
	}
	return resolveBool(globalVal, repoVal)
}

// ResolveExcludePatterns returns the merged exclude patterns from
// repo config and global config. Repo patterns are read from the
// default branch (like review guidelines) to prevent untrusted
// branches from suppressing files in reviews. Falls back to the
// filesystem config only when no default branch config exists.
// Global patterns are appended after repo patterns (deduplicated).
//
// LoadUntrackedRepoConfig loads per-repo config from .roborev.toml only when
// the file is not tracked in Git. Commit and branch reviews use this so a
// branch that commits its own .roborev.toml cannot override a default branch
// that has only REVIEW.md (or no repo config at all), while an untracked local
// .roborev.toml still applies during local setup.
func LoadUntrackedRepoConfig(ctx context.Context, repoPath string) (*RepoConfig, error) {
	path := RepoConfigPathCtx(ctx, repoPath)
	// When RepoConfigPathCtx falls back to the main worktree, it has already
	// verified that the file is untracked there.
	if rel, err := filepath.Rel(repoPath, path); err == nil && filepath.IsLocal(filepath.Clean(rel)) {
		tracked, trackErr := git.HasTrackedFilesUnderCtx(ctx, repoPath, path)
		if trackErr != nil || tracked {
			return nil, nil
		}
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, _, err := parseRepoConfig(data)
	return cfg, err
}

// ResolveExcludePatternsFromConfig resolves exclude patterns from already-loaded
// trusted configuration without reading the working tree. Security reviews skip
// repo-level patterns so a repository cannot suppress files from review.
func ResolveExcludePatternsFromConfig(
	repoCfg *RepoConfig, globalCfg *Config, reviewType string,
) []string {
	var repo []string
	if reviewType != "security" && repoCfg != nil {
		repo = repoCfg.ExcludePatterns
	}
	var global []string
	if globalCfg != nil {
		global = globalCfg.ExcludePatterns
	}
	if len(repo) == 0 && len(global) == 0 {
		return nil
	}
	return mergePatterns(repo, global)
}

// ResolveExcludePatterns returns the effective exclude patterns for a repo.
// Security reviews skip repo-level patterns entirely so a
// compromised default branch cannot suppress files from review.
func ResolveExcludePatterns(
	ctx context.Context,
	repoPath string, globalCfg *Config, reviewType string,
) []string {
	var repo []string
	if reviewType != "security" {
		repo = loadRepoExcludePatterns(ctx, repoPath)
	}
	var global []string
	if globalCfg != nil {
		global = globalCfg.ExcludePatterns
	}
	if len(repo) == 0 && len(global) == 0 {
		return nil
	}
	return mergePatterns(repo, global)
}

// ResolveExcludePatternsLocal is like ResolveExcludePatterns but
// reads repo config from the working tree instead of the default
// branch. Use this for dirty reviews where the user is reviewing
// local changes and expects local config to apply.
func ResolveExcludePatternsLocal(
	repoPath string, globalCfg *Config, reviewType string,
) []string {
	var repo []string
	if reviewType != "security" {
		if fsCfg, err := LoadRepoConfig(repoPath); err == nil && fsCfg != nil {
			repo = fsCfg.ExcludePatterns
		}
	}
	var global []string
	if globalCfg != nil {
		global = globalCfg.ExcludePatterns
	}
	if len(repo) == 0 && len(global) == 0 {
		return nil
	}
	return mergePatterns(repo, global)
}

// loadRepoExcludePatterns reads exclude_patterns from the default
// branch's .roborev.toml, falling back to the filesystem config
// when no default branch config exists (e.g., no remote, or
// .roborev.toml not yet committed). This mirrors loadGuidelines
// to prevent untrusted branches from controlling review scope.
func loadRepoExcludePatterns(ctx context.Context, repoPath string) []string {
	onDefault := LoadDefaultBranchConfig(ctx, repoPath)
	if onDefault.Err != nil && IsConfigParseError(onDefault.Err) {
		return nil
	}
	if onDefault.Config != nil {
		return onDefault.Config.ExcludePatterns
	}
	var fsCfg *RepoConfig
	var err error
	if onDefault.Ref != "" && onDefault.Err == nil {
		fsCfg, err = LoadUntrackedRepoConfig(ctx, repoPath)
	} else {
		fsCfg, err = LoadRepoConfig(repoPath)
	}
	if err == nil && fsCfg != nil {
		return fsCfg.ExcludePatterns
	}
	return nil
}

func mergePatterns(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	merged := make([]string, 0, len(a)+len(b))
	for _, list := range [2][]string{a, b} {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			merged = append(merged, p)
		}
	}
	return merged
}

// IsBranchExcluded checks if a branch should be excluded from reviews
func IsBranchExcluded(repoPath, branch string) bool {
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil || repoCfg == nil {
		return false
	}

	return slices.Contains(repoCfg.ExcludedBranches, branch)
}

// IsCommitMessageExcluded checks if a commit should be excluded
// from reviews based on substring patterns configured in the
// repo's .roborev.toml.
func IsCommitMessageExcluded(repoPath, message string) bool {
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil || repoCfg == nil {
		return false
	}
	return messageMatchesPatterns(
		message, repoCfg.ExcludedCommitPatterns,
	)
}

// AllCommitMessagesExcluded reports whether every message in the
// slice matches at least one excluded-commit pattern. Returns false
// when the slice is empty or the repo has no config.
func AllCommitMessagesExcluded(
	repoPath string, messages []string,
) bool {
	if len(messages) == 0 {
		return false
	}
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil || repoCfg == nil {
		return false
	}
	for _, msg := range messages {
		if !messageMatchesPatterns(
			msg, repoCfg.ExcludedCommitPatterns,
		) {
			return false
		}
	}
	return true
}

// messageMatchesPatterns returns true when message contains at
// least one non-empty pattern (case-insensitive substring match).
func messageMatchesPatterns(
	message string, patterns []string,
) bool {
	lower := strings.ToLower(message)
	for _, pattern := range patterns {
		if pattern != "" &&
			strings.Contains(lower, strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}

// GetDisplayName returns the display name for a repo, or empty if not set
func GetDisplayName(repoPath string, globalCfg *Config) string {
	repoCfg, err := LoadRepoConfig(repoPath)
	if err == nil && repoCfg != nil && strings.TrimSpace(repoCfg.DisplayName) != "" {
		return repoCfg.DisplayName
	}
	if cfg := globalCfg.ForRepo(repoPath); cfg != nil {
		return strings.TrimSpace(cfg.project.DisplayName)
	}
	return ""
}

// ResolveModelFromConfig resolves the model from the passed repoCfg and
// globalCfg, never reading the working tree.
func ResolveModelFromConfig(explicit string, repoCfg *RepoConfig, globalCfg *Config) string {
	if value, ok := experimentOverlayString(repoCfg, "model"); ok {
		return resolve("", strings.TrimSpace(explicit), value)
	}
	var repoVal string
	if repoCfg != nil {
		repoVal = strings.TrimSpace(repoCfg.Model)
	}
	var globalVal string
	if globalCfg != nil {
		globalVal = strings.TrimSpace(globalCfg.DefaultModel)
	}
	return resolve("", strings.TrimSpace(explicit), repoVal, globalVal)
}

// DefaultMaxPromptSize is the default maximum prompt size in bytes (200KB)
const (
	DefaultMaxPromptSize = 200 * 1024
	DefaultSnapshotDir   = ".roborev"
)

// ResolveMaxPromptSize determines the maximum prompt size based on config priority:
// 1. Per-repo config (max_prompt_size in .roborev.toml)
// 2. Global config (default_max_prompt_size in config.toml)
// 3. Default (200KB)
func ResolveMaxPromptSize(repoPath string, globalCfg *Config) int {
	repoCfg, _ := LoadRepoConfig(repoPath)
	return ResolveMaxPromptSizeFromConfig(repoCfg, globalCfg)
}

// ResolveMaxPromptSizeFromConfig determines the maximum prompt size from
// already-loaded configuration without reading the working tree.
func ResolveMaxPromptSizeFromConfig(repoCfg *RepoConfig, globalCfg *Config) int {
	var repoVal int
	if repoCfg != nil {
		repoVal = clampPositive(repoCfg.MaxPromptSize)
	}
	var globalVal int
	if globalCfg != nil {
		globalVal = clampPositive(globalCfg.DefaultMaxPromptSize)
	}
	return resolve(DefaultMaxPromptSize, repoVal, globalVal)
}

// ResolveReviewContextCount returns how many earlier reviews go into a
// review prompt as context. Priority: repo > global > default. Callers pass
// the repo config they already trust (CI loads it from the default branch).
// Negative values resolve to 0, which disables context.
func ResolveReviewContextCount(repoCfg *RepoConfig, globalCfg *Config) int {
	count := DefaultReviewContextCount
	if repoCfg != nil && repoCfg.ReviewContextCount != nil {
		count = *repoCfg.ReviewContextCount
	} else if globalCfg != nil {
		count = globalCfg.ReviewContextCount
	}
	return max(count, 0)
}

// Kata context modes and the default cap on combined kata context bytes.
const (
	KataModeOff         = "off"
	KataModeCurrent     = "current"
	KataModeOpen        = "open"
	defaultKataMaxChars = 50000
)

// KataContextConfig controls pulling kata task context into review prompts.
type KataContextConfig struct {
	Mode     string `toml:"mode" comment:"Kata task context in review prompts: off | current | open (default off)."`
	MaxChars int    `toml:"max_chars" comment:"Max bytes of kata context to include (default 50000)."`
}

// ResolveKataContext returns the effective kata context settings for a repo,
// with per-repo values overriding the global config. Unknown modes resolve to
// "off"; a non-positive max_chars resolves to the default. The repo config is
// read from the working tree; callers that already hold a trusted repo config
// (e.g. CI, which loads it off the PR's default branch) should use
// ResolveKataContextFrom instead.
func ResolveKataContext(repoPath string, globalCfg *Config) KataContextConfig {
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil {
		repoCfg = nil
	}
	return ResolveKataContextFrom(repoCfg, globalCfg)
}

// ResolveKataContextFrom is ResolveKataContext for an already-loaded repo
// config (nil means no repo-level overrides).
func ResolveKataContextFrom(repoCfg *RepoConfig, globalCfg *Config) KataContextConfig {
	mode := ""
	maxChars := 0
	if globalCfg != nil {
		mode = globalCfg.KataContext.Mode
		maxChars = globalCfg.KataContext.MaxChars
	}
	if repoCfg != nil {
		if repoCfg.KataContext.Mode != "" {
			mode = repoCfg.KataContext.Mode
		}
		if repoCfg.KataContext.MaxChars != 0 {
			maxChars = repoCfg.KataContext.MaxChars
		}
	}
	return KataContextConfig{Mode: normalizeKataMode(mode), MaxChars: clampKataMaxChars(maxChars)}
}

func normalizeKataMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case KataModeCurrent:
		return KataModeCurrent
	case KataModeOpen:
		return KataModeOpen
	default:
		return KataModeOff
	}
}

func clampKataMaxChars(n int) int {
	if n <= 0 {
		return defaultKataMaxChars
	}
	return n
}

// ResolveSnapshotDir returns the absolute repo-local directory used for
// temporary diff and prior-review snapshots.
func ResolveSnapshotDir(repoPath string) (string, error) {
	cfg, err := LoadRepoConfig(repoPath)
	if err != nil {
		return "", err
	}
	return cfg.ResolveSnapshotDir(repoPath)
}

// ResolveSnapshotDir resolves the configured path without rereading the repo file.
func (c *RepoConfig) ResolveSnapshotDir(repoPath string) (string, error) {
	dir := DefaultSnapshotDir
	if c != nil && strings.TrimSpace(c.SnapshotDir) != "" {
		dir = strings.TrimSpace(c.SnapshotDir)
	}
	if strings.ContainsFunc(dir, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("snapshot_dir must not contain control characters: %q", dir)
	}
	clean := filepath.Clean(dir)
	if clean == "." || !filepath.IsLocal(clean) {
		return "", fmt.Errorf("snapshot_dir must be a relative path under the repo root: %s", dir)
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git"+string(filepath.Separator)) {
		return "", fmt.Errorf("snapshot_dir must not be inside .git: %s", dir)
	}
	return filepath.Join(repoPath, clean), nil
}

// ResolveACPAgentConfig returns the named ACP configuration effective for a
// repository. A repository entry replaces the complete same-name global entry.
func ResolveACPAgentConfig(name, repoPath string, globalCfg *Config) (ACPAgentConfig, bool) {
	var repoCfg *RepoConfig
	if repoPath != "" {
		loaded, err := LoadRepoConfig(repoPath)
		if err == nil {
			repoCfg = loaded
		}
	}
	return ResolveACPAgentConfigFromConfig(name, repoCfg, globalCfg)
}

// ResolveACPAgentConfigFromConfig is the config-taking core of
// ResolveACPAgentConfig. It never reads repository configuration from disk.
func ResolveACPAgentConfigFromConfig(
	name string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (ACPAgentConfig, bool) {
	name = strings.TrimSpace(name)
	if configName, ok := agentname.ACPConfigName(name); ok {
		name = configName
	}
	if name == "" {
		return ACPAgentConfig{}, false
	}
	if repoCfg != nil {
		if cfg, ok := repoCfg.ACP[name]; ok {
			return cloneACPAgentConfig(cfg), true
		}
	}
	if globalCfg != nil {
		cfg, ok := globalCfg.ACP[name]
		return cloneACPAgentConfig(cfg), ok
	}
	return ACPAgentConfig{}, false
}

// ResolveACPAgentConfigsFromConfig returns every effective named ACP
// configuration. Repository entries replace complete same-name global entries;
// unrelated global entries remain available. The returned map is independent
// of both source configurations.
func ResolveACPAgentConfigsFromConfig(
	repoCfg *RepoConfig,
	globalCfg *Config,
) ACPAgentConfigs {
	var resolved ACPAgentConfigs
	if globalCfg != nil && len(globalCfg.ACP) > 0 {
		resolved = make(ACPAgentConfigs, len(globalCfg.ACP))
		maps.Copy(resolved, globalCfg.ACP)
		for name, cfg := range resolved {
			resolved[name] = cloneACPAgentConfig(cfg)
		}
	}
	if repoCfg != nil && len(repoCfg.ACP) > 0 {
		if resolved == nil {
			resolved = make(ACPAgentConfigs, len(repoCfg.ACP))
		}
		maps.Copy(resolved, repoCfg.ACP)
		for name, cfg := range repoCfg.ACP {
			resolved[name] = cloneACPAgentConfig(cfg)
		}
	}
	return resolved
}

func cloneACPAgentConfig(cfg ACPAgentConfig) ACPAgentConfig {
	cfg.Args = slices.Clone(cfg.Args)
	return cfg
}

// EditGlobal applies change to the settings decoded from the global config
// file and writes back only what it changed, so comments, unknown settings,
// and untouched lines stay as written.
func EditGlobal(change func(doc map[string]any)) error {
	path := GlobalConfigPath()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	edited, err := configedit.Edit(data, configedit.Rules{}, func(doc map[string]any) error {
		change(doc)
		return nil
	})
	if err != nil {
		return err
	}
	return writeGlobalFile(path, edited, false)
}

// SaveGlobalTo saves the global configuration to a specific path.
func SaveGlobalTo(path string, cfg *Config) error {
	if err := normalizeGlobalConfig(cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	data, err := tomlv2.Marshal(cfg)
	if err != nil {
		return err
	}
	if data, err = preserveLegacyEmbeddingAPIKeyEnvTOML(data, cfg); err != nil {
		return err
	}

	return writeGlobalFile(path, data, false)
}

func writeGlobalFile(path string, data []byte, validate bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := atomicfile.Create(path, atomicfile.WithPerm(0o600), atomicfile.WithFollowLink())
	if err != nil {
		return err
	}
	defer func() { _ = f.Abort() }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	tmpPath := f.TempName()
	if validate {
		if _, err := LoadGlobalFrom(tmpPath); err != nil {
			if strings.Contains(err.Error(), tmpPath) {
				return errors.New(strings.ReplaceAll(err.Error(), tmpPath, path))
			}
			return err
		}
	}
	return f.Commit()
}

func preserveLegacyEmbeddingAPIKeyEnvTOML(data []byte, cfg *Config) ([]byte, error) {
	if !cfg.hasInvalidLegacyEmbeddingsEnv || cfg.Search.Embeddings == nil || !cfg.Search.Embeddings.APIKey.IsZero() {
		return data, nil
	}
	var wrapper struct {
		Search struct {
			Embeddings struct {
				APIKeyEnv any `toml:"api_key_env"`
			} `toml:"embeddings"`
		} `toml:"search"`
	}
	wrapper.Search.Embeddings.APIKeyEnv = cfg.legacyEmbeddingsEnvRaw
	wrapped, err := tomlv2.Marshal(wrapper)
	if err != nil {
		return nil, err
	}
	const prefix = "[search]\n[search.embeddings]\n"
	wrappedText := strings.ReplaceAll(string(wrapped), "\r\n", "\n")
	fragment := strings.TrimPrefix(wrappedText, prefix)
	if fragment == wrappedText {
		return append(data, append([]byte("\n"), wrapped...)...), nil
	}

	text := string(data)
	header := "[search.embeddings]\n"
	idx := strings.Index(text, header)
	if idx < 0 {
		header = "[search.embeddings]\r\n"
		idx = strings.Index(text, header)
	}
	if idx < 0 {
		return append(data, []byte("\n[search.embeddings]\n"+fragment)...), nil
	}
	sectionStart := idx + len(header)
	trimmed := strings.TrimLeft(fragment, "\r\n")
	if strings.HasPrefix(trimmed, "[") {
		// Table / array-of-tables headers ([search.embeddings.api_key_env]) must come
		// after all scalar keys in [search.embeddings] so subsequent keys remain inside
		// [search.embeddings] instead of landing under api_key_env.
		insertAt := len(text)
		rest := text[sectionStart:]
		if nextHeader := strings.Index(rest, "\n["); nextHeader >= 0 {
			insertAt = sectionStart + nextHeader + 1
		}
		block := trimmed
		if !strings.HasSuffix(block, "\n") {
			block += "\n"
		}
		if insertAt < len(text) && !strings.HasSuffix(block, "\n\n") {
			block += "\n"
		}
		if insertAt == len(text) && !strings.HasSuffix(text, "\n") {
			block = "\n" + block
		}
		return []byte(text[:insertAt] + block + text[insertAt:]), nil
	}
	return []byte(text[:sectionStart] + fragment + text[sectionStart:]), nil
}

// defaultHooksExample is appended (commented) only when creating the global
// config for the first time, so the [[hooks]] feature is discoverable without
// colliding with the (now omitted) empty hooks array.
const defaultHooksExample = `
# To run a command or built-in integration when reviews complete, add hooks.
# Uncomment and edit. See https://roborev.io for the full reference.
#
# [[hooks]]
# event = "review.failed"
# command = "notify-send 'roborev: review failed for {repo_name}'"
#
# [[hooks]]
# event = "review.*"
# type = "kata"
# project = "myproj"
`

// WriteDefaultGlobalConfigTo writes cfg to path for first-time creation,
// appending a commented [[hooks]] example. It writes atomically (temp file +
// rename) with 0600 permissions. Use SaveGlobalTo for subsequent rewrites.
func WriteDefaultGlobalConfigTo(path string, cfg *Config) error {
	if err := normalizeGlobalConfig(cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	data, err := tomlv2.Marshal(cfg)
	if err != nil {
		return err
	}
	if data, err = preserveLegacyEmbeddingAPIKeyEnvTOML(data, cfg); err != nil {
		return err
	}
	data = append(data, []byte(defaultHooksExample)...)

	f, err := os.CreateTemp(filepath.Dir(path), ".roborev-config-*.toml")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)

	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmpPath, path)
}

// SaveRepoConfigTo saves a per-repo configuration to a specific path.
func SaveRepoConfigTo(path string, cfg *RepoConfig) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	repoPath := filepath.Dir(path)
	raw, err := LoadRawRepo(repoPath)
	if err != nil {
		return err
	}
	data, err := tomlv2.Marshal(cfg)
	if err != nil {
		return err
	}
	data = filterUnintendedZeroRepoConfigKeys(data, cfg, raw)

	return writeRepoFile(path, data)
}

func writeRepoFile(path string, data []byte) error {
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o644), atomicfile.WithPreserveMode(), atomicfile.WithFollowLink())
}

func filterUnintendedZeroRepoConfigKeys(
	data []byte,
	cfg *RepoConfig,
	raw map[string]any,
) []byte {
	if cfg.FixCommitAuthor == "" &&
		!rawKeyPresent(raw, fixCommitAuthorKey) {
		data = removeTopLevelTOMLAssignment(data, fixCommitAuthorKey)
	}
	if len(cfg.FixCommitCoAuthoredBy) == 0 &&
		!rawKeyPresent(raw, fixCommitCoAuthorsKey) {
		data = removeTopLevelTOMLAssignment(data, fixCommitCoAuthorsKey)
	}
	if cfg.ReuseReviewSessionLookback == 0 &&
		!rawKeyPresent(raw, "reuse_review_session_lookback") {
		data = removeTopLevelTOMLAssignment(data, "reuse_review_session_lookback")
	}
	if cfg.PostCommitBatchSize == 0 &&
		!rawKeyPresent(raw, "post_commit_batch_size") {
		data = removeTopLevelTOMLAssignment(data, "post_commit_batch_size")
	}
	if cfg.PostCommitQuietPeriod == "" &&
		!rawKeyPresent(raw, "post_commit_quiet_period") {
		data = removeTopLevelTOMLAssignment(data, "post_commit_quiet_period")
	}
	if cfg.ReviewGuidelines == "" &&
		!rawKeyPresent(raw, "review_guidelines") {
		data = removeTopLevelTOMLAssignment(data, "review_guidelines")
	}
	if cfg.GoalReview.Watch == nil &&
		!rawKeyPresent(raw, "goal_review.watch") {
		data = removeTOMLSectionAssignment(data, "goal_review", "watch")
	}
	return data
}

func removeTOMLSectionAssignment(data []byte, section, key string) []byte {
	lines := strings.SplitAfter(string(data), "\n")
	kept := make([]string, 0, len(lines))
	inSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inSection = trimmed == "["+section+"]"
		}
		if inSection && strings.HasPrefix(trimmed, key+" =") {
			for len(kept) > 0 && strings.HasPrefix(strings.TrimSpace(kept[len(kept)-1]), "#") {
				kept = kept[:len(kept)-1]
			}
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, ""))
}

func removeTopLevelTOMLAssignment(data []byte, key string) []byte {
	lines := strings.SplitAfter(string(data), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), key+" =") {
			for len(kept) > 0 && strings.HasPrefix(strings.TrimSpace(kept[len(kept)-1]), "#") {
				kept = kept[:len(kept)-1]
			}
			continue
		}
		kept = append(kept, line)
	}
	var sb strings.Builder
	for _, line := range kept {
		sb.WriteString(line)
	}
	return []byte(sb.String())
}

// roborevIDPattern validates .roborev-id content.
// Must start with alphanumeric, then allows alphanumeric, dots, underscores, hyphens, colons, slashes, at-signs.
var roborevIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:@/-]*$`)

const roborevIDMaxLength = 256

// ValidateReporevID validates the content of a .roborev-id file.
// Returns empty string if valid, or an error message if invalid.
func ValidateRoborevID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "empty after trimming whitespace"
	}
	if len(id) > roborevIDMaxLength {
		return fmt.Sprintf("exceeds max length of %d characters", roborevIDMaxLength)
	}
	if !roborevIDPattern.MatchString(id) {
		return "invalid characters (must start with alphanumeric, then alphanumeric/._:@/-)"
	}
	return ""
}

// ReadRoborevID reads and validates the .roborev-id file from a repo.
// Returns the ID if valid, empty string if file doesn't exist or is invalid.
// If invalid, the error describes why.
func ReadRoborevID(repoPath string) (string, error) {
	path := filepath.Join(repoPath, ".roborev-id")
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read .roborev-id: %w", err)
	}

	id := strings.TrimSpace(string(content))
	if validationErr := ValidateRoborevID(id); validationErr != "" {
		return "", fmt.Errorf("invalid .roborev-id: %s", validationErr)
	}
	return id, nil
}

// ResolveRepoIdentity determines the unique identity for a repository.
// Resolution order:
// 1. .roborev-id file in repo root (if exists and valid)
// 2. Git remote "origin" URL
// 3. Any git remote URL
// 4. Fallback: local://{absolute_path}
//
// Note: Credentials are stripped from git remote URLs to prevent secrets from
// being persisted in the database or synced to PostgreSQL.
//
// The getRemoteURL parameter allows injection of git remote lookup for testing.
// Pass nil to use the default git.GetRemoteURL function.
func ResolveRepoIdentity(repoPath string, getRemoteURL func(repoPath, remoteName string) string) string {
	identity, _ := ResolveRepoIdentitySource(repoPath, getRemoteURL)
	return identity
}

// ResolveRepoIdentitySource also reports where the identity came from.
func ResolveRepoIdentitySource(repoPath string, getRemoteURL func(repoPath, remoteName string) string) (string, string) {
	// 1. Try .roborev-id file
	id, err := ReadRoborevID(repoPath)
	if err == nil && id != "" {
		return id, "explicit"
	}
	// If .roborev-id exists but is invalid, fall through (logged at call site if needed)

	// 2 & 3. Try git remote URL (origin first, then any)
	if getRemoteURL == nil {
		getRemoteURL = git.GetRemoteURL
	}
	remoteURL := getRemoteURL(repoPath, "")
	if remoteURL != "" {
		// Strip credentials from URL to avoid persisting secrets
		return stripURLCredentials(remoteURL), "remote"
	}

	// 4. Fallback to local path
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		absPath = repoPath
	}
	return "local://" + absPath, ""
}

// stripURLCredentials removes userinfo (username:password) from a URL.
// For non-URL strings (e.g., SSH URLs like git@github.com:user/repo.git),
// returns the original string unchanged.
func stripURLCredentials(rawURL string) string {
	// Try to parse as a standard URL
	parsed, err := url.Parse(rawURL)
	if err != nil {
		// Not a valid URL, return as-is
		return rawURL
	}

	// If there's no scheme, it's likely an SCP-style URL (git@host:repo.git).
	// Strip any credentials (user:pass@host:repo → host:repo).
	if parsed.Scheme == "" {
		if _, after, ok := strings.Cut(rawURL, "@"); ok {
			return after
		}
		return rawURL
	}

	// If there's no userinfo, return as-is
	if parsed.User == nil {
		return rawURL
	}

	// Clear the userinfo
	parsed.User = nil
	return parsed.String()
}

// RedactRemoteCredentials removes credentials from a remote address.
func RedactRemoteCredentials(remote string) string {
	remote = stripURLCredentials(remote)
	parsed, err := url.Parse(remote)
	if err != nil || parsed.Scheme == "" {
		return remote
	}
	parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = "", false, "", ""
	return parsed.String()
}

// KataRubricsConfig controls opt-in archival of custom review rubrics.
type KataRubricsConfig struct {
	Mode string `toml:"mode,omitempty" comment:"Archive custom rubrics to referenced Kata issues: off or current (global only)."`
}

func validateKataRubricsMode(mode string, global, present bool) error {
	if mode == "" && !present {
		return nil
	}
	if mode == KataModeOff || (global && mode == KataModeCurrent) {
		return nil
	}
	if global {
		return fmt.Errorf("kata_rubrics.mode must be off or current")
	}
	return fmt.Errorf("kata_rubrics.mode in repository configuration must be off")
}

// ResolveKataRubricsMode applies the repository opt-out to the global setting.
func ResolveKataRubricsMode(repo *RepoConfig, global *Config) string {
	if repo != nil && repo.KataRubrics.Mode == KataModeOff {
		return KataModeOff
	}
	if global != nil && global.KataRubrics.Mode == KataModeCurrent {
		return KataModeCurrent
	}
	return KataModeOff
}
