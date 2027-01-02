// Review/workflow agent, model, reasoning, severity, and review-type resolution.

package config

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// Canonical review type names.
const (
	ReviewTypeDefault   = "default"
	ReviewTypeSecurity  = "security"
	ReviewTypeDesign    = "design"
	ReviewTypeLookahead = "lookahead"
	ReviewTypeTestValue = "test-value"
	// ReviewTypeExhaustive is the default code review told to report every
	// supportable problem, with a finding count scaled to the change size.
	ReviewTypeExhaustive = "exhaustive"
	ReviewTypeGoal       = "goal"
)

// IsDefaultReviewType returns true if the review type represents the standard
// (non-specialized) code review. The canonical name is "default"; "general"
// and "review" are accepted as backward-compatible aliases.
func IsDefaultReviewType(rt string) bool {
	return rt == "" || rt == ReviewTypeDefault ||
		rt == "general" || rt == "review"
}

// IsGeneralReviewType reports whether the review type runs the general code
// review: the default review or its exhaustive variant. Both use the default
// system prompt and the review workflow's agent and model.
func IsGeneralReviewType(rt string) bool {
	return IsDefaultReviewType(rt) || rt == ReviewTypeExhaustive
}

func IsBuiltInReviewType(rt string) bool {
	return IsGeneralReviewType(rt) || rt == ReviewTypeSecurity ||
		rt == ReviewTypeDesign || rt == ReviewTypeLookahead ||
		rt == ReviewTypeTestValue
}

func validateReviewTypes(
	types []string,
	custom map[string]bool,
) ([]string, error) {
	validSpecial := map[string]bool{
		ReviewTypeSecurity:   true,
		ReviewTypeDesign:     true,
		ReviewTypeLookahead:  true,
		ReviewTypeTestValue:  true,
		ReviewTypeExhaustive: true,
	}
	seen := make(map[string]bool, len(types))
	canonical := make([]string, 0, len(types))
	for _, rt := range types {
		if rt == "" {
			return nil, fmt.Errorf(
				"invalid review_type %q "+
					"(valid: %s)", rt, validReviewTypesHelp(custom))
		}
		if IsDefaultReviewType(rt) {
			rt = ReviewTypeDefault
		} else if !validSpecial[rt] && !custom[rt] {
			return nil, fmt.Errorf(
				"invalid review_type %q "+
					"(valid: %s)", rt, validReviewTypesHelp(custom))
		}
		if !seen[rt] {
			seen[rt] = true
			canonical = append(canonical, rt)
		}
	}
	return canonical, nil
}

func validReviewTypesHelp(custom map[string]bool) string {
	types := []string{
		ReviewTypeDefault, ReviewTypeSecurity,
		ReviewTypeDesign, ReviewTypeLookahead, ReviewTypeTestValue,
		ReviewTypeExhaustive,
	}
	customTypes := make([]string, 0, len(custom))
	for name := range custom {
		customTypes = append(customTypes, name)
	}
	slices.Sort(customTypes)
	types = append(types, customTypes...)
	return strings.Join(types, ", ")
}

func ExplicitReviewTypes() []string {
	return []string{
		ReviewTypeSecurity, ReviewTypeDesign, ReviewTypeLookahead,
		ReviewTypeTestValue, ReviewTypeExhaustive,
	}
}

func WorkflowForReviewType(reviewType string) string {
	if IsGeneralReviewType(reviewType) || reviewType == ReviewTypeGoal {
		return "review"
	}
	return reviewType
}

// NormalizeReasoning validates and normalizes a reasoning level string.
// Returns the canonical legacy or exact effort name, or an error if invalid.
// Returns empty string (no error) for empty input.
func NormalizeReasoning(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return "", nil
	}

	switch normalized {
	case "maximum":
		return "maximum", nil
	case "thorough":
		return "thorough", nil
	case "standard":
		return "standard", nil
	case "fast":
		return "fast", nil
	case "low", "medium", "high", "xhigh", "max":
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid reasoning level: %q", value)
	}
}

// NormalizeMinSeverity validates and normalizes a minimum severity level string.
// Returns the canonical form (critical, high, medium, low) or an error if invalid.
// Returns empty string (no error) for empty input.
func NormalizeMinSeverity(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return "", nil
	}

	switch normalized {
	case "critical", "high", "medium", "low":
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid min_severity level: %q (valid: critical, high, medium, low)", value)
	}
}

// SeverityThresholdMarker is output by agents when all findings in a
// review are below the configured minimum severity.
const SeverityThresholdMarker = "SEVERITY_THRESHOLD_MET"

const (
	NoChangesMarker      = "NO_CHANGES_MADE"
	NoChangesInstruction = "If you edited no files and made no commit, end your report with " + NoChangesMarker + " on its own line. If a severity filter tells you to output a marker, output only that marker instead.\n"
)

// ReportsNoChanges recognizes a final no-change line or a standalone severity verdict.
func ReportsNoChanges(report string) bool {
	report = strings.TrimSpace(report)
	line := StripTimestampPrefix(report[strings.LastIndexByte(report, '\n')+1:])
	return strings.Trim(line, " \t\r`*_.-") == NoChangesMarker || IsMarkerOnlyOutput(report)
}

// timestampPrefix matches a bracketed time or date-time at the start of a
// line, after optional indentation and an optional list marker, e.g.
// "[2026-10-08 07:53am] ", "- [2026-10-08T14:53:00Z] ", "[07:53] ".
// Repository instructions sometimes tell agents to stamp every reply; the
// stamp is not part of the verdict, a severity label, or a section heading.
// Only one delimiter after the stamp is consumed, so indentation that belongs
// to the content (a rubric description, say) survives.
var timestampPrefix = regexp.MustCompile(`(?i)^([ \t]*(?:(?:[-*+•]|\d{1,9}[.)])[ \t]+)?)` +
	`\[\s*(?:\d{4}-\d{2}-\d{2}(?:[ t]` + stampTime + `)?|` + stampTime + `)\s*\][ \t]?`)

// stampTime matches a clock time with optional seconds, fraction, am/pm,
// UTC offset, and zone abbreviation, e.g. "07:53am", "14:53:00.123 +0000 UTC".
const stampTime = `\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?\s*(?:am|pm)?` +
	`(?:\s*(?:z|[+-]\d{2}:?\d{2}))?(?:\s*[a-z]{2,5})?`

// StripTimestampPrefix removes a bracketed timestamp from the start of a
// line, keeping the indentation and list marker before it and the content's
// own indentation after it.
func StripTimestampPrefix(line string) string {
	if !strings.Contains(line, "[") {
		return line
	}
	return timestampPrefix.ReplaceAllString(line, "${1}")
}

// IsMarkerOnlyOutput reports whether output is essentially the
// SeverityThresholdMarker by itself, allowing only whitespace,
// timestamp prefixes, and minimal markdown decoration: bold (**...**
// or __...__), italic (*...* or _..._), a fenced code block, a leading
// list bullet, and an optional trailing period. Any prose or other
// substantive content disqualifies the output, since we cannot reliably
// tell chatty narration from prose findings without severity labels.
//
// Callers that want to treat the marker as a "below threshold"
// signal should use this helper rather than substring matching,
// which is too easy to fool with marker-bearing prose findings.
func IsMarkerOnlyOutput(output string) bool {
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		lines[i] = StripTimestampPrefix(line)
	}
	s := strings.TrimSpace(strings.Join(lines, "\n"))
	if s == "" {
		return false
	}

	// Strip a fenced code block if the output is wrapped in one.
	if rest, ok := strings.CutPrefix(s, "```"); ok {
		if _, after, found := strings.Cut(rest, "\n"); found {
			s = after
		} else {
			s = rest
		}
		s = strings.TrimSuffix(s, "```")
		s = strings.TrimSpace(s)
	}

	// Strip a leading list marker (- or *) followed by space.
	if len(s) >= 2 && (s[0] == '-' || s[0] == '*') && s[1] == ' ' {
		s = strings.TrimSpace(s[2:])
	}

	// Strip surrounding bold/italic markers. Bold forms (** and __)
	// are stripped before italic forms (* and _) so that **X** fully
	// unwraps in one pass rather than degrading to *X*.
	for _, wrap := range []string{"**", "__", "*", "_"} {
		if strings.HasPrefix(s, wrap) && strings.HasSuffix(s, wrap) && len(s) >= 2*len(wrap) {
			s = strings.TrimSpace(s[len(wrap) : len(s)-len(wrap)])
		}
	}

	// Strip a trailing period.
	s = strings.TrimSpace(strings.TrimSuffix(s, "."))

	// Collapse any internal whitespace models might inject
	sNoSpace := strings.ReplaceAll(s, " ", "")
	sNoSpace = strings.ReplaceAll(sNoSpace, "\n", "")
	sNoSpace = strings.ReplaceAll(sNoSpace, "\r", "")
	sNoSpace = strings.ReplaceAll(sNoSpace, "\t", "")
	return sNoSpace == SeverityThresholdMarker
}

func resolveWorkflowReasoning(
	explicit, repoPath string,
	repoField func(*RepoConfig) string,
	fromConfig func(*RepoConfig) (string, error),
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if err := validateRepoReasoningOverride(repoPath, repoField); err != nil {
			return "", err
		}
		return NormalizeReasoning(explicit)
	}
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil {
		return "", err
	}
	return fromConfig(repoCfg)
}

func resolveReasoningFromConfig(
	explicit, defaultVal string,
	repoCfg *RepoConfig,
	repoField func(*RepoConfig) string,
	candidates ...string,
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if err := validateRepoReasoningOverrideValue(repoCfg, repoField); err != nil {
			return "", err
		}
		return NormalizeReasoning(explicit)
	}
	for _, value := range candidates {
		if strings.TrimSpace(value) != "" {
			return NormalizeReasoning(value)
		}
	}
	return defaultVal, nil
}

// ResolveReviewReasoning determines reasoning level for reviews.
// Priority: explicit > per-repo config > project > global config > default (thorough)
func ResolveReviewReasoning(explicit string, repoPath string, globalCfg *Config) (string, error) {
	return resolveWorkflowReasoning(explicit, repoPath,
		func(cfg *RepoConfig) string { return cfg.ReviewReasoning },
		func(repoCfg *RepoConfig) (string, error) {
			return ResolveReviewReasoningFromConfig("", repoCfg, globalCfg.ForRepo(repoPath))
		},
	)
}

// ResolveReviewReasoningFromConfig is the config-taking core of
// ResolveReviewReasoning: it resolves explicit > repoCfg > project > globalCfg > default
// ("thorough") entirely from the passed configs, never reading the working tree.
func ResolveReviewReasoningFromConfig(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (string, error) {
	if strings.TrimSpace(explicit) == "" {
		if value, ok := experimentOverlayString(repoCfg, "review_reasoning"); ok {
			if value == "" {
				return "thorough", nil
			}
			return NormalizeReasoning(value)
		}
	}
	var repoVal, projectVal, globalVal string
	if repoCfg != nil {
		repoVal = repoCfg.ReviewReasoning
	}
	if globalCfg != nil {
		projectVal = globalCfg.project.ReviewReasoning
		globalVal = globalCfg.ReviewReasoning
	}
	return resolveReasoningFromConfig(explicit, "thorough", repoCfg,
		func(cfg *RepoConfig) string { return cfg.ReviewReasoning },
		repoVal, projectVal, globalVal,
	)
}

// ResolveFixReasoning determines reasoning level for fix.
// Priority: explicit > per-repo config > global config > default (standard)
func ResolveFixReasoning(explicit string, repoPath string, globalCfg *Config) (string, error) {
	return resolveWorkflowReasoning(explicit, repoPath,
		func(cfg *RepoConfig) string { return cfg.FixReasoning },
		func(repoCfg *RepoConfig) (string, error) {
			return ResolveFixReasoningFromConfig("", repoCfg, globalCfg)
		},
	)
}

// ResolveFixReasoningFromConfig is the config-taking core of ResolveFixReasoning:
// it resolves explicit > repoCfg > globalCfg > default ("standard") entirely
// from the passed configs, never reading the working tree.
func ResolveFixReasoningFromConfig(
	explicit string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (string, error) {
	var repoVal, globalVal string
	if repoCfg != nil {
		repoVal = repoCfg.FixReasoning
	}
	if globalCfg != nil {
		globalVal = globalCfg.FixReasoning
	}
	return resolveReasoningFromConfig(explicit, "standard", repoCfg,
		func(cfg *RepoConfig) string { return cfg.FixReasoning },
		repoVal, globalVal,
	)
}

func validateRepoReasoningOverride(
	repoPath string,
	repoValue func(*RepoConfig) string,
) error {
	if strings.TrimSpace(repoPath) == "" {
		return nil
	}

	repoCfg, err := LoadRepoConfig(repoPath)
	// Entry points that must fail fast on malformed .roborev.toml call
	// ValidateRepoConfig separately. An explicit CLI value may bypass malformed
	// TOML, but it must not silently mask a parseable config validation error.
	if err != nil {
		if IsConfigValidationError(err) {
			return err
		}
		return nil
	}

	return validateRepoReasoningOverrideValue(repoCfg, repoValue)
}

// validateRepoReasoningOverrideValue is the config-taking core of
// validateRepoReasoningOverride: it validates the repo's workflow reasoning
// override on the passed repoCfg (nil-safe) without reading the working tree.
// A nil repoCfg or an empty override is treated as valid; a non-empty override
// that fails NormalizeReasoning returns the normalization error.
func validateRepoReasoningOverrideValue(
	repoCfg *RepoConfig,
	repoValue func(*RepoConfig) string,
) error {
	if repoCfg == nil {
		return nil
	}
	reasoning := strings.TrimSpace(repoValue(repoCfg))
	if reasoning == "" {
		return nil
	}
	_, err := NormalizeReasoning(reasoning)
	return err
}

// ResolveReviewMinSeverity determines minimum severity for review.
// Priority: explicit > per-repo config > global config > "" (no filter)
func ResolveReviewMinSeverity(explicit string, repoPath string, globalCfg *Config) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return NormalizeMinSeverity(explicit)
	}
	repoCfg, err := LoadRepoConfig(repoPath)
	if err != nil {
		return "", err
	}
	return ResolveReviewMinSeverityFromConfig(explicit, repoCfg, globalCfg)
}

// ResolveTrustedReviewMinSeverity determines minimum severity for committed
// reviews from the trusted default branch's .roborev.toml, matching how review
// guidelines and exclude_patterns ignore tracked branch overrides. When the
// default branch has no .roborev.toml, only an untracked local .roborev.toml
// may supply the setting; full filesystem fallback runs only when no default
// branch exists.
// Priority: explicit > trusted per-repo config > global config > "" (no filter)
func ResolveTrustedReviewMinSeverity(
	ctx context.Context, explicit string, repoPath string, globalCfg *Config,
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return NormalizeMinSeverity(explicit)
	}
	repoCfg, err := LoadTrustedRepoConfig(ctx, repoPath)
	if err != nil {
		return "", err
	}
	return ResolveReviewMinSeverityFromConfig(explicit, repoCfg, globalCfg)
}

// ResolveTrustedReviewMinSeverityFromConfig resolves review severity for
// committed changes when an experiment overlay may be present on repoCfg.
// Priority: explicit > experiment overlay > trusted default branch > global > "".
func ResolveTrustedReviewMinSeverityFromConfig(
	ctx context.Context, explicit string, repoCfg *RepoConfig, repoPath string, globalCfg *Config,
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return NormalizeMinSeverity(explicit)
	}
	if value, ok := experimentOverlayString(repoCfg, "review_min_severity"); ok {
		if value == "" {
			return "", nil
		}
		return NormalizeMinSeverity(value)
	}
	return ResolveTrustedReviewMinSeverity(ctx, "", repoPath, globalCfg)
}

// LoadTrustedRepoConfig loads per-repo configuration from the trusted default
// branch. When the default branch has no .roborev.toml, only an untracked
// local .roborev.toml is used; full filesystem fallback runs only when no
// default branch exists. A broken default-branch config suppresses repo config
// (nil, nil) to match guidelines and exclude_patterns rather than reading the
// checkout or failing reviews.
func LoadTrustedRepoConfig(ctx context.Context, repoPath string) (*RepoConfig, error) {
	return LoadTrustedRepoConfigWithMinSeverity(ctx, repoPath, "")
}

// LoadTrustedRepoConfigWithMinSeverity loads per-repo configuration from the
// trusted default branch, substituting explicitMinSeverity for the file's
// review_min_severity before validation when non-empty. That allows an
// explicit --min-severity override to keep trusted experiments intact when
// only review_min_severity is invalid, while still rejecting every other
// validation error.
func LoadTrustedRepoConfigWithMinSeverity(
	ctx context.Context, repoPath, explicitMinSeverity string,
) (*RepoConfig, error) {
	onDefault := LoadDefaultBranchConfig(ctx, repoPath)
	if err := ctx.Err(); err != nil && onDefault.Ref == "" {
		return nil, err
	}
	if onDefault.Ref != "" {
		if onDefault.Err != nil {
			if explicitMinSeverity != "" && IsConfigValidationError(onDefault.Err) {
				cfg, _, err := loadRepoConfigFromRefWithRaw(ctx, repoPath, onDefault.FilesRef(), explicitMinSeverity)
				return cfg, err
			}
			if (IsConfigParseError(onDefault.Err) && !IsConfigValidationError(onDefault.Err)) || IsExperimentConfigError(onDefault.Err) {
				return nil, nil
			}
			return nil, onDefault.Err
		}
		if onDefault.Config != nil {
			return onDefault.Config, nil
		}
		return loadUntrackedRepoConfigWithMinSeverity(ctx, repoPath, explicitMinSeverity)
	}
	cfg, _, err := loadRepoConfigWithRawMinSeverity(ctx, repoPath, explicitMinSeverity)
	return cfg, err
}

// ResolveReviewMinSeverityFromConfig resolves review severity from an
// already-loaded repository config without re-reading the working tree.
func ResolveReviewMinSeverityFromConfig(
	explicit string, repoCfg *RepoConfig, globalCfg *Config,
) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return NormalizeMinSeverity(explicit)
	}
	if value, ok := experimentOverlayString(repoCfg, "review_min_severity"); ok {
		if value == "" {
			return "", nil
		}
		return NormalizeMinSeverity(value)
	}
	if repoCfg != nil && strings.TrimSpace(repoCfg.ReviewMinSeverity) != "" {
		return NormalizeMinSeverity(repoCfg.ReviewMinSeverity)
	}
	if globalCfg != nil && strings.TrimSpace(globalCfg.ReviewMinSeverity) != "" {
		return NormalizeMinSeverity(globalCfg.ReviewMinSeverity)
	}
	return "", nil
}

// SeverityRank returns a numeric rank for a severity level: critical is
// 4, high 3, medium 2, low 1, and anything else 0. Higher rank means a
// stricter threshold (fewer findings pass).
func SeverityRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

// ResolveAgentForWorkflow determines which agent to use based on workflow and level.
// Priority (Option A - layer wins first, then specificity):
// 1. CLI explicit
// 2. Repo {workflow}_agent_{level}
// 3. Repo {workflow}_agent
// 4. Repo agent
// 5. Global {workflow}_agent_{level}
// 6. Global {workflow}_agent
// 7. Global default_agent
// 8. "codex"
func ResolveAgentForWorkflow(cli, repoPath string, globalCfg *Config, workflow, level string) string {
	repoCfg, _ := LoadRepoConfig(repoPath)
	return ResolveAgentForWorkflowFromConfig(cli, repoCfg, globalCfg, workflow, level)
}

// ResolveAgentForWorkflowFromConfig is the config-taking core of
// ResolveAgentForWorkflow: it resolves entirely from the passed repoCfg and
// globalCfg, never reading the working tree. Use this in contexts (e.g. CI
// panels) that must resolve from a config loaded off the default branch.
func ResolveAgentForWorkflowFromConfig(
	cli string,
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow, level string,
) string {
	if s := strings.TrimSpace(cli); s != "" {
		return s
	}
	if s, ok := experimentWorkflowValue(repoCfg, workflow, level, true); ok {
		if s != "" {
			return s
		}
		return "codex"
	}
	if s := getWorkflowValue(repoCfg, globalCfg, workflow, level, true); s != "" {
		return s
	}
	return "codex"
}

// HasExplicitReviewAgent reports whether the review agent was configured
// rather than supplied by the built-in default.
func HasExplicitReviewAgent(repoRoot string, global *Config) bool {
	global = global.ForRepo(repoRoot)
	if repoCfg, err := LoadRepoConfig(repoRoot); err == nil {
		reasoning := ""
		if resolved, resolveErr := ResolveReviewReasoningFromConfig("", repoCfg, global); resolveErr == nil {
			reasoning = resolved
		}
		if repoCfg != nil && strings.TrimSpace(repoCfg.Agent) != "" {
			return true
		}
		if HasWorkflowAgentOverrideFromConfig(repoCfg, global, "review", reasoning) {
			return true
		}
	}
	if raw, err := LoadRawGlobal(); err == nil {
		if v, ok := raw["default_agent"].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// HasWorkflowAgentOverrideFromConfig reports whether repo/global config has a
// workflow-specific primary agent override for the given workflow and reasoning
// level. It intentionally excludes generic repo agent and global default_agent
// values because those are preferences, not workflow pins.
func HasWorkflowAgentOverrideFromConfig(
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow, level string,
) bool {
	if value, ok := experimentWorkflowValue(repoCfg, workflow, level, true); ok {
		return value != ""
	}
	allowAnalyzeFallback := workflowAllowsAnalyzeFallback(workflow)
	repoCustomDefined := false
	globalCustomDefined := false
	if repoCfg != nil {
		_, repoCustomDefined = repoCfg.Review.Types[workflow]
	}
	if globalCfg != nil {
		_, globalCustomDefined = globalCfg.Review.Types[workflow]
	}
	customDefined := repoCustomDefined || globalCustomDefined
	if repoCfg != nil {
		if repoWorkflowField(repoCfg, workflow, level, true) != "" ||
			repoWorkflowField(repoCfg, workflow, "", true) != "" {
			return true
		}
		if allowAnalyzeFallback {
			if repoCustomDefined && customReviewTypeField(
				repoCfg.Review.Types, workflow, true,
			) != "" {
				return true
			}
			if !customDefined && analyzeField(repoCfg.Analyze, workflow, true) != "" {
				return true
			}
		}
		if strings.TrimSpace(repoCfg.Agent) != "" {
			return false
		}
	}
	if globalCfg != nil {
		if globalWorkflowField(globalCfg, workflow, level, true) != "" ||
			globalWorkflowField(globalCfg, workflow, "", true) != "" {
			return true
		}
		if allowAnalyzeFallback {
			if globalCustomDefined && !repoCustomDefined {
				return customReviewTypeField(
					globalCfg.Review.Types, workflow, true,
				) != ""
			}
			if !customDefined && analyzeField(globalCfg.Analyze, workflow, true) != "" {
				return true
			}
		}
	}
	return false
}

// ResolveModelForWorkflowFromConfig resolves a workflow model from the passed
// repoCfg and globalCfg only, never reading the working tree.
func ResolveModelForWorkflowFromConfig(
	cli string,
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow, level string,
) string {
	if s := strings.TrimSpace(cli); s != "" {
		return s
	}
	if s, ok := experimentWorkflowValue(repoCfg, workflow, level, false); ok {
		return s
	}
	return getWorkflowValue(repoCfg, globalCfg, workflow, level, false)
}

// ResolveWorkflowModelFromConfig resolves a workflow-specific model from the
// passed repoCfg and globalCfg only, skipping generic defaults (repo model,
// global default_model) and never reading the working tree.
func ResolveWorkflowModelFromConfig(
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow, level string,
) string {
	if s, ok := experimentWorkflowValue(repoCfg, workflow, level, false); ok {
		return s
	}
	allowAnalyzeFallback := workflowAllowsAnalyzeFallback(workflow)
	repoCustomDefined := false
	globalCustomDefined := false
	if repoCfg != nil {
		_, repoCustomDefined = repoCfg.Review.Types[workflow]
	}
	if globalCfg != nil {
		_, globalCustomDefined = globalCfg.Review.Types[workflow]
	}
	customDefined := repoCustomDefined || globalCustomDefined
	if repoCfg != nil {
		if s := repoWorkflowField(repoCfg, workflow, level, false); s != "" {
			return s
		}
		if s := repoWorkflowField(repoCfg, workflow, "", false); s != "" {
			return s
		}
		if allowAnalyzeFallback {
			if repoCustomDefined {
				if s := customReviewTypeField(
					repoCfg.Review.Types, workflow, false,
				); s != "" {
					return s
				}
			}
			if !customDefined {
				if s := analyzeField(repoCfg.Analyze, workflow, false); s != "" {
					return s
				}
			}
		}
	}
	if globalCfg != nil {
		if s := globalWorkflowField(globalCfg, workflow, level, false); s != "" {
			return s
		}
		if s := globalWorkflowField(globalCfg, workflow, "", false); s != "" {
			return s
		}
		if allowAnalyzeFallback {
			if globalCustomDefined && !repoCustomDefined {
				return customReviewTypeField(
					globalCfg.Review.Types, workflow, false,
				)
			}
			if !customDefined {
				if s := analyzeField(globalCfg.Analyze, workflow, false); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func resolveBackupWorkflowValue(
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow string,
	isAgent, includeGlobalDefault bool,
) string {
	if workflowAllowsAnalyzeFallback(workflow + "_backup") {
		workflow = "review"
	}
	if value, ok := experimentWorkflowBackupValue(repoCfg, workflow, isAgent); ok {
		return value
	}
	suffix := "_backup_model"
	if isAgent {
		suffix = "_backup_agent"
	}
	if repoCfg != nil {
		if s := lookupFieldByTag(reflect.ValueOf(*repoCfg), workflow+suffix); s != "" {
			return s
		}
		repoGeneric := repoCfg.BackupModel
		if isAgent {
			repoGeneric = repoCfg.BackupAgent
		}
		if s := strings.TrimSpace(repoGeneric); s != "" {
			return s
		}
	}
	if globalCfg != nil {
		if s := lookupFieldByTag(reflect.ValueOf(*globalCfg), workflow+suffix); s != "" {
			return s
		}
		if includeGlobalDefault {
			globalDefault := globalCfg.DefaultBackupModel
			if isAgent {
				globalDefault = globalCfg.DefaultBackupAgent
			}
			if s := strings.TrimSpace(globalDefault); s != "" {
				return s
			}
		}
	}
	return ""
}

// ResolveBackupAgentForWorkflowFromConfig resolves the backup agent for a
// workflow from the passed repoCfg and globalCfg only, never reading the
// working tree.
func ResolveBackupAgentForWorkflowFromConfig(repoCfg *RepoConfig, globalCfg *Config, workflow string) string {
	return resolveBackupWorkflowValue(repoCfg, globalCfg, workflow, true, true)
}

// ResolveBackupModelForWorkflow returns the backup model for a workflow,
// or empty string if none is configured.
// Priority:
//  1. Repo {workflow}_backup_model
//  2. Repo backup_model (generic)
//  3. Global {workflow}_backup_model
//  4. Global default_backup_model
//  5. "" (no override — agent uses its default)
func ResolveBackupModelForWorkflow(repoPath string, globalCfg *Config, workflow string) string {
	repoCfg, _ := LoadRepoConfig(repoPath)
	return ResolveBackupModelForWorkflowFromConfig(repoCfg, globalCfg, workflow)
}

// ResolveBackupModelForWorkflowFromConfig is the config-taking core of
// ResolveBackupModelForWorkflow: it resolves entirely from the passed repoCfg
// and globalCfg, never reading the working tree.
func ResolveBackupModelForWorkflowFromConfig(repoCfg *RepoConfig, globalCfg *Config, workflow string) string {
	return resolveBackupWorkflowValue(repoCfg, globalCfg, workflow, false, true)
}

// ResolveWorkflowScopedBackupModelFromConfig resolves only the
// workflow-scoped backup model fields — repo {workflow}_backup_model, repo
// backup_model, global {workflow}_backup_model — excluding the trailing
// global default_backup_model fallback of
// ResolveBackupModelForWorkflowFromConfig. Workflow-scoped fields pair with
// the workflow's resolved backup agent, whereas default_backup_model pairs
// with default_backup_agent; the ACP backup pairing guard relies on this
// distinction.
func ResolveWorkflowScopedBackupModelFromConfig(repoCfg *RepoConfig, globalCfg *Config, workflow string) string {
	return resolveBackupWorkflowValue(repoCfg, globalCfg, workflow, false, false)
}

// lookupFieldByTag finds a struct field by its TOML tag and returns its trimmed value.
func lookupFieldByTag(v reflect.Value, key string) string {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("toml")
		if tag == "" {
			continue
		}
		if strings.Split(tag, ",")[0] == key {
			return strings.TrimSpace(v.Field(i).String())
		}
	}
	return ""
}

// getWorkflowValue looks up agent or model config following Option A priority.
// The per-type [analyze.<workflow>] map is used only for review workflows that
// have no dedicated primary fields (e.g. "lookahead"), so legacy analyze tables
// never reconfigure native workflows such as security or design reviews.
func getWorkflowValue(repo *RepoConfig, global *Config, workflow, level string, isAgent bool) string {
	allowAnalyzeFallback := workflowAllowsAnalyzeFallback(workflow)
	repoCustomDefined := false
	globalCustomDefined := false
	if repo != nil {
		_, repoCustomDefined = repo.Review.Types[workflow]
	}
	if global != nil {
		_, globalCustomDefined = global.Review.Types[workflow]
	}
	customDefined := repoCustomDefined || globalCustomDefined
	// Repo layer: level-specific > workflow-specific > analyze override > generic
	if repo != nil {
		if s := repoWorkflowField(repo, workflow, level, isAgent); s != "" {
			return s
		}
		if s := repoWorkflowField(repo, workflow, "", isAgent); s != "" {
			return s
		}
		if allowAnalyzeFallback {
			if s := customReviewTypeField(repo.Review.Types, workflow, isAgent); s != "" {
				return s
			}
			if !customDefined {
				if s := analyzeField(repo.Analyze, workflow, isAgent); s != "" {
					return s
				}
			}
		}
		if isAgent && strings.TrimSpace(repo.Agent) != "" {
			return strings.TrimSpace(repo.Agent)
		}
		if !isAgent && strings.TrimSpace(repo.Model) != "" {
			return strings.TrimSpace(repo.Model)
		}
	}
	// Global layer: level-specific > workflow-specific > analyze override > generic
	if global != nil {
		if s := globalWorkflowField(global, workflow, level, isAgent); s != "" {
			return s
		}
		if s := globalWorkflowField(global, workflow, "", isAgent); s != "" {
			return s
		}
		if allowAnalyzeFallback && !repoCustomDefined {
			if s := customReviewTypeField(global.Review.Types, workflow, isAgent); s != "" {
				return s
			}
			if !customDefined {
				if s := analyzeField(global.Analyze, workflow, isAgent); s != "" {
					return s
				}
			}
		}
		if isAgent && strings.TrimSpace(global.DefaultAgent) != "" {
			return strings.TrimSpace(global.DefaultAgent)
		}
		if !isAgent && strings.TrimSpace(global.DefaultModel) != "" {
			return strings.TrimSpace(global.DefaultModel)
		}
	}
	return ""
}

func workflowAllowsAnalyzeFallback(workflow string) bool {
	return !workflowHasPrimaryConfigField(reflect.TypeFor[RepoConfig](), workflow) &&
		!workflowHasPrimaryConfigField(reflect.TypeFor[Config](), workflow)
}

func workflowHasPrimaryConfigField(t reflect.Type, workflow string) bool {
	workflow = strings.TrimSpace(workflow)
	if workflow == "" {
		return false
	}

	agentPrefix := workflow + "_agent"
	modelPrefix := workflow + "_model"
	for field := range t.Fields() {
		tag := field.Tag.Get("toml")
		key, _, _ := strings.Cut(tag, ",")
		if key == agentPrefix || key == modelPrefix ||
			strings.HasPrefix(key, agentPrefix+"_") ||
			strings.HasPrefix(key, modelPrefix+"_") {
			return true
		}
	}
	return false
}

// workflowFieldKey builds the TOML key for a workflow field lookup.
// Examples: workflowFieldKey("review", "fast", true) => "review_agent_fast"
//
//	workflowFieldKey("review", "", true) => "review_agent"
func workflowFieldKey(workflow, level string, isAgent bool) string {
	kind := "model"
	if isAgent {
		kind = "agent"
	}
	if level == "" {
		return workflow + "_" + kind
	}
	return workflow + "_" + kind + "_" + level
}

// lookupWorkflowField retrieves a workflow field value from any struct using
// reflection and TOML tags. This replaces the former repoWorkflowField and
// globalWorkflowField switch statements with a single, tag-driven lookup that
// automatically supports new workflows/levels when fields are added.
func lookupWorkflowField(v reflect.Value, workflow, level string, isAgent bool) string {
	levels := []string{level}
	if legacy := legacyReasoningFallback(level); legacy != "" {
		levels = append(levels, legacy)
	}

	t := v.Type()
	for _, candidate := range levels {
		key := workflowFieldKey(workflow, candidate, isAgent)
		for i := 0; i < t.NumField(); i++ {
			tag := t.Field(i).Tag.Get("toml")
			if tag == "" {
				continue
			}
			if strings.Split(tag, ",")[0] == key {
				if value := strings.TrimSpace(v.Field(i).String()); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// legacyReasoningFallback preserves level-specific routing for values that
// were accepted as aliases before exact native efforts were introduced.
func legacyReasoningFallback(level string) string {
	switch level {
	case "low":
		return "fast"
	case "high":
		return "thorough"
	case "xhigh", "max":
		return "maximum"
	default:
		return ""
	}
}

func repoWorkflowField(r *RepoConfig, workflow, level string, isAgent bool) string {
	if r == nil {
		return ""
	}
	return lookupWorkflowField(reflect.ValueOf(*r), workflow, level, isAgent)
}

func globalWorkflowField(g *Config, workflow, level string, isAgent bool) string {
	if g == nil {
		return ""
	}
	if !isAgent && workflow == "review" {
		if model := strings.TrimSpace(g.project.ReviewModel); model != "" {
			return model
		}
	}
	return lookupWorkflowField(reflect.ValueOf(*g), workflow, level, isAgent)
}
