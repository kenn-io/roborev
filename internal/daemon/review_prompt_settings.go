package daemon

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

func snapshotSuppliedReviewSettings(opts *storage.EnqueueOpts, settings daemonapi.SuppliedReviewSettings) error {
	plan, err := cipoll.ExperimentPlanForJob(*opts)
	if err != nil {
		return err
	}
	snapshot, err := json.Marshal(reviewplan.SuppliedReviewSnapshot{SuppliedReviewSettings: settings, Execution: plan})
	if err != nil {
		return err
	}
	opts.PanelMemberConfigJSON = string(snapshot)
	return nil
}

// A panel rerun starts with its original choices, even after a member or
// synthesis switched to a backup during the previous run.
func restoreSuppliedPanelExecution(opts *storage.EnqueueOpts, job *storage.ReviewJob) error {
	if !events.HasSuppliedReviewSettings(job) {
		return nil
	}
	snapshot, err := workerpool.ReadSuppliedReviewSnapshot(job)
	if err != nil {
		return err
	}
	plan := snapshot.Execution
	opts.Agent, opts.Model, opts.Provider, opts.Reasoning = plan.Agent, plan.Model, plan.Provider, plan.Reasoning
	opts.BackupAgent, opts.BackupModel = plan.BackupAgent, plan.BackupModel
	opts.MinSeverity, opts.ReviewType = plan.MinSeverity, plan.ReviewType
	return nil
}

func validateSuppliedReviewSettings(req *daemonapi.EnqueueRequest) error {
	if req.ReviewSettings == nil {
		return nil
	}
	if strings.TrimSpace(req.ReviewPrompt) == "" {
		return fmt.Errorf("review_settings requires review_prompt")
	}
	if strings.Contains(req.ReviewPrompt, prompt.PriorRangeReviewsFilePathPlaceholder) {
		return fmt.Errorf("review_settings requires prior review context to be included in review_prompt")
	}
	settings := *req.ReviewSettings
	var err error
	settings.Tools, err = config.CanonicalReviewToolPolicy(settings.Tools)
	if err != nil {
		return err
	}
	settings.BackupAgent = strings.TrimSpace(settings.BackupAgent)
	settings.BackupModel = strings.TrimSpace(settings.BackupModel)
	if settings.BackupAgent == "" && settings.BackupModel != "" {
		return fmt.Errorf("backup_model requires backup_agent")
	}
	req.ReviewSettings = &settings
	return nil
}

func resolveSuppliedReviewExecution(in singleAgentInputs) (resolvedSingleAgent, error) {
	resolution, err := agent.ResolveWorkflowConfigFromConfig(in.req.Agent, nil, in.cfg, in.workflow, in.reasoning)
	if err != nil {
		return resolvedSingleAgent{}, err
	}
	settings := in.req.ReviewSettings
	resolution.BackupAgent = ""
	// No repository/default backup can fill an explicitly empty supplied backup.
	selected, err := agent.GetPreferredOrBackupWithConfigFromConfig(nil, resolution.PreferredAgent, in.cfg, settings.BackupAgent)
	if err != nil {
		return resolvedSingleAgent{}, err
	}
	if err := agent.ValidateStructuredReviewSelection(in.req.ReviewType, selected); err != nil {
		return resolvedSingleAgent{}, err
	}
	if err := agent.ValidateReviewToolSelection(settings.Tools, selected, false); err != nil {
		return resolvedSingleAgent{}, err
	}
	result := resolvedSingleAgent{Agent: agent.StorageNameFromConfig(selected.Name(), nil, in.cfg)}
	result.Model = resolution.ModelForSelectedAgent(result.Agent, in.requestedModel)
	if settings.BackupAgent != "" && !resolution.AgentMatches(result.Agent, settings.BackupAgent) {
		backup, err := agent.GetAvailableExactWithConfigFromConfig(nil, settings.BackupAgent, in.cfg)
		if err != nil {
			return resolvedSingleAgent{}, err
		}
		if err := agent.ValidateStructuredReviewSelection(in.req.ReviewType, backup); err != nil {
			return resolvedSingleAgent{}, err
		}
		if err := agent.ValidateReviewToolSelection(settings.Tools, backup, false); err != nil {
			return resolvedSingleAgent{}, err
		}
		result.BackupAgent = agent.StorageNameFromConfig(backup.Name(), nil, in.cfg)
		result.BackupModel = settings.BackupModel
	}
	if settings.BackupAgent != "" && resolution.AgentMatches(result.Agent, settings.BackupAgent) &&
		!resolution.AgentMatches(result.Agent, resolution.PreferredAgent) {
		result.Model = settings.BackupModel
	}
	if err := agent.ValidateModelSpec(result.Agent, result.Model); err != nil {
		return resolvedSingleAgent{}, err
	}
	if err := agent.ValidateModelSpec(result.BackupAgent, result.BackupModel); err != nil {
		return resolvedSingleAgent{}, err
	}
	// Validate the supplied backup spec even when it matches the primary agent,
	// because snapshotSuppliedReviewSettings persists settings verbatim.
	if err := agent.ValidateModelSpec(settings.BackupAgent, settings.BackupModel); err != nil {
		return resolvedSingleAgent{}, err
	}
	return result, nil
}

func suppliedReviewRerunOpts(job *storage.ReviewJob, cfg *config.Config, selectedAgent string) (storage.ReenqueueOpts, error) {
	if strings.TrimSpace(selectedAgent) != "" {
		return storage.ReenqueueOpts{}, fmt.Errorf("supplied review settings cannot change agents on rerun; enqueue a new review")
	}
	snapshot, err := workerpool.ReadSuppliedReviewSnapshot(job)
	if err != nil {
		return storage.ReenqueueOpts{}, fmt.Errorf("decode supplied review settings: %w", err)
	}
	plan := snapshot.Execution
	if _, err := agent.GetPreferredOrBackupWithConfigFromConfig(nil, plan.Agent, cfg, plan.BackupAgent); err != nil {
		return storage.ReenqueueOpts{}, err
	}
	if err := agent.ValidateModelSpec(plan.Agent, plan.Model); err != nil {
		return storage.ReenqueueOpts{}, err
	}
	if err := agent.ValidateModelSpec(plan.BackupAgent, plan.BackupModel); err != nil {
		return storage.ReenqueueOpts{}, err
	}
	return storage.ReenqueueOpts{
		Agent: plan.Agent, Model: plan.Model, Provider: plan.Provider, Reasoning: plan.Reasoning,
		ReviewType: plan.ReviewType, MinSeverity: plan.MinSeverity, BackupAgent: plan.BackupAgent, BackupModel: plan.BackupModel, RestorePlan: true,
	}, nil
}
