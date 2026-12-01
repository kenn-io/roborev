package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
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
	Revision                string              `json:"revision"`
	Review                  WebWorkflowSettings `json:"review"`
	Fix                     WebWorkflowSettings `json:"fix"`
	Analysis                WebWorkflowSettings `json:"analysis"`
	Backup                  WebBackupSettings   `json:"backup"`
	ReviewGuidelines        string              `json:"review_guidelines"`
	ExcludePatterns         []string            `json:"exclude_patterns"`
	ReviewMinSeverity       string              `json:"review_min_severity"`
	AutoClosePassingReviews bool                `json:"auto_close_passing_reviews"`
}

type WebSettingsAgent struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

type WebSettings struct {
	WebSettingsUpdate
	Agents       []WebSettingsAgent `json:"agents"`
	DefaultAgent string             `json:"default_agent"`
	DefaultModel string             `json:"default_model"`
}

type WebSettingsInput struct{ Body WebSettingsUpdate }
type WebSettingsOutput struct{ Body WebSettings }

func webSettingsFromConfig(cfg *config.Config) WebSettings {
	settings := WebSettings{
		WebSettingsUpdate: WebSettingsUpdate{
			Review:                  WebWorkflowSettings{cfg.ReviewAgent, cfg.ReviewModel, cfg.ReviewReasoning},
			Fix:                     WebWorkflowSettings{cfg.FixAgent, cfg.FixModel, cfg.FixReasoning},
			Analysis:                WebWorkflowSettings{cfg.AnalyzeAgent, cfg.AnalyzeModel, cfg.AnalyzeReasoning},
			Backup:                  WebBackupSettings{cfg.DefaultBackupAgent, cfg.DefaultBackupModel},
			ReviewGuidelines:        cfg.ReviewGuidelines,
			ExcludePatterns:         append([]string{}, cfg.ExcludePatterns...),
			ReviewMinSeverity:       cfg.ReviewMinSeverity,
			AutoClosePassingReviews: cfg.AutoClosePassingReviews,
		},
		Agents: []WebSettingsAgent{}, DefaultAgent: cfg.DefaultAgent, DefaultModel: cfg.DefaultModel,
	}
	if settings.DefaultAgent == "" {
		settings.DefaultAgent = "codex"
	}
	for _, diagnosis := range agent.DiagnoseAll(nil, cfg) {
		settings.Agents = append(settings.Agents, WebSettingsAgent{diagnosis.Name, diagnosis.Available})
	}
	return settings
}

func settingsRevision(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (s *Server) humaGetWebSettings(_ context.Context, _ *struct{}) (*WebSettingsOutput, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	revision, err := settingsRevision(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	settings := webSettingsFromConfig(cfg)
	settings.Revision = revision
	return &WebSettingsOutput{Body: settings}, nil
}

func (s *Server) humaPutWebSettings(ctx context.Context, input *WebSettingsInput) (*WebSettingsOutput, error) {
	principal, found := BrowserPrincipalFromContext(ctx)
	if !found || !principal.Local {
		return nil, huma.Error403Forbidden("settings can only be changed from this computer")
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	revision, err := settingsRevision(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	if input.Body.Revision != revision {
		return nil, huma.Error409Conflict("Settings changed since you opened this page. Reload to see the latest values.")
	}
	cfg, err := config.LoadGlobalClientFrom(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	update := input.Body
	cfg.ReviewAgent, cfg.ReviewModel, cfg.ReviewReasoning = update.Review.Agent, update.Review.Model, update.Review.Reasoning
	cfg.FixAgent, cfg.FixModel, cfg.FixReasoning = update.Fix.Agent, update.Fix.Model, update.Fix.Reasoning
	cfg.AnalyzeAgent, cfg.AnalyzeModel, cfg.AnalyzeReasoning = update.Analysis.Agent, update.Analysis.Model, update.Analysis.Reasoning
	cfg.DefaultBackupAgent, cfg.DefaultBackupModel = update.Backup.Agent, update.Backup.Model
	cfg.ReviewGuidelines, cfg.ReviewMinSeverity = update.ReviewGuidelines, update.ReviewMinSeverity
	cfg.AutoClosePassingReviews = update.AutoClosePassingReviews
	cfg.ExcludePatterns = nil
	for _, pattern := range update.ExcludePatterns {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			cfg.ExcludePatterns = append(cfg.ExcludePatterns, pattern)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	if err := config.SaveGlobalTo(s.configWatcher.configPath, cfg); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("save settings: %v", err))
	}
	if err := s.configWatcher.reloadConfig(); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("settings saved but could not be applied: %v", err))
	}
	settings := webSettingsFromConfig(s.configWatcher.Config())
	settings.Revision, err = settingsRevision(s.configWatcher.configPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load settings: %v", err))
	}
	return &WebSettingsOutput{Body: settings}, nil
}
