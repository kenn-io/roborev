package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/agent"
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

type WebSettingsUpdate struct {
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
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

type WebSettings struct {
	WebSettingsUpdate
	Agents []WebSettingsAgent `json:"agents"`
}

type WebSettingsInput struct {
	Body WebSettingsUpdate
}
type WebSettingsOutput struct{ Body WebSettings }

func webSettingsUpdateFromConfig(cfg *config.Config) WebSettingsUpdate {
	update := WebSettingsUpdate{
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
	// This value contains only strings, a bool, and a string slice.
	data, _ := json.Marshal(update)
	update.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return update
}

func webSettingsFromConfig(cfg *config.Config) WebSettings {
	settings := WebSettings{
		WebSettingsUpdate: webSettingsUpdateFromConfig(cfg),
		Agents:            []WebSettingsAgent{},
	}
	for _, diagnosis := range agent.DiagnoseAll(nil, cfg) {
		settings.Agents = append(settings.Agents, WebSettingsAgent{diagnosis.Name, diagnosis.Available})
	}
	return settings
}

func (s *Server) humaGetWebSettings(_ context.Context, _ *struct{}) (*WebSettingsOutput, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	settings := webSettingsFromConfig(cfg)
	return &WebSettingsOutput{Body: settings}, nil
}

func (s *Server) humaPutWebSettings(ctx context.Context, input *WebSettingsInput) (*WebSettingsOutput, error) {
	principal, found := BrowserPrincipalFromContext(ctx)
	if !found || !principal.Local {
		return nil, huma.Error403Forbidden("settings can only be changed from this computer")
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	if input.Body.Revision != webSettingsUpdateFromConfig(cfg).Revision {
		return nil, huma.Error409Conflict("Settings changed since you opened this page. Reload to see the latest values.")
	}
	fields, err := applyWebSettings(cfg, input.Body)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	if err := config.UpdateGlobalFields(s.configWatcher.configPath, fields); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("save settings: %v", err))
	}
	if err := s.configWatcher.reloadConfig(); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("settings saved but could not be applied: %v", err))
	}
	settings := webSettingsFromConfig(s.configWatcher.Config())
	return &WebSettingsOutput{Body: settings}, nil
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
	fields := map[string]any{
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
		if key == "exclude_patterns" && slices.Equal(field.Interface().([]string), v.([]string)) || reflect.DeepEqual(field.Interface(), v) {
			delete(fields, key)
			continue
		}
		field.Set(reflect.ValueOf(v))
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
