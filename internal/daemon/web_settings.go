package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
)

type WebWorkflowSettings struct {
	Agent     string `json:"agent"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
}

type WebBackupSettings struct {
	Agent string `json:"agent"`
	Model string `json:"model"`
}

type WebBudgetSettings struct {
	Enabled           bool                    `json:"enabled"`
	DailyLimitCents   int                     `json:"daily_limit_cents"`
	ReserveFloorCents int                     `json:"reserve_floor_cents"`
	AgentCosts        config.BudgetAgentCosts `json:"agent_costs"`
}

type WebSettingsUpdate struct {
	MaxWorkers              int                   `json:"max_workers" doc:"Changed values must be at least 1."`
	JobTimeoutMinutes       int                   `json:"job_timeout_minutes" doc:"Changed values must be between 1 and 153722867 minutes. An existing value outside that range can be left unchanged."`
	PromptRetentionDays     int                   `json:"prompt_retention_days" doc:"Days to keep prompts; zero keeps them forever."`
	JobLogRetentionDays     int                   `json:"job_log_retention_days" doc:"Days to keep job logs; zero keeps them forever."`
	Budget                  WebBudgetSettings     `json:"budget"`
	Revision                string                `json:"revision"`
	Overrides               []WebSettingsOverride `json:"overrides"`
	Review                  WebWorkflowSettings   `json:"review"`
	Fix                     WebWorkflowSettings   `json:"fix"`
	Analysis                WebWorkflowSettings   `json:"analysis"`
	Backup                  WebBackupSettings     `json:"backup"`
	ReviewGuidelines        string                `json:"review_guidelines"`
	ExcludePatterns         []string              `json:"exclude_patterns"`
	ReviewMinSeverity       string                `json:"review_min_severity"`
	AutoClosePassingReviews bool                  `json:"auto_close_passing_reviews"`
}

type WebSettingsOverride struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
}

type WebSettingsAgent struct {
	Name         string `json:"name"`
	Available    bool   `json:"available"`
	SignInNeeded bool   `json:"sign_in_needed,omitempty"`
}

type WebSettings struct {
	WebSettingsUpdate
	Agents                      []WebSettingsAgent  `json:"agents"`
	DefaultAgent                string              `json:"default_agent"`
	PinnedMaxWorkers            int                 `json:"pinned_max_workers"`
	ModelSuggestions            map[string][]string `json:"model_suggestions,omitempty" doc:"Suggested model IDs by agent from its catalog or RoboRev settings and job history, supplied for local sessions."`
	InheritedAnalysisModelAgent string              `json:"inherited_analysis_model_agent,omitempty" doc:"Agent for a shared analysis model when Analysis uses Default."`
	AnalysisModelOverrideAgents []string            `json:"analysis_model_override_agents,omitempty" doc:"Agents pinned by analysis types that use the shared analysis model."`
}

type WebSettingsInput struct {
	Body WebSettingsUpdate
}
type WebSettingsOutput struct{ Body WebSettings }

func webSettingsUpdateFromConfig(cfg *config.Config) WebSettingsUpdate {
	costs := canonicalBudgetCosts(cfg.Budget.AgentCosts)
	update := WebSettingsUpdate{
		MaxWorkers: cfg.MaxWorkers, JobTimeoutMinutes: cfg.JobTimeoutMinutes,
		PromptRetentionDays: max(cfg.PromptRetentionDays, 0), JobLogRetentionDays: max(cfg.JobLogRetentionDays, 0),
		Budget:                  WebBudgetSettings{cfg.Budget.Enabled, cfg.Budget.DailyLimitCents, cfg.Budget.ReserveFloorCents, costs},
		Overrides:               webSettingsOverrides(cfg),
		Review:                  WebWorkflowSettings{cfg.ReviewAgent, cfg.ReviewModel, cfg.ReviewReasoning},
		Fix:                     WebWorkflowSettings{cfg.FixAgent, cfg.FixModel, cfg.FixReasoning},
		Analysis:                WebWorkflowSettings{cfg.AnalyzeAgent, cfg.AnalyzeModel, cfg.AnalyzeReasoning},
		Backup:                  WebBackupSettings{cfg.DefaultBackupAgent, cfg.DefaultBackupModel},
		ReviewGuidelines:        cfg.ReviewGuidelines,
		ExcludePatterns:         append([]string{}, cfg.ExcludePatterns...),
		ReviewMinSeverity:       cfg.ReviewMinSeverity,
		AutoClosePassingReviews: cfg.AutoClosePassingReviews,
	}
	// The serialized settings determine the revision.
	data, _ := json.Marshal(struct {
		WebSettingsUpdate
		DefaultAgent string `json:"default_agent"`
	}{update, strings.TrimSpace(cfg.DefaultAgent)})
	update.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return update
}

func canonicalBudgetCosts(costs config.BudgetAgentCosts) config.BudgetAgentCosts {
	result := make(config.BudgetAgentCosts, len(costs))
	for name, cost := range costs {
		result[agentname.Canonical(name)] = cost
	}
	return result
}

func webSettingsFromConfig(cfg *config.Config) WebSettings {
	settings := WebSettings{
		WebSettingsUpdate: webSettingsUpdateFromConfig(cfg),
		Agents:            []WebSettingsAgent{},
		DefaultAgent:      strings.TrimSpace(cfg.DefaultAgent),
	}
	for _, diagnosis := range agent.DiagnoseAll(nil, cfg) {
		settings.Agents = append(settings.Agents, WebSettingsAgent{diagnosis.Name, diagnosis.Available, diagnosis.SignInNeeded})
	}
	return settings
}

func (s *Server) humaGetWebSettings(ctx context.Context, _ *struct{}) (*WebSettingsOutput, error) {
	s.settingsMu.Lock()
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.ConfigPath)
	s.settingsMu.Unlock()
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	return &WebSettingsOutput{Body: s.webSettingsWithSuggestions(ctx, cfg)}, nil
}

func (s *Server) humaPutWebSettings(ctx context.Context, input *WebSettingsInput) (*WebSettingsOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	cfg, err := s.saveWebSettings(input.Body)
	if err != nil {
		return nil, err
	}
	return &WebSettingsOutput{Body: s.webSettingsWithSuggestions(ctx, cfg)}, nil
}

func (s *Server) saveWebSettings(update WebSettingsUpdate) (*config.Config, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.ConfigPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	if update.Revision != webSettingsUpdateFromConfig(cfg).Revision {
		return nil, huma.Error409Conflict("Settings changed since you opened this page. Reload to see the latest values.")
	}
	if s.configWatcher.PinnedMaxWorkers > 0 && update.MaxWorkers != cfg.MaxWorkers {
		return nil, huma.Error400BadRequest("The worker count is set by the startup option.")
	}
	fields, err := applyWebSettings(cfg, update)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	if err := config.UpdateGlobalFields(s.configWatcher.ConfigPath, fields); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("save settings: %v", err))
	}
	if err := s.configWatcher.ReloadConfig(); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("settings saved but could not be applied: %v", err))
	}
	cfg, err = config.LoadGlobalClientFrom(s.configWatcher.ConfigPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	return cfg, nil
}

func webSettingsOverrides(cfg *config.Config) []WebSettingsOverride {
	result := []WebSettingsOverride{}
	value := reflect.ValueOf(cfg).Elem()
	for _, workflow := range []string{"review", "fix"} {
		workflowLabel := "Reviews"
		if workflow == "fix" {
			workflowLabel = "Fixes"
		}
		for _, kind := range []string{"agent", "model"} {
			for _, level := range []string{"fast", "low", "standard", "medium", "thorough", "high", "xhigh", "maximum", "max"} {
				key := workflow + "_" + kind + "_" + level
				field, _ := config.FindFieldByTOMLKey(value, key)
				if field.String() != "" {
					levelLabel := strings.ToUpper(level[:1]) + level[1:]
					if level == "xhigh" {
						levelLabel = "Extra high"
					}
					result = append(result, WebSettingsOverride{key, workflowLabel + " · " + levelLabel + " reasoning " + kind, field.String()})
				}
			}
			key := workflow + "_backup_" + kind
			field, _ := config.FindFieldByTOMLKey(value, key)
			if field.String() != "" {
				result = append(result, WebSettingsOverride{key, workflowLabel + " backup " + kind, field.String()})
			}
		}
	}
	return result
}

func applyWebSettings(cfg *config.Config, update WebSettingsUpdate) (map[string]any, error) {
	if update.MaxWorkers != cfg.MaxWorkers && update.MaxWorkers < 1 {
		return nil, fmt.Errorf("reviews at once must be at least 1")
	}
	if update.JobTimeoutMinutes != cfg.JobTimeoutMinutes {
		const maxMinutes = int(math.MaxInt64 / int64(time.Minute))
		if update.JobTimeoutMinutes < 1 || update.JobTimeoutMinutes > maxMinutes {
			return nil, fmt.Errorf("job timeout must be between 1 and %d minutes", maxMinutes)
		}
	}
	if update.PromptRetentionDays < 0 || update.JobLogRetentionDays < 0 {
		return nil, fmt.Errorf("retention days cannot be negative")
	}
	fields := map[string]any{
		"max_workers": update.MaxWorkers, "job_timeout_minutes": update.JobTimeoutMinutes,
		"prompt_retention_days": update.PromptRetentionDays, "job_log_retention_days": update.JobLogRetentionDays,
		"review_agent": update.Review.Agent, "review_model": update.Review.Model, "review_reasoning": update.Review.Reasoning,
		"fix_agent": update.Fix.Agent, "fix_model": update.Fix.Model, "fix_reasoning": update.Fix.Reasoning,
		"analyze_agent": update.Analysis.Agent, "analyze_model": update.Analysis.Model, "analyze_reasoning": update.Analysis.Reasoning,
		"default_backup_agent": update.Backup.Agent, "default_backup_model": update.Backup.Model,
		"review_guidelines": update.ReviewGuidelines, "review_min_severity": update.ReviewMinSeverity,
		"auto_close_passing_reviews": update.AutoClosePassingReviews,
	}
	patterns := []string{}
	for _, pattern := range update.ExcludePatterns {
		if pattern = strings.TrimSpace(pattern); pattern != "" && !slices.Contains(patterns, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	fields["exclude_patterns"] = patterns
	current := webSettingsOverrides(cfg)
	seen := make(map[string]bool)
	for _, override := range update.Overrides {
		if seen[override.Key] || !slices.Contains(current, override) {
			return nil, fmt.Errorf("invalid settings override %q", override.Key)
		}
		seen[override.Key] = true
	}
	for _, override := range current {
		if !slices.Contains(update.Overrides, override) {
			fields[override.Key] = ""
		}
	}
	value := reflect.ValueOf(cfg).Elem()
	for key, v := range fields {
		field, err := config.FindFieldByTOMLKey(value, key)
		if err != nil {
			return nil, err
		}
		if (key == "prompt_retention_days" || key == "job_log_retention_days") && field.Int() <= 0 && v.(int) == 0 || key == "exclude_patterns" && slices.Equal(field.Interface().([]string), v.([]string)) || reflect.DeepEqual(field.Interface(), v) {
			delete(fields, key)
			continue
		}
		field.Set(reflect.ValueOf(v))
	}
	budget := config.BudgetConfig(update.Budget)
	if err := budget.Validate(); err != nil {
		return nil, err
	}
	if cfg.Budget.Enabled != budget.Enabled || cfg.Budget.DailyLimitCents != budget.DailyLimitCents || cfg.Budget.ReserveFloorCents != budget.ReserveFloorCents || !maps.Equal(canonicalBudgetCosts(cfg.Budget.AgentCosts), canonicalBudgetCosts(budget.AgentCosts)) {
		fields["budget"] = budget
		cfg.Budget = budget
	}
	if err := cfg.ValidateForDaemon(); err != nil {
		return nil, err
	}
	for _, override := range current {
		if !seen[override.Key] {
			fields[override.Key] = nil
		}
	}
	return fields, nil
}
