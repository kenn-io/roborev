package daemon

import (
	"context"
	"log"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
)

func (s *Server) webSettingsWithSuggestions(ctx context.Context, cfg *config.Config) WebSettings {
	settings := webSettingsFromConfig(cfg)
	settings.PinnedMaxWorkers = s.configWatcher.pinnedMaxWorkers
	principal, ok := BrowserPrincipalFromContext(ctx)
	if ok && principal.Local {
		history, err := s.db.ListCompletedJobModels(ctx)
		if err != nil {
			log.Printf("load settings model suggestions: %v", err)
		}
		settings.ModelSuggestions = webModelSuggestions(cfg, history)
		if catalog, ok := agent.CodexModelCatalog(ctx, cfg); ok {
			delete(settings.ModelSuggestions, "codex")
			if len(catalog) > 0 {
				settings.ModelSuggestions["codex"] = catalog
			}
		}
		inherited := *cfg
		inherited.AnalyzeAgent = ""
		settings.InheritedAnalysisModelAgent = commonWebAnalysisAgent(&inherited)
		settings.AnalysisModelOverrideAgents = webAnalysisModelOverrideAgents(cfg)
	}
	return settings
}

func webModelSuggestions(cfg *config.Config, history []storage.CompletedJobModel) map[string][]string {
	models := make(map[string][]string)
	add := func(name, model string) {
		name, model = agentname.Canonical(name), strings.TrimSpace(model)
		if name != "" && model != "" {
			models[name] = append(models[name], model)
		}
	}
	for _, previous := range history {
		model := previous.Model
		if synthesisAgentIsBackup(previous.Agent, previous.ConfiguredAgent, previous.BackupAgent) {
			model = previous.BackupModel
		}
		add(previous.Agent, model)
	}
	add(config.ResolveAgentFromConfig("", nil, cfg), cfg.DefaultModel)
	add(cfg.DefaultBackupAgent, cfg.DefaultBackupModel)
	classifier := strings.TrimSpace(cfg.ClassifyAgent)
	if classifier == "" {
		classifier = config.DefaultClassifyAgent
	}
	add(classifier, cfg.ClassifyModel)
	add(cfg.ClassifyBackupAgent, cfg.ClassifyBackupModel)
	levels := append([]string{""}, agent.ReasoningLevels()...)
	for _, workflow := range []string{"review", "fix", "refine", "security", "design", config.ReviewTypeLookahead, config.ReviewTypeTestValue} {
		for _, level := range levels {
			model := config.ResolveWorkflowModelFromConfig(nil, cfg, workflow, level)
			add(config.ResolveAgentForWorkflowFromConfig("", nil, cfg, workflow, level), model)
		}
		add(config.ResolveBackupAgentForWorkflowFromConfig(nil, cfg, workflow),
			config.ResolveWorkflowScopedBackupModelFromConfig(nil, cfg, workflow))
	}
	for name, spec := range cfg.Review.Types {
		if reasoning, err := config.ResolveReviewReasoningForTypeFromConfig("", nil, cfg, name); err == nil {
			add(config.ResolveAgentForWorkflowFromConfig("", nil, cfg, name, reasoning), spec.Model)
		}
	}
	for _, typ := range analyze.AllTypes {
		spec := cfg.Analyze[typ.Name]
		if spec.Model != "" {
			resolved, err := config.ResolveAnalyzeConfigFromConfig("", "", "", nil, cfg, typ.Name, analyze.Workflow(typ.Name), "")
			if err == nil {
				add(resolved.Agent, spec.Model)
			}
		}
	}
	add(commonWebAnalysisAgent(cfg), cfg.AnalyzeModel)
	for _, member := range cfg.Review.Subagents {
		add(member.Agent, member.Model)
		for _, target := range member.Fallbacks {
			add(target.Agent, target.Model)
		}
	}
	for name, panel := range cfg.Review.Panels {
		members, synthesis, err := config.ResolveCIPanel(name, nil, cfg)
		if err != nil {
			continue
		}
		for _, member := range members {
			if member.ModelExplicit {
				add(member.Agent, member.Model)
			}
		}
		add(synthesis.Agent, panel.SynthesisModel)
		add(synthesis.BackupAgent, synthesis.BackupModel)
		for _, target := range synthesis.Fallbacks {
			add(target.Agent, target.Model)
		}
	}
	for name, acp := range cfg.ACP {
		add(agentname.ACPPrefix+name, acp.Model)
	}
	if config.ResolveCIPanelName(nil, cfg) == "" {
		if cfg.CI.Model != "" {
			for _, entry := range config.ResolveCIReviewMatrix(nil, nil, cfg) {
				reasoning := ciReasoning(nil, cfg)
				if resolved, err := config.ResolveCIMatrixMemberReasoning(nil, cfg, entry.ReviewType); err == nil {
					reasoning = resolved
				}
				workflow := config.WorkflowForReviewType(entry.ReviewType)
				add(config.ResolveAgentForWorkflowFromConfig(entry.Agent, nil, cfg, workflow, reasoning), cfg.CI.Model)
			}
		}
		if model := config.ResolveCISynthesisModel("", cfg); model != "" {
			if synthesis, err := config.ResolveCISynthesis(ciReasoning(nil, cfg), nil, cfg); err == nil {
				add(synthesis.Agent, model)
			}
		}
	}
	for name, choices := range models {
		slices.Sort(choices)
		models[name] = slices.Compact(choices)
	}
	return models
}

func webAnalysisModelOverrideAgents(cfg *config.Config) []string {
	var agents []string
	for _, typ := range analyze.AllTypes {
		spec := cfg.Analyze[typ.Name]
		if name := agentname.Canonical(spec.Agent); name != "" && strings.TrimSpace(spec.Model) == "" {
			agents = append(agents, name)
		}
	}
	slices.Sort(agents)
	return slices.Compact(agents)
}

// A shared analysis model applies to types without their own model, including
// requests with an explicit reasoning level. Suggest models only when one
// agent covers all of those routes.
func commonWebAnalysisAgent(cfg *config.Config) string {
	var common string
	levels := append([]string{""}, agent.ReasoningLevels()...)
	for _, typ := range analyze.AllTypes {
		if strings.TrimSpace(cfg.Analyze[typ.Name].Model) != "" {
			continue
		}
		for _, level := range levels {
			resolved, err := config.ResolveAnalyzeConfigFromConfig("", "", level, nil, cfg, typ.Name, analyze.Workflow(typ.Name), "")
			if err != nil {
				return ""
			}
			name := agentname.Canonical(resolved.Agent)
			if common != "" && common != name {
				return ""
			}
			common = name
		}
	}
	return common
}
