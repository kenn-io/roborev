package config

import (
	"fmt"
	"strings"
)

// CheckGlobalSettings checks settings that runtime loaders allow to fall back.
func CheckGlobalSettings(cfg *Config) error {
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
	if err := cfg.validateReasoningAndSeverity(); err != nil {
		return err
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
