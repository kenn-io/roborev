package config

import (
	"fmt"
	"strings"
	"time"
)

// CheckReasoningAgents checks overrides that only affect requests for a specific reasoning level.
func CheckReasoningAgents(cfg any) error {
	return checkAgentReferences(cfg, true)
}

// CheckGlobalSettings checks settings that runtime loaders allow to fall back.
func CheckGlobalSettings(cfg *Config) error {
	if err := CheckReasoningAgents(cfg); err != nil {
		return err
	}
	if err := cfg.Schedule.Validate(); err != nil {
		return err
	}
	if cfg.JobTimeoutMinutes < 0 {
		return fmt.Errorf("job_timeout_minutes must be non-negative, got %d", cfg.JobTimeoutMinutes)
	}
	if err := checkTimingSettings(cfg); err != nil {
		return err
	}
	if err := validateCIPRFilters(cfg.CI); err != nil {
		return fmt.Errorf("ci.%w", err)
	}
	if cfg.MaxWorkers < 1 {
		return fmt.Errorf("max_workers must be at least 1, got %d", cfg.MaxWorkers)
	}
	if _, err := parseAgentQuotaCooldown(cfg); err != nil {
		return err
	}
	if err := checkThresholds("agent_hook", cfg.AgentHook); err != nil {
		return err
	}
	if err := checkThresholds("droid_hook", AgentHookConfig(cfg.DroidHook)); err != nil {
		return err
	}
	if err := checkIntegrationSettings(cfg.KataContext.Mode, cfg.Hooks); err != nil {
		return err
	}
	if err := ResolveGlobalAutoDesignHeuristics(cfg).Validate(); err != nil {
		return err
	}
	_, err := ResolveFixCommitMetadataFrom(nil, cfg, nil, nil)
	return err
}

func checkTimingSettings(cfg *Config) error {
	q := cfg.CI.QuietHours
	for _, setting := range []struct {
		key, value string
		minimum    time.Duration
	}{
		{"ci.poll_interval", cfg.CI.PollInterval, minPollInterval},
		{"ci.repo_refresh_interval", cfg.CI.RepoRefreshInterval, minRepoRefreshInterval},
		{"ci.throttle_interval", cfg.CI.ThrottleInterval, 0},
		{"ci.quiet_hours.throttle_interval", q.ThrottleInterval, 0},
		{"ci.batch_timeout", cfg.CI.BatchTimeout, 0},
		{"sync.interval", cfg.Sync.Interval, time.Nanosecond},
		{"sync.connect_timeout", cfg.Sync.ConnectTimeout, time.Nanosecond},
		{"cost.timeout", cfg.Cost.Timeout, time.Nanosecond},
	} {
		if setting.value == "" {
			continue
		}
		if d, err := time.ParseDuration(setting.value); err != nil || d < setting.minimum {
			return fmt.Errorf("%s must be a duration of at least %s, got %q", setting.key, setting.minimum, setting.value)
		}
	}
	if q.Start != "" {
		if _, err := parseClockMinutes(q.Start); err != nil {
			return fmt.Errorf("ci.quiet_hours.start: %w", err)
		}
	}
	if q.End != "" {
		if _, err := parseClockMinutes(q.End); err != nil {
			return fmt.Errorf("ci.quiet_hours.end: %w", err)
		}
	}
	if q.Timezone != "" {
		if _, err := time.LoadLocation(q.Timezone); err != nil {
			return fmt.Errorf("ci.quiet_hours.timezone: %w", err)
		}
	}
	return nil
}

func checkThresholds(section string, h AgentHookConfig) error {
	switch {
	case h.TurnThreshold < 0:
		return fmt.Errorf("%s.turn_threshold must be 0 or more, got %d", section, h.TurnThreshold)
	case h.CommitThreshold < 0:
		return fmt.Errorf("%s.commit_threshold must be 0 or more, got %d", section, h.CommitThreshold)
	case h.FailedReviewThreshold < 0:
		return fmt.Errorf("%s.failed_review_threshold must be 0 or more, got %d", section, h.FailedReviewThreshold)
	}
	return nil
}

// CheckRepoSettings checks repository settings without changing review-time defaults.
func CheckRepoSettings(cfg *RepoConfig) error {
	if err := CheckReasoningAgents(cfg); err != nil {
		return err
	}
	if cfg.JobTimeoutMinutes < 0 {
		return fmt.Errorf("job_timeout_minutes must be non-negative, got %d", cfg.JobTimeoutMinutes)
	}
	switch cfg.PostCommitReview {
	case "", "commit", "branch":
	default:
		return fmt.Errorf("post_commit_review must be \"commit\" or \"branch\", got %q", cfg.PostCommitReview)
	}
	if err := checkIntegrationSettings(cfg.KataContext.Mode, cfg.Hooks); err != nil {
		return err
	}
	if err := AutoDesignHeuristicsFromConfig(cfg, nil).Validate(); err != nil {
		return err
	}
	_, err := ResolveFixCommitMetadataFrom(cfg, nil, nil, nil)
	return err
}

func checkIntegrationSettings(mode string, hooks []HookConfig) error {
	mode = strings.TrimSpace(mode)
	if mode != "" && normalizeKataMode(mode) == KataModeOff && !strings.EqualFold(mode, KataModeOff) {
		return fmt.Errorf("kata_context.mode must be \"off\", \"current\", or \"open\", got %q", mode)
	}
	for i, h := range hooks {
		switch h.Type {
		case "", "command", "beads", "kata", "webhook":
		default:
			return fmt.Errorf("hooks[%d].type must be \"command\", \"beads\", \"kata\", or \"webhook\", got %q", i, h.Type)
		}
	}
	return nil
}
