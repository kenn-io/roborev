// Subagent review panel configuration and resolution.

package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/agentname"
)

// FallbackTarget names an ordered failover target for a panel member or
// synthesis job. Empty fields inherit no defaults from the primary target;
// each entry specifies its own concrete agent, optional provider, and model.
type FallbackTarget struct {
	Agent    string `toml:"agent" json:"agent"`
	Model    string `toml:"model" json:"model,omitempty"`
	Provider string `toml:"provider" json:"provider,omitempty"`
}

// SubagentSpec is a named reviewer spec referenced by panels. Empty scalar
// fields fall back to the existing workflow resolution at resolve time, so a
// subagent may omit model/reasoning and inherit the workflow default.
type SubagentSpec struct {
	Agent        string `toml:"agent"`
	Model        string `toml:"model"`
	Provider     string `toml:"provider"`
	Reasoning    string `toml:"reasoning"`
	ReviewType   string `toml:"review_type"`
	Instructions string `toml:"instructions"`
	AllowFailure bool   `toml:"allow_failure"`
	// NonVoting runs the member and stores its review for inspection but
	// keeps it out of synthesis and the panel verdict. Use it to trial a new
	// agent or model without letting it influence the authoritative result.
	NonVoting bool   `toml:"non_voting"`
	Timeout   string `toml:"timeout"`
	// Tools, when set, replaces the review type's tool policy as a whole.
	Tools     *ReviewToolPolicy `toml:"tools"`
	Fallbacks []FallbackTarget  `toml:"fallbacks,omitempty"`
}

// PanelSpec is a named set of subagent members plus an optional synthesis
// agent/model/reasoning. Synthesis falls back to the fix-workflow resolution
// when unset.
// The synthesis backup agent/model are an explicit opt-in: they pass straight
// through to the synthesis job's stored failover backup, with no resolution or
// fallback.
type PanelSpec struct {
	Members              []string `toml:"members"`
	SynthesisAgent       string   `toml:"synthesis_agent"`
	SynthesisModel       string   `toml:"synthesis_model"`
	SynthesisReasoning   string   `toml:"synthesis_reasoning"`
	SynthesisBackupAgent string   `toml:"synthesis_backup_agent"`
	SynthesisBackupModel string   `toml:"synthesis_backup_model"`
	// SynthesisInstructions extends the synthesis prompt. When set, the
	// synthesis agent may read the repository with its read-only tools to
	// follow them; when empty, synthesis only merges the member reviews.
	SynthesisInstructions string           `toml:"synthesis_instructions"`
	SynthesisFallbacks    []FallbackTarget `toml:"synthesis_fallbacks,omitempty"`
}

// ReviewConfig holds the [review] table: panel selection defaults plus the
// named subagent and panel maps. Present on both Config (global) and
// RepoConfig (per-repo). ResolveReviewSettings handles binary evidence.
type ReviewConfig struct {
	BinaryEvidence *bool                     `toml:"binary_evidence" comment:"Save committed changed binary files for built-in reviews to read."`
	DefaultPanel   string                    `toml:"default_panel"`
	HookPanel      string                    `toml:"hook_review_panel"`
	Types          map[string]ReviewTypeSpec `toml:"types"`
	Subagents      map[string]SubagentSpec   `toml:"subagents"`
	Panels         map[string]PanelSpec      `toml:"panels"`
}

// MergeReviewConfig returns the effective review config: the subagent and
// panel maps are the union of global and repo with repo keys overriding global
// keys; DefaultPanel and HookPanel are repo-over-global. Inputs are not mutated.
func MergeReviewConfig(repo, global ReviewConfig) ReviewConfig {
	merged := ReviewConfig{
		DefaultPanel: resolve("", repo.DefaultPanel, global.DefaultPanel),
		HookPanel:    resolve("", repo.HookPanel, global.HookPanel),
		Types:        make(map[string]ReviewTypeSpec, len(global.Types)+len(repo.Types)),
		Subagents:    make(map[string]SubagentSpec, len(global.Subagents)+len(repo.Subagents)),
		Panels:       make(map[string]PanelSpec, len(global.Panels)+len(repo.Panels)),
	}
	for name, spec := range global.Types {
		merged.Types[name] = spec.Clone()
	}
	for name, spec := range repo.Types {
		merged.Types[name] = spec.Clone()
	}
	maps.Copy(merged.Subagents, global.Subagents)
	maps.Copy(merged.Subagents, repo.Subagents)
	maps.Copy(merged.Panels, global.Panels)
	maps.Copy(merged.Panels, repo.Panels)
	return merged
}

// MergeReviewConfigFromConfig preserves explicit empty panel selections from
// a selected experiment while retaining the normal map and base precedence.
func MergeReviewConfigFromConfig(repoCfg *RepoConfig, globalCfg *Config) ReviewConfig {
	var repo, global ReviewConfig
	if repoCfg != nil {
		repo = repoCfg.Review
	}
	if globalCfg != nil {
		global = globalCfg.Review
	}
	merged := MergeReviewConfig(repo, global)
	if value, ok := experimentOverlayString(repoCfg, "review", "default_panel"); ok {
		merged.DefaultPanel = value
	}
	if value, ok := experimentOverlayString(repoCfg, "review", "hook_review_panel"); ok {
		merged.HookPanel = value
	}
	return merged
}

// Validate reports semantic and cross-reference problems in the review config.
// It aggregates all problems in deterministic name order rather than failing
// on the first, and returns nil when clean.
func (rc ReviewConfig) Validate() error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(rc.Subagents)) {
		spec := rc.Subagents[name]
		if _, err := canonicalMemberReviewType(
			spec.ReviewType, &RepoConfig{Review: rc}, nil,
		); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q: %w", name, err))
		}
		if _, err := NormalizeReasoning(spec.Reasoning); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q: %w", name, err))
		}
		if err := validateSubagentTimeout(spec.Timeout); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q: %w", name, err))
		}
		if err := validateFallbacks(spec.Fallbacks); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q fallbacks: %w", name, err))
		}
		if err := ValidateModelSpec(spec.Agent, spec.Model); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q: %w", name, err))
		}
		for _, fb := range spec.Fallbacks {
			if err := ValidateModelSpec(fb.Agent, fb.Model); err != nil {
				errs = append(errs, fmt.Errorf("subagent %q fallback: %w", name, err))
			}
		}
		if _, err := CanonicalReviewToolPolicy(spec.Tools); err != nil {
			errs = append(errs, fmt.Errorf("subagent %q: %w", name, err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rc.Panels)) {
		panel := rc.Panels[name]
		if len(panel.Members) == 0 {
			errs = append(errs, fmt.Errorf("panel %q has no members", name))
			continue
		}
		for _, member := range panel.Members {
			if _, ok := rc.Subagents[member]; !ok {
				errs = append(errs, fmt.Errorf("panel %q references undefined subagent %q", name, member))
			}
		}
		if err := rc.checkVotingMember(name, panel); err != nil {
			errs = append(errs, err)
		}
		if err := validateFallbacks(panel.SynthesisFallbacks); err != nil {
			errs = append(errs, fmt.Errorf("panel %q synthesis_fallbacks: %w", name, err))
		}
		if err := ValidateModelSpec(panel.SynthesisAgent, panel.SynthesisModel); err != nil {
			errs = append(errs, fmt.Errorf("panel %q synthesis_model: %w", name, err))
		}
		if err := ValidateModelSpec(panel.SynthesisBackupAgent, panel.SynthesisBackupModel); err != nil {
			errs = append(errs, fmt.Errorf("panel %q synthesis_backup_model: %w", name, err))
		}
		for _, fb := range panel.SynthesisFallbacks {
			if err := ValidateModelSpec(fb.Agent, fb.Model); err != nil {
				errs = append(errs, fmt.Errorf("panel %q synthesis_fallbacks: %w", name, err))
			}
		}
		if _, err := NormalizeReasoning(panel.SynthesisReasoning); err != nil {
			errs = append(errs, fmt.Errorf("panel %q synthesis_reasoning: %w", name, err))
		}
	}
	errs = append(errs, rc.checkPanelRef("default_panel", rc.DefaultPanel))
	errs = append(errs, rc.checkPanelRef("hook_review_panel", rc.HookPanel))
	return errors.Join(errs...)
}

// checkVotingMember returns an error when every defined member of panel is
// non_voting: such a panel could never produce a synthesized verdict. Undefined
// members are reported separately and do not count either way.
func (rc ReviewConfig) checkVotingMember(name string, panel PanelSpec) error {
	for _, member := range panel.Members {
		if spec, ok := rc.Subagents[member]; ok && !spec.NonVoting {
			return nil
		}
	}
	return fmt.Errorf("panel %q has no voting members", name)
}

// checkPanelRef returns an error if name is non-empty but is not a defined
// panel, else nil. key is the config key (e.g. "default_panel") named in the
// message so the user sees the TOML field they wrote.
func (rc ReviewConfig) checkPanelRef(key, name string) error {
	if name == "" {
		return nil
	}
	if _, ok := rc.Panels[name]; !ok {
		return fmt.Errorf("%s %q is not a defined panel", key, name)
	}
	return nil
}

// PanelNone is the reserved --panel value that forces a single-agent review,
// overriding any default_panel/hook_review_panel in any context.
const PanelNone = "none"

// SelectPanelName routes a panel request by provenance and returns the panel
// name to run; "" means a single-agent review (no panel). Precedence, highest
// first:
//
//  1. requested == PanelNone ("none") -> "" (force single-agent in any context).
//  2. any other non-empty requested -> requested (explicit --panel wins).
//  3. source == "" (foreground) -> merged.DefaultPanel.
//  4. source != "" (automatic, e.g. "post_commit") -> merged.HookPanel
//     (DefaultPanel is never consulted).
//
// A returned non-empty name is not guaranteed to be a defined panel; ResolvePanel
// reports an unknown name as a hard error.
func SelectPanelName(requested, source string, merged ReviewConfig) string {
	// Cases are precedence-ordered; PanelNone must precede the generic non-empty
	// case so "none" forces single-agent instead of passing through as a name.
	switch {
	case requested == PanelNone:
		return ""
	case requested != "":
		return requested
	case source == "":
		return merged.DefaultPanel
	default:
		return merged.HookPanel
	}
}

// ResolvedMember is a fully-resolved panel member. It is the value serialized
// into the review_jobs.panel_member_config_json column for reproducibility.
type ResolvedMember struct {
	ReviewSettings
	Name          string           `json:"name"`
	Index         int              `json:"index"`
	Agent         string           `json:"agent"`
	AgentExplicit bool             `json:"agent_explicit,omitempty"`
	Model         string           `json:"model"`
	ModelExplicit bool             `json:"model_explicit,omitempty"` // Set by a member model or project panel override.
	Provider      string           `json:"provider"`
	Reasoning     string           `json:"reasoning"`
	ReviewType    string           `json:"review_type"`
	Instructions  string           `json:"instructions"`
	AllowFailure  bool             `json:"allow_failure,omitempty"`
	NonVoting     bool             `json:"-"` // stored in the review_jobs.non_voting column, not the snapshot
	Timeout       string           `json:"timeout,omitempty"`
	BackupAgent   string           `json:"backup_agent,omitempty"`
	BackupModel   string           `json:"backup_model,omitempty"`
	Fallbacks     []FallbackTarget `json:"fallbacks,omitempty"`
}

// SynthesisSpec is the resolved agent/model/reasoning for a panel's synthesis
// job. BackupAgent/BackupModel are the explicit synthesis failover backup,
// passed through verbatim from the panel spec (no resolution or fallback), as
// are the panel's synthesis Instructions.
type SynthesisSpec struct {
	Agent        string           `json:"agent"`
	Model        string           `json:"model"`
	Reasoning    string           `json:"reasoning"`
	BackupAgent  string           `json:"backup_agent"`
	BackupModel  string           `json:"backup_model"`
	Instructions string           `json:"instructions,omitempty"`
	Fallbacks    []FallbackTarget `json:"fallbacks,omitempty"`
}

// ResolveCIPanel resolves a named panel from the passed configs only, never
// reading the working tree. It is a hard error if the panel is undefined, has
// no members, references an undefined subagent, has no voting members, or a
// member has an invalid review_type/reasoning.
func ResolveCIPanel(
	panelName string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) ([]ResolvedMember, SynthesisSpec, error) {
	merged := MergeReviewConfigFromConfig(repoCfg, globalCfg)

	panel, ok := merged.Panels[panelName]
	if !ok {
		return nil, SynthesisSpec{}, fmt.Errorf("panel %q is not defined", panelName)
	}
	if len(panel.Members) == 0 {
		return nil, SynthesisSpec{}, fmt.Errorf("panel %q has no members", panelName)
	}
	if err := validateFallbacks(panel.SynthesisFallbacks); err != nil {
		return nil, SynthesisSpec{}, fmt.Errorf("panel %q synthesis_fallbacks: %w", panelName, err)
	}
	members := make([]ResolvedMember, 0, len(panel.Members))
	for i, name := range panel.Members {
		spec, ok := merged.Subagents[name]
		if !ok {
			return nil, SynthesisSpec{}, fmt.Errorf("panel %q references undefined subagent %q", panelName, name)
		}
		if err := validateFallbacks(spec.Fallbacks); err != nil {
			return nil, SynthesisSpec{}, fmt.Errorf("subagent %q fallbacks: %w", name, err)
		}
		member, err := resolveMemberFromConfig(name, i, spec, repoCfg, globalCfg)
		if err != nil {
			return nil, SynthesisSpec{}, err
		}
		members = append(members, member)
	}
	if !hasVotingMember(members) {
		return nil, SynthesisSpec{}, fmt.Errorf("panel %q has no voting members", panelName)
	}
	synth, err := resolveSynthesisFromConfig(panel, repoCfg, globalCfg)
	if err != nil {
		return nil, SynthesisSpec{}, err
	}
	return members, synth, nil
}

// hasVotingMember reports whether at least one resolved member takes part in
// synthesis and the panel verdict.
func hasVotingMember(members []ResolvedMember) bool {
	return slices.ContainsFunc(members, func(m ResolvedMember) bool { return !m.NonVoting })
}

// ResolveCISynthesis resolves the synthesis spec for the implicit-panel
// (agents x review_types matrix) CI path, where no named [review.panels.X]
// supplies synthesis settings. It resolves the synthesis agent/model from the
// [ci] synthesis config when present, otherwise from the fix workflow off the
// passed default-branch config (F1), then overrides the reasoning to the supplied
// CI reasoning so synthesis runs at the same level as the member reviews.
func ResolveCISynthesis(
	ciReasoning string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (SynthesisSpec, error) {
	panel := PanelSpec{}
	if globalCfg != nil {
		panel.SynthesisAgent = globalCfg.CI.SynthesisAgent
		panel.SynthesisModel = ResolveCISynthesisModel("", globalCfg)
		panel.SynthesisBackupAgent = globalCfg.CI.SynthesisBackupAgent
	}
	synth, err := resolveSynthesisFromConfig(panel, repoCfg, globalCfg)
	if err != nil {
		return SynthesisSpec{}, err
	}
	if globalCfg.ProjectSynthesisReasoning() == "" {
		synth.Reasoning = ciReasoning
	}
	return synth, nil
}

// resolveMemberFromConfig fills a member's empty scalar fields from the passed
// repoCfg and globalCfg only, never reading the working tree (F1). An omitted
// reasoning inherits the review default; an omitted model on a member that pins
// an explicit agent inherits only a workflow-specific model, never a generic
// default_model/repo model paired with a different default agent.
func resolveMemberFromConfig(
	name string,
	index int,
	spec SubagentSpec,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (ResolvedMember, error) {
	reviewType, err := canonicalMemberReviewType(
		spec.ReviewType, repoCfg, globalCfg,
	)
	if err != nil {
		return ResolvedMember{}, fmt.Errorf("subagent %q: %w", name, err)
	}
	memberReasoning := spec.Reasoning
	if override := globalCfg.PanelReasoningOverride(); override != "" {
		memberReasoning = override
	}
	reasoning, err := ResolveReviewReasoningForTypeFromConfig(
		memberReasoning, repoCfg, globalCfg, reviewType,
	)
	if err != nil {
		return ResolvedMember{}, fmt.Errorf("subagent %q: %w", name, err)
	}
	if err := validateSubagentTimeout(spec.Timeout); err != nil {
		return ResolvedMember{}, fmt.Errorf("subagent %q: %w", name, err)
	}
	settings, err := ResolveReviewSettings(reviewType, spec.Tools, false, repoCfg, globalCfg)
	if err != nil {
		return ResolvedMember{}, fmt.Errorf("subagent %q: %w", name, err)
	}
	workflow := WorkflowForReviewType(reviewType)
	agent := spec.Agent
	if agent == "" {
		agent = ResolveAgentForWorkflowFromConfig("", repoCfg, globalCfg, workflow, reasoning)
	}
	model := spec.Model
	modelExplicit := strings.TrimSpace(spec.Model) != ""
	if model == "" {
		if spec.Agent != "" {
			model = resolveExplicitPanelAgentModelFromConfig(
				agent, repoCfg, globalCfg, workflow, reasoning,
			)
		} else {
			model = ResolveModelForWorkflowFromConfig("", repoCfg, globalCfg, workflow, reasoning)
		}
	}
	if override := globalCfg.PanelModelOverride(); override != "" {
		model = override
		modelExplicit = true
	}
	return ResolvedMember{
		ReviewSettings: settings,
		Name:           name,
		Index:          index,
		Agent:          agent,
		AgentExplicit:  strings.TrimSpace(spec.Agent) != "",
		Model:          model,
		ModelExplicit:  modelExplicit,
		Provider:       spec.Provider,
		Reasoning:      reasoning,
		ReviewType:     reviewType,
		Instructions:   spec.Instructions,
		AllowFailure:   spec.AllowFailure,
		NonVoting:      spec.NonVoting,
		Timeout:        spec.Timeout,
		Fallbacks:      slices.Clone(spec.Fallbacks),
	}, nil
}

func validateFallbacks(targets []FallbackTarget) error {
	for i, target := range targets {
		if strings.TrimSpace(target.Agent) == "" {
			return fmt.Errorf("entry %d requires an agent", i+1)
		}
		if err := agentname.ValidateReference(target.Agent); err != nil {
			return fmt.Errorf("entry %d: %w", i+1, err)
		}
	}
	return nil
}

func validateSubagentTimeout(timeout string) error {
	if timeout == "" {
		return nil
	}
	d, err := time.ParseDuration(timeout)
	if err != nil || d <= 0 {
		return fmt.Errorf("invalid timeout %q", timeout)
	}
	return nil
}

// resolveSynthesisFromConfig resolves the synthesis agent/model/reasoning from
// the passed repoCfg and globalCfg only, never reading the working tree (F1).
func resolveSynthesisFromConfig(
	panel PanelSpec,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (SynthesisSpec, error) {
	explicitReasoning := globalCfg.ProjectSynthesisReasoning()
	if explicitReasoning == "" {
		explicitReasoning = panel.SynthesisReasoning
	}
	reasoning, err := ResolveFixReasoningFromConfig(explicitReasoning, repoCfg, globalCfg)
	if err != nil {
		return SynthesisSpec{}, err
	}
	agent := panel.SynthesisAgent
	if agent == "" {
		agent = ResolveAgentForWorkflowFromConfig("", repoCfg, globalCfg, "fix", reasoning)
	}
	model := panel.SynthesisModel
	if globalCfg != nil {
		if override := strings.TrimSpace(globalCfg.project.SynthesisModel); override != "" {
			model = override
		}
	}
	if model == "" {
		_, configuredACP := ResolveACPAgentConfigFromConfig(
			agent, repoCfg, globalCfg,
		)
		if panel.SynthesisAgent != "" || configuredACP {
			model = resolveExplicitPanelAgentModelFromConfig(
				agent, repoCfg, globalCfg, "fix", reasoning,
			)
		} else {
			model = ResolveModelForWorkflowFromConfig("", repoCfg, globalCfg, "fix", reasoning)
		}
	}
	return SynthesisSpec{
		Agent: agent, Model: model, Reasoning: reasoning,
		BackupAgent:  panel.SynthesisBackupAgent,
		BackupModel:  panel.SynthesisBackupModel,
		Instructions: strings.TrimSpace(panel.SynthesisInstructions),
		Fallbacks:    slices.Clone(panel.SynthesisFallbacks),
	}, nil
}

func resolveExplicitPanelAgentModelFromConfig(
	selectedAgent string,
	repoCfg *RepoConfig,
	globalCfg *Config,
	workflow, reasoning string,
) string {
	workflowModel := ResolveWorkflowModelFromConfig(
		repoCfg, globalCfg, workflow, reasoning,
	)
	acpCfg, configuredACP := ResolveACPAgentConfigFromConfig(
		selectedAgent, repoCfg, globalCfg,
	)
	if !configuredACP {
		return workflowModel
	}

	selectedAgent = strings.TrimSpace(selectedAgent)
	if model := repoPanelModelForWorkflow(repoCfg, workflow, reasoning); model != "" {
		pairedAgent, ok := repoPanelAgentForWorkflow(repoCfg, workflow, reasoning)
		if !ok {
			pairedAgent = globalPanelAgentForWorkflow(globalCfg, workflow, reasoning)
		}
		if strings.TrimSpace(pairedAgent) == selectedAgent {
			return model
		}
	}
	if repoCfg != nil && strings.TrimSpace(repoCfg.Agent) == selectedAgent {
		if model := strings.TrimSpace(repoCfg.Model); model != "" {
			return model
		}
	}
	if model := globalPanelModelForWorkflow(globalCfg, workflow, reasoning); model != "" &&
		strings.TrimSpace(globalPanelAgentForWorkflow(globalCfg, workflow, reasoning)) == selectedAgent {
		return model
	}
	if globalCfg != nil && strings.TrimSpace(globalCfg.DefaultAgent) == selectedAgent {
		if model := strings.TrimSpace(globalCfg.DefaultModel); model != "" {
			return model
		}
	}
	return acpCfg.Model
}

func panelWorkflowValue(
	lookup func(level string) string,
	analyze map[string]AnalyzeConfig,
	workflow, reasoning string,
	isAgent bool,
) string {
	if value := lookup(reasoning); value != "" {
		return value
	}
	if value := lookup(""); value != "" {
		return value
	}
	if workflowAllowsAnalyzeFallback(workflow) {
		return analyzeField(analyze, workflow, isAgent)
	}
	return ""
}

func repoPanelAgentForWorkflow(repoCfg *RepoConfig, workflow, reasoning string) (string, bool) {
	if repoCfg == nil {
		return "", false
	}
	if value := panelWorkflowValue(
		func(level string) string { return repoWorkflowField(repoCfg, workflow, level, true) },
		repoCfg.Analyze, workflow, reasoning, true,
	); value != "" {
		return value, true
	}
	if value := strings.TrimSpace(repoCfg.Agent); value != "" {
		return value, true
	}
	return "", false
}

func repoPanelModelForWorkflow(repoCfg *RepoConfig, workflow, reasoning string) string {
	if repoCfg == nil {
		return ""
	}
	return panelWorkflowValue(
		func(level string) string { return repoWorkflowField(repoCfg, workflow, level, false) },
		repoCfg.Analyze, workflow, reasoning, false,
	)
}

func globalPanelAgentForWorkflow(globalCfg *Config, workflow, reasoning string) string {
	if globalCfg == nil {
		return "codex"
	}
	if value := panelWorkflowValue(
		func(level string) string { return globalWorkflowField(globalCfg, workflow, level, true) },
		globalCfg.Analyze, workflow, reasoning, true,
	); value != "" {
		return value
	}
	if value := strings.TrimSpace(globalCfg.DefaultAgent); value != "" {
		return value
	}
	return "codex"
}

func globalPanelModelForWorkflow(globalCfg *Config, workflow, reasoning string) string {
	if globalCfg == nil {
		return ""
	}
	return panelWorkflowValue(
		func(level string) string { return globalWorkflowField(globalCfg, workflow, level, false) },
		globalCfg.Analyze, workflow, reasoning, false,
	)
}

// canonicalMemberReviewType canonicalizes a subagent's review_type, treating
// empty as "default".
func canonicalMemberReviewType(
	reviewType string,
	repoCfg *RepoConfig,
	globalCfg *Config,
) (string, error) {
	if reviewType == "" {
		return ReviewTypeDefault, nil
	}
	canonical, err := ValidateReviewTypesFromConfig(
		[]string{reviewType}, repoCfg, globalCfg,
	)
	if err != nil {
		return "", err
	}
	return canonical[0], nil
}
