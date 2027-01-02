package cipoll

import (
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

// TargetDescriptor is the frozen, agent-independent part of an enqueue: every
// resolved EnqueueOpts field EXCEPT the per-agent ones (Agent/Model/Provider/
// Reasoning/ReviewType) and SessionID. Captured once so the single-agent job and
// (Task 4) every panel member review identical input. Keep this exhaustive — a
// missing field silently regresses one of the four enqueue paths.
type TargetDescriptor struct {
	RepoID              int64
	CommitID            int64
	GitRef              string // frozen SHA / <sha>..<sha> / "dirty"; "" for prompt
	Branch              string
	SessionSHA          string // SHA to key session reuse on ("" for prompt jobs)
	PatchID             string
	DiffContent         string
	SecurityDiffContent string
	DirtyFiles          []string
	MinSeverity         string
	WorktreePath        string
	JobType             string // req.JobType for prompt; "" lets EnqueueJob infer dirty/range/review
	Source              string
	Prompt              string
	PromptPrebuilt      bool
	OutputPrefix        string
	Label               string // prompt jobs only (= GitRef display)
	AnalysisType        string
	AnalysisFiles       []string
	AnalysisCommitSHA   string
	Agentic             bool
	RequestedModel      string
	RequestedProvider   string
	CommitSubject       string // single-commit only; set on the returned job
}

// BaseOpts returns an EnqueueOpts with every non-agent, non-panel field set.
// SessionID stays empty (the caller resolves it). The caller overlays
// Agent/Model/Provider/Reasoning/ReviewType (+ panel fields in Task 4).
func (d TargetDescriptor) BaseOpts() storage.EnqueueOpts {
	return storage.EnqueueOpts{
		RepoID: d.RepoID, CommitID: d.CommitID, GitRef: d.GitRef, Branch: d.Branch,
		PatchID: d.PatchID, DiffContent: d.DiffContent, DirtyFiles: d.DirtyFiles, MinSeverity: d.MinSeverity,
		WorktreePath: d.WorktreePath, JobType: d.JobType, Prompt: d.Prompt,
		Source: d.Source, PromptPrebuilt: d.PromptPrebuilt, OutputPrefix: d.OutputPrefix, Label: d.Label,
		AnalysisType: d.AnalysisType, AnalysisFiles: append([]string(nil), d.AnalysisFiles...), AnalysisCommitSHA: d.AnalysisCommitSHA,
		Agentic: d.Agentic, RequestedModel: d.RequestedModel, RequestedProvider: d.RequestedProvider,
	}
}

// DirtyDiffForReviewType returns the pre-captured dirty diff matching
// reviewType. Security reviews use SecurityDiffContent when supplied, falling
// back to DiffContent for older clients that send only one diff.
func (d TargetDescriptor) DirtyDiffForReviewType(reviewType string) string {
	if strings.EqualFold(strings.TrimSpace(reviewType), "security") && d.SecurityDiffContent != "" {
		return d.SecurityDiffContent
	}
	return d.DiffContent
}

func ExperimentPlanForJob(opts storage.EnqueueOpts) (reviewplan.ExperimentJobPlan, error) {
	snapshot := opts.PanelMemberConfigJSON
	if storage.JobTypeForEnqueue(opts) == storage.JobTypeSynthesis {
		var err error
		snapshot, err = synthesisExperimentConfig(snapshot)
		if err != nil {
			return reviewplan.ExperimentJobPlan{}, err
		}
	}
	return reviewplan.ExperimentJobPlan{
		Agent:                 opts.Agent,
		Model:                 opts.Model,
		Provider:              opts.Provider,
		Reasoning:             opts.Reasoning,
		ReviewType:            opts.ReviewType,
		MinSeverity:           opts.MinSeverity,
		BackupAgent:           opts.BackupAgent,
		BackupModel:           opts.BackupModel,
		PanelName:             opts.PanelName,
		PanelMemberName:       opts.PanelMemberName,
		PanelMemberIndex:      opts.PanelMemberIndex,
		PanelMemberConfigJSON: snapshot,
		JobType:               storage.JobTypeForEnqueue(opts),
	}, nil
}

func ExperimentPlanForPanel(
	members []storage.EnqueueOpts,
	synthesis storage.EnqueueOpts,
) (reviewplan.ExperimentReviewPlan, error) {
	synthPlan, err := ExperimentPlanForJob(synthesis)
	if err != nil {
		return reviewplan.ExperimentReviewPlan{}, err
	}
	plan := reviewplan.ExperimentReviewPlan{
		Members:   make([]reviewplan.ExperimentJobPlan, len(members)),
		Synthesis: synthPlan,
	}
	for i := range members {
		plan.Members[i], err = ExperimentPlanForJob(members[i])
		if err != nil {
			return reviewplan.ExperimentReviewPlan{}, err
		}
	}
	return plan, nil
}

func StorageAssignmentForExperiment(
	assignment *config.ExperimentAssignment,
	plan any,
) (*storage.ExperimentAssignmentInput, error) {
	if assignment == nil {
		return nil, nil
	}
	effectiveJSON, effectiveHash, err := config.EncodeExperimentConfig(plan)
	if err != nil {
		return nil, err
	}
	return &storage.ExperimentAssignmentInput{
		ExperimentID:        assignment.ID,
		DefinitionHash:      assignment.DefinitionHash,
		DefinitionJSON:      assignment.DefinitionJSON,
		Arm:                 string(assignment.Arm),
		SubjectHash:         assignment.SubjectHash,
		EffectiveConfigHash: effectiveHash,
		EffectiveConfigJSON: effectiveJSON,
	}, nil
}

// panelAgentUnavailable marks a member's agent-selection failure as one a
// retry can fix once the agent is installed. An unknown agent name stays a
// configuration error.
func panelAgentUnavailable(err error) error {
	if _, ok := errors.AsType[*agent.UnknownAgentError](err); ok {
		return err
	}
	return agentUnavailableError{err}
}

// agentUnavailableError matches ErrNoCIAgent while keeping the agent's own
// message, which already says no agent is available.
type agentUnavailableError struct{ error }

func (e agentUnavailableError) Unwrap() []error { return []error{e.error, ErrNoCIAgent} }

func panelPrimaryWithFallbacks(r agent.WorkflowConfig, targets []config.FallbackTarget) (agent.Agent, error) {
	var backups []string
	for _, target := range targets {
		backups = append(backups, target.Agent)
	}
	backups = append(backups, r.BackupAgent)
	selected, err := agent.GetPreferredOrBackupWithConfigFromConfig(r.RepoConfig, r.PreferredAgent, r.GlobalConfig, backups...)
	if err != nil {
		return nil, err
	}
	if r.AgentMatches(selected.Name(), r.PreferredAgent) {
		return selected, nil
	}
	// Queue the primary so the worker tries the list before the backup.
	return agent.ReviewCandidate(r.PreferredAgent, r.RepoConfig, r.GlobalConfig)
}

func ResolvePanelMemberExecution(
	m config.ResolvedMember, descriptor TargetDescriptor, repoCfg *config.RepoConfig, cfg *config.Config,
) (string, string, string, string, error) {
	model := m.Model
	resolution, err := agent.ResolveWorkflowConfigFromConfig(
		m.Agent, repoCfg, cfg, workflowForPanelReviewType(m.ReviewType), m.Reasoning,
	)
	if err != nil {
		return "", "", "", "", err
	}
	if err := agent.ValidateMemberFallbacks(m, resolution); err != nil {
		return "", "", "", "", err
	}
	strictWorkflowAgent := m.AgentExplicit ||
		config.HasWorkflowAgentOverrideFromConfig(
			resolution.RepoConfig, cfg, resolution.Workflow, resolution.Reasoning,
		) ||
		strings.TrimSpace(resolution.BackupAgent) != ""
	var selected agent.Agent
	if len(m.Fallbacks) > 0 {
		selected, err = panelPrimaryWithFallbacks(resolution, m.Fallbacks)
	} else if strictWorkflowAgent {
		selected, err = agent.GetPreferredOrBackupWithConfigFromConfig(
			repoCfg, resolution.PreferredAgent, cfg, resolution.BackupAgent,
		)
	} else {
		selected, err = agent.GetAvailableWithConfigFromConfig(
			repoCfg, resolution.PreferredAgent, cfg, resolution.BackupAgent,
		)
		if err != nil {
			err = fmt.Errorf("agent %q: %w", resolution.PreferredAgent, err)
		}
	}
	if err != nil {
		return "", "", "", "", panelAgentUnavailable(err)
	}
	if err := agent.ValidateStructuredReviewSelection(m.ReviewType, selected); err != nil {
		return "", "", "", "", err
	}
	if err := agent.ValidateReviewToolSelection(m.Tools, selected, descriptor.Agentic); err != nil {
		return "", "", "", "", err
	}
	selectedName := agent.StorageNameFromConfig(selected.Name(), repoCfg, cfg)
	if err := agent.ValidateReviewToolBackup(m.Tools, resolution, selectedName); err != nil {
		return "", "", "", "", err
	}
	if err := agent.ValidateStructuredReviewBackup(
		m.ReviewType, resolution, selectedName,
	); err != nil {
		return "", "", "", "", err
	}
	if !m.ModelExplicit || !resolution.AgentMatches(selectedName, m.Agent) {
		model = resolution.ModelForSelectedAgent(selectedName, "")
	}
	if override := cfg.PanelModelOverride(); override != "" && !resolution.UsesBackupAgent(selectedName) {
		model = override
	}
	if len(m.Fallbacks) > 0 {
		backupAgent, backupModel := workflowBackupExecution(resolution, repoCfg, cfg)
		return selectedName, model, backupAgent, backupModel, nil
	}
	backupAgent, backupModel := BackupExecutionForSelectedAgent(resolution, selectedName, repoCfg, cfg)
	return selectedName, model, backupAgent, backupModel, nil
}

func workflowForPanelReviewType(reviewType string) string {
	return config.WorkflowForReviewType(reviewType)
}
