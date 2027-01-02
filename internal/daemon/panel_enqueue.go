package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

// freezeInputs groups the agent-independent inputs needed to freeze an enqueue
// target. It keeps buildTargetDescriptor within the project's positional-param
// limit while threading the request, repo, and resolved paths through the
// per-branch descriptor builders.
type freezeInputs struct {
	repo              *storage.Repo
	req               daemonapi.EnqueueRequest
	gitRef            string
	checkoutRoot      string
	repoRoot          string
	metadata          git.EnqueueMetadataReader
	worktreePath      string
	normalizedMinSev  string
	requestedModel    string
	requestedProvider string
}

// targetKind classifies an enqueue target by how its diff is sourced.
type targetKind int

const (
	kindPrompt       targetKind = iota // stored custom prompt (task/insights/compact)
	kindDirty                          // uncommitted working-tree changes
	kindRange                          // commit range "<a>..<b>"
	kindSingleCommit                   // a single commit
)

// classifyTarget decides which freeze path an enqueue takes. A stored custom
// prompt wins over the git_ref; "dirty" and "<a>..<b>" are recognized by the ref.
func classifyTarget(customPrompt, gitRef string) targetKind {
	switch {
	case customPrompt != "":
		return kindPrompt
	case gitRef == "dirty":
		return kindDirty
	case strings.Contains(gitRef, ".."):
		return kindRange
	default:
		return kindSingleCommit
	}
}

// buildTargetDescriptor performs the agent-independent freeze for one enqueue:
// insights-prompt building, classification, SHA resolution, diff-size and
// commit-message exclusion checks, and commit creation. It returns either a
// fully frozen TargetDescriptor or a non-nil *RawJSONOutput that the caller must
// return verbatim (a skip 200 / 400 / 500 early return). It must NOT depend on
// the resolved agent or model — SessionSHA records the SHA so the caller can
// resolve SessionID after picking the agent.
func (s *Server) buildTargetDescriptor(
	ctx context.Context, in freezeInputs,
) (cipoll.TargetDescriptor, *daemonapi.RawJSONOutput) {
	if in.metadata == nil {
		in.metadata = git.OpenEnqueueMetadataReader(ctx, in.checkoutRoot)
	}
	insightsPrompt, early := s.resolveInsightsPrompt(ctx, in)
	if early != nil {
		return cipoll.TargetDescriptor{}, early
	}
	if insightsPrompt != "" {
		in.req.CustomPrompt = insightsPrompt
	}

	var desc cipoll.TargetDescriptor
	switch classifyTarget(in.req.CustomPrompt, in.gitRef) {
	case kindPrompt:
		desc = s.descriptorForPrompt(in)
	case kindDirty:
		desc, early = s.descriptorForDirty(ctx, in)
	case kindRange:
		desc, early = s.descriptorForRange(ctx, in)
	default:
		desc, early = s.descriptorForSingleCommit(ctx, in)
	}
	if early != nil {
		return cipoll.TargetDescriptor{}, early
	}
	desc.Source = in.req.Source
	if in.req.ReviewPrompt != "" {
		// Choose the code-review type before adding a stored prompt, which
		// otherwise makes storage infer an ad-hoc task.
		desc.JobType = storage.JobTypeForEnqueue(desc.BaseOpts())
		desc.Prompt = in.req.ReviewPrompt
		desc.PromptPrebuilt = true
	}
	return desc, nil
}

// resolveInsightsPrompt builds the insights prompt for insights jobs and returns
// it so the caller can fold it into req.CustomPrompt. For every other job type it
// returns an empty prompt and no early return. A non-nil *RawJSONOutput is an
// early return (400 validation / 200 skip / 500 build error).
func (s *Server) resolveInsightsPrompt(
	ctx context.Context, in freezeInputs,
) (string, *daemonapi.RawJSONOutput) {
	if in.req.JobType != storage.JobTypeInsights {
		return "", nil
	}
	if in.req.Since == "" {
		return "", errorJSON(http.StatusBadRequest, "since is required for insights jobs")
	}
	since, err := time.Parse(time.RFC3339, in.req.Since)
	if err != nil {
		return "", errorJSON(http.StatusBadRequest, "since must be RFC3339")
	}

	insightsPrompt, reviewCount, err := s.buildInsightsPrompt(
		ctx, in.repoRoot, in.checkoutRoot, in.req.Branch, since,
	)
	if err != nil {
		if s.errorLog != nil {
			s.errorLog.LogError(
				"server", fmt.Sprintf("build insights prompt: %v", err), 0,
			)
		}
		return "", errorJSON(http.StatusInternalServerError, fmt.Sprintf("build insights prompt: %v", err))
	}
	if reviewCount == 0 {
		out, _ := rawJSONOutput(http.StatusOK, daemonapi.EnqueueSkippedResponse{
			Skipped: true,
			Reason:  "No failing reviews found in the specified time window.",
		})
		return "", out
	}
	return insightsPrompt, nil
}

// descriptorForPrompt freezes a stored-prompt (task/insights/compact) target.
// GitRef/CommitID/DiffContent/PatchID/SessionSHA stay empty; Label carries the
// git_ref display value.
func (s *Server) descriptorForPrompt(in freezeInputs) cipoll.TargetDescriptor {
	desc := cipoll.TargetDescriptor{
		RepoID:            in.repo.ID,
		Branch:            in.req.Branch,
		MinSeverity:       in.normalizedMinSev,
		WorktreePath:      in.worktreePath,
		JobType:           in.req.JobType,
		Prompt:            in.req.CustomPrompt,
		OutputPrefix:      in.req.OutputPrefix,
		Label:             in.gitRef,
		Agentic:           in.req.Agentic,
		RequestedModel:    in.requestedModel,
		RequestedProvider: in.requestedProvider,
	}
	if in.req.JobType == "" || in.req.JobType == storage.JobTypeTask {
		desc.AnalysisType = in.req.AnalysisType
		desc.AnalysisFiles = append([]string(nil), in.req.AnalysisFiles...)
		desc.AnalysisCommitSHA = in.req.AnalysisCommitSHA
	}
	return desc
}

// descriptorForDirty freezes an uncommitted-changes target. SessionSHA is HEAD
// so session reuse keys on the working-tree base commit.
func (s *Server) descriptorForDirty(
	ctx context.Context, in freezeInputs,
) (cipoll.TargetDescriptor, *daemonapi.RawJSONOutput) {
	if in.req.DiffContent == "" && in.req.SecurityDiffContent == "" && !prompt.HasDependencyMetadataFiles(in.req.DirtyFiles) {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, "diff_content required for dirty review")
	}

	targetSHA, _ := in.metadata.Resolve("HEAD")
	var commitID int64
	if targetSHA != "" {
		if info, err := in.metadata.CommitInfo(targetSHA); err == nil {
			if commit, err := s.db.GetOrCreateCommit(
				in.repo.ID, targetSHA, info.Author, info.Subject, info.Timestamp,
			); err == nil {
				commitID = commit.ID
			}
		}
	}
	return cipoll.TargetDescriptor{
		RepoID:              in.repo.ID,
		CommitID:            commitID,
		GitRef:              in.gitRef,
		Branch:              in.req.Branch,
		SessionSHA:          targetSHA,
		DiffContent:         in.req.DiffContent,
		SecurityDiffContent: in.req.SecurityDiffContent,
		DirtyFiles:          slices.Clone(in.req.DirtyFiles),
		JobType:             storage.JobTypeDirty,
		MinSeverity:         in.normalizedMinSev,
		WorktreePath:        in.worktreePath,
		RequestedModel:      in.requestedModel,
		RequestedProvider:   in.requestedProvider,
	}, nil
}

// descriptorForRange freezes a commit-range target. It resolves the endpoints to
// SHAs (supporting the "<first>^.." empty-tree fallback), applies the
// all-commits-excluded skip, and freezes git_ref to "<startSHA>..<endSHA>".
func (s *Server) descriptorForRange(
	ctx context.Context, in freezeInputs,
) (cipoll.TargetDescriptor, *daemonapi.RawJSONOutput) {
	parts := strings.SplitN(in.gitRef, "..", 2)
	startSHA, err := git.ResolveRangeStart(ctx, in.checkoutRoot, parts[0], in.metadata.Resolve)
	if err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, fmt.Sprintf("invalid start commit: %v", err))
	}
	endSHA, err := in.metadata.Resolve(parts[1])
	if err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, fmt.Sprintf("invalid end commit: %v", err))
	}

	fullRef := startSHA + ".." + endSHA
	if exclusionsApply(in.req) {
		if skip := s.rangeExclusionSkip(in.repoRoot, in.metadata, fullRef); skip != nil {
			return cipoll.TargetDescriptor{}, skip
		}
	}

	return cipoll.TargetDescriptor{
		RepoID:            in.repo.ID,
		GitRef:            fullRef,
		Branch:            in.req.Branch,
		SessionSHA:        endSHA,
		MinSeverity:       in.normalizedMinSev,
		WorktreePath:      in.worktreePath,
		RequestedModel:    in.requestedModel,
		RequestedProvider: in.requestedProvider,
	}, nil
}

// rangeExclusionSkip returns a skip 200 when every commit in the range matches an
// excluded message pattern, mirroring the single-commit exclusion. It returns nil
// when the range cannot be fully read or no commits match, so the review proceeds.
func (s *Server) rangeExclusionSkip(
	repoRoot string, metadata git.EnqueueMetadataReader, fullRef string,
) *daemonapi.RawJSONOutput {
	rangeCommits, rcErr := metadata.RangeCommits(fullRef)
	if rcErr != nil || len(rangeCommits) == 0 {
		return nil
	}
	messages := make([]string, 0, len(rangeCommits))
	for _, rc := range rangeCommits {
		ci, ciErr := metadata.CommitInfo(rc)
		if ciErr != nil {
			return nil
		}
		messages = append(messages, ci.Subject+"\n"+ci.Body)
	}
	if !config.AllCommitMessagesExcluded(repoRoot, messages) {
		return nil
	}
	out, _ := rawJSONOutput(http.StatusOK, daemonapi.EnqueueSkippedResponse{
		Skipped: true,
		Reason:  "all commits in range match excluded patterns",
	})
	return out
}

// descriptorForSingleCommit freezes a single-commit target: it resolves the SHA,
// applies the commit-message exclusion skip, creates/loads the commit row, and
// records the patch id and commit subject.
func (s *Server) descriptorForSingleCommit(
	ctx context.Context, in freezeInputs,
) (cipoll.TargetDescriptor, *daemonapi.RawJSONOutput) {
	sha, err := in.metadata.Resolve(in.gitRef)
	if err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, fmt.Sprintf("invalid commit: %v", err))
	}

	info, err := in.metadata.CommitInfo(sha)
	if err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, fmt.Sprintf("get commit info: %v", err))
	}

	sha = info.SHA

	fullMessage := info.Subject + "\n" + info.Body
	if exclusionsApply(in.req) && config.IsCommitMessageExcluded(in.repoRoot, fullMessage) {
		out, _ := rawJSONOutput(http.StatusOK, daemonapi.EnqueueSkippedResponse{
			Skipped: true,
			Reason:  "commit message matches an excluded pattern",
		})
		return cipoll.TargetDescriptor{}, out
	}

	if err := git.CheckSingleCommitReview(ctx, in.checkoutRoot, sha); err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusBadRequest, fmt.Sprintf("invalid commit: %v", err))
	}

	commit, err := s.db.GetOrCreateCommitContext(
		ctx, in.repo.ID, sha, info.Author, info.Subject, info.Timestamp,
	)
	if err != nil {
		return cipoll.TargetDescriptor{}, errorJSON(http.StatusInternalServerError, fmt.Sprintf("get commit: %v", err))
	}

	return cipoll.TargetDescriptor{
		RepoID:            in.repo.ID,
		CommitID:          commit.ID,
		GitRef:            sha,
		Branch:            in.req.Branch,
		SessionSHA:        sha,
		PatchID:           git.GetPatchID(in.checkoutRoot, sha),
		MinSeverity:       in.normalizedMinSev,
		WorktreePath:      in.worktreePath,
		RequestedModel:    in.requestedModel,
		RequestedProvider: in.requestedProvider,
		CommitSubject:     commit.Subject,
	}, nil
}

// selectPanelForTarget resolves the panel a frozen target should fan out into,
// or "" for a single-agent enqueue. Panels review code targets (single commit,
// range, dirty); a stored-prompt job (run/analyze/compact) must never fan into a
// review panel, whose synthesis worker assumes member code reviews. Gating on
// the frozen target keeps a configured default_panel/hook_panel from capturing
// prompt-native jobs.
func selectPanelForTarget(
	descriptor cipoll.TargetDescriptor, req daemonapi.EnqueueRequest, merged config.ReviewConfig,
) string {
	if descriptor.Prompt != "" {
		return ""
	}
	return config.SelectPanelName(req.Panel, req.Source, merged)
}

// panelRunInputs groups the agent-independent inputs needed to fan a frozen
// enqueue target out into a panel run. It keeps enqueuePanelRun within the
// positional-param limit while threading the descriptor, selected panel name,
// resolution path, global config, and repo through to the storage layer.
type panelRunInputs struct {
	descriptor     cipoll.TargetDescriptor
	req            daemonapi.EnqueueRequest
	panelName      string
	gitRef         string
	resolutionPath string
	cfg            *config.Config
	repoCfg        *config.RepoConfig
	rawRepoCfg     map[string]any
	experiment     *config.ExperimentAssignment
	repo           *storage.Repo
}

// enqueuePanelRun resolves the selected panel and fans the frozen target out
// into N member jobs plus one claim-blocked synthesis job in a single
// transaction. It returns the PanelEnqueueResponse (201) or an early *RawJSONOutput
// (400 for an undefined panel, 500 for an insert failure). Synthesis agent
// availability is deferred to worker time (failover). Member execution fields
// are resolved up front so a selected backup agent receives its own model
// instead of the preferred agent's model.
// panelRunPlan is the member and synthesis jobs that queueing a panel would
// create, before anything is written.
type panelRunPlan struct {
	members    []config.ResolvedMember
	memberOpts []storage.EnqueueOpts
	synthOpts  storage.EnqueueOpts
}

var errDirtyPanelNoVotingMembers = errors.New("all uncommitted changes were excluded by exclude_patterns")

// planPanelRun resolves a panel and selects every member's agent without
// writing anything. Queueing a panel review and the doctor endpoint both use
// it, so doctor reports exactly what queueing would do.
func planPanelRun(
	descriptor cipoll.TargetDescriptor, panelName string, runUUID uuid.UUID,
	repoCfg *config.RepoConfig, cfg *config.Config,
) (panelRunPlan, error) {
	members, synth, err := config.ResolveCIPanel(panelName, repoCfg, cfg)
	if err != nil {
		return panelRunPlan{}, err
	}
	keptMembers, memberOpts, err := panelMemberOpts(descriptor, panelName, runUUID, members, repoCfg, cfg)
	if err != nil {
		return panelRunPlan{}, err
	}
	synthOpts, err := panelSynthesisOpts(descriptor, panelName, runUUID, synth, repoCfg, cfg)
	if err != nil {
		return panelRunPlan{}, err
	}
	return panelRunPlan{
		members:    keptMembers,
		memberOpts: memberOpts,
		synthOpts:  synthOpts,
	}, nil
}

func (s *Server) enqueuePanelRun(ctx context.Context, in panelRunInputs) (*daemonapi.RawJSONOutput, error) {
	runUUID := uuid.New()
	plan, err := planPanelRun(in.descriptor, in.panelName, runUUID, in.repoCfg, in.cfg)
	if err != nil {
		if errors.Is(err, errDirtyPanelNoVotingMembers) {
			return rawJSONOutput(http.StatusOK, daemonapi.EnqueueSkippedResponse{
				Skipped: true,
				Reason:  err.Error(),
			})
		}
		return errorJSON(panelPlanErrorStatus(err), err.Error()), nil
	}
	members, memberOpts, synthOpts := plan.members, plan.memberOpts, plan.synthOpts
	if in.req.HoldSynthesis {
		snapshot, err := reviewplan.SynthesisConfig(&storage.ReviewJob{JobType: storage.JobTypeSynthesis, PanelMemberConfigJSON: synthOpts.PanelMemberConfigJSON})
		if err != nil {
			return nil, err
		}
		snapshot.HoldSynthesis = true
		synthOpts.PanelMemberConfigJSON, err = snapshot.Encode()
		if err != nil {
			return nil, err
		}
	}
	if in.experiment != nil {
		plan, planErr := cipoll.ExperimentPlanForPanel(memberOpts, synthOpts)
		if planErr != nil {
			return errorJSON(http.StatusInternalServerError, planErr.Error()), nil
		}
		assignment, assignErr := cipoll.StorageAssignmentForExperiment(
			in.experiment, plan,
		)
		if assignErr != nil {
			return errorJSON(http.StatusInternalServerError, fmt.Sprintf("fingerprint experiment plan: %v", assignErr)), nil
		}
		synthOpts.Experiment = assignment
	} else {
		// Local panel members historically resolve failover at execution time.
		// Freeze backup choices only when they are part of experiment attribution.
		for i := range memberOpts {
			memberOpts[i].BackupAgent = ""
			memberOpts[i].BackupModel = ""
		}
	}
	for i := range memberOpts {
		memberOpts[i].SessionID, memberOpts[i].SessionCLI, memberOpts[i].ResumeSourceJobUUID = cipoll.FindCompatibleReusableSession(
			ctx, s.db, in.resolutionPath, in.descriptor.SessionSHA,
			memberOpts[i], in.repoCfg, in.rawRepoCfg, in.cfg, synthOpts.Experiment, 0,
		)
	}

	var memberJobs []*storage.ReviewJob
	var synthJob *storage.ReviewJob
	var duplicate, replayed bool
	switch {
	case in.req.Source == storage.JobSourcePostCommit:
		memberJobs, synthJob, duplicate, err = s.db.EnqueuePostCommitPanelRun(
			ctx, memberOpts, synthOpts,
		)
	case in.req.Receipt != nil:
		memberJobs, synthJob, replayed, err = s.db.EnqueuePanelRunRequest(
			ctx, memberOpts, synthOpts, *in.req.Receipt,
		)
	default:
		memberJobs, synthJob, err = s.db.EnqueuePanelRun(memberOpts, synthOpts)
	}
	if err != nil {
		if errors.Is(err, config.ErrInvalidModelSpec) {
			return errorJSON(http.StatusBadRequest, fmt.Sprintf("enqueue panel run: %v", err)), nil
		}
		return errorJSON(http.StatusInternalServerError, fmt.Sprintf("enqueue panel run: %v", err)), nil
	}
	if duplicate {
		return postCommitDuplicateResponse()
	}
	// The request already queued this panel, whose after-queue work ran then.
	if replayed {
		return rawJSONOutput(http.StatusOK, daemonapi.PanelEnqueueResponse{
			ReviewJob:    synthJob,
			PanelRunUUID: *synthJob.PanelRunUUID,
		})
	}

	synthJob.RepoPath = in.repo.RootPath
	synthJob.RepoName = in.repo.Name
	memberIDs := make([]int64, len(memberJobs))
	for i, mj := range memberJobs {
		memberIDs[i] = mj.ID
	}
	s.maybeDispatchPanelAutoDesign(ctx, in, members, memberJobs)
	s.logEnqueueSideEffects(synthJob, enqueueSideEffectInputs{
		repo:       in.repo,
		gitRef:     in.gitRef,
		agentName:  synthJob.Agent,
		reviewType: in.req.ReviewType,
	})
	return rawJSONOutput(http.StatusCreated, daemonapi.PanelEnqueueResponse{
		ReviewJob:    synthJob,
		PanelRunUUID: runUUID,
		MemberJobIDs: memberIDs,
	})
}

func (s *Server) maybeDispatchPanelAutoDesign(
	ctx context.Context,
	in panelRunInputs,
	members []config.ResolvedMember,
	memberJobs []*storage.ReviewJob,
) {
	if !config.IsGeneralReviewType(in.req.ReviewType) ||
		panelHasDesignMember(members) ||
		len(memberJobs) == 0 ||
		!memberJobs[0].IsReviewJob() {
		return
	}
	parent := *memberJobs[0]
	parent.RepoPath = in.repo.RootPath
	parent.RepoName = in.repo.Name
	if in.descriptor.JobType == storage.JobTypeDirty {
		designDiff := in.descriptor.DirtyDiffForReviewType("design")
		if designDiff == "" && !prompt.HasDependencyMetadataFiles(in.descriptor.DirtyFiles) {
			return
		}
		parent.DiffContent = &designDiff
		parent.DirtyFiles = in.descriptor.DirtyFiles
	}
	if err := s.maybeDispatchAutoDesign(ctx, &parent); err != nil {
		log.Printf("auto-design dispatch failed: %v", err)
	}
}

// panelHasDesignMember reports whether the panel already provides design
// coverage. Only voting members count: a non-voting design trial never feeds
// synthesis, so it must not suppress the automatic design review.
func panelHasDesignMember(members []config.ResolvedMember) bool {
	for _, m := range members {
		if !m.NonVoting && strings.EqualFold(strings.TrimSpace(m.ReviewType), "design") {
			return true
		}
	}
	return false
}

// panelMemberOpts overlays each resolved member's agent/model/provider/reasoning
// /review_type and panel fields onto the frozen base opts. For dirty reviews,
// each member receives the pre-captured diff matching its review type and any
// member with an empty diff and no dependency metadata is skipped.
func panelMemberOpts(
	descriptor cipoll.TargetDescriptor, panelName string, runUUID uuid.UUID, members []config.ResolvedMember,
	repoCfg *config.RepoConfig, cfg *config.Config,
) ([]config.ResolvedMember, []storage.EnqueueOpts, error) {
	hasDepMeta := descriptor.JobType == storage.JobTypeDirty && prompt.HasDependencyMetadataFiles(descriptor.DirtyFiles)
	type activeMember struct {
		member config.ResolvedMember
		diff   string
	}
	active := make([]activeMember, 0, len(members))
	hasVoting := false
	for _, m := range members {
		diff := descriptor.DiffContent
		if descriptor.JobType == storage.JobTypeDirty {
			diff = descriptor.DirtyDiffForReviewType(m.ReviewType)
			if diff == "" && !hasDepMeta {
				continue
			}
		}
		if !m.NonVoting {
			hasVoting = true
		}
		active = append(active, activeMember{member: m, diff: diff})
	}
	if descriptor.JobType == storage.JobTypeDirty && !hasVoting {
		return nil, nil, errDirtyPanelNoVotingMembers
	}
	kept := make([]config.ResolvedMember, 0, len(active))
	out := make([]storage.EnqueueOpts, 0, len(active))
	for _, item := range active {
		m := item.member
		o := descriptor.BaseOpts()
		if descriptor.JobType == storage.JobTypeDirty {
			o.DiffContent = item.diff
		}
		cfgJSON, _ := json.Marshal(m)
		var err error
		o.Agent, o.Model, o.BackupAgent, o.BackupModel, err = cipoll.ResolvePanelMemberExecution(
			m, descriptor, repoCfg, cfg,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("panel member %q: %w", m.Name, err)
		}
		o.Provider = m.Provider
		o.Reasoning, o.ReviewType = m.Reasoning, m.ReviewType
		o.PanelRunUUID, o.PanelRole = &runUUID, storage.PanelRoleMember
		o.PanelName, o.PanelMemberName, o.PanelMemberIndex = panelName, m.Name, m.Index
		o.PanelMemberConfigJSON = string(cfgJSON)
		o.NonVoting = m.NonVoting
		kept = append(kept, m)
		out = append(out, o)
	}
	return kept, out, nil
}

// panelPlanErrorStatus answers 503 when a panel can't start only because a
// member's agent is unavailable, and 400 for any other planning error.
func panelPlanErrorStatus(err error) int {
	if errors.Is(err, cipoll.ErrNoCIAgent) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}

// panelSynthesisOpts overlays the synthesis spec and panel fields onto the
// frozen base opts. The synthesis BackupAgent/BackupModel are persisted so the
// worker can prefer them on synthesis failover, and the synthesis instructions
// are frozen with the job so reruns keep them.
// EnqueuePanelRun enforces JobTypeSynthesis/PanelRoleSynthesis/ClaimBlocked, but
// they are set here too so the opts are self-describing.
func panelSynthesisOpts(
	descriptor cipoll.TargetDescriptor, panelName string, runUUID uuid.UUID,
	synth config.SynthesisSpec,
	repoCfg *config.RepoConfig, cfg *config.Config,
) (storage.EnqueueOpts, error) {
	snapshot, err := reviewplan.SynthesisJobConfig{Instructions: synth.Instructions, Fallbacks: synth.Fallbacks}.Encode()
	if err != nil {
		return storage.EnqueueOpts{}, fmt.Errorf("snapshot synthesis config: %w", err)
	}
	o := descriptor.BaseOpts()
	o.JobType = storage.JobTypeSynthesis
	o.Agent = agent.StorageNameFromConfig(synth.Agent, repoCfg, cfg)
	o.Model, o.Reasoning = synth.Model, synth.Reasoning
	o.BackupAgent = agent.StorageNameFromConfig(synth.BackupAgent, repoCfg, cfg)
	o.BackupModel = synth.BackupModel
	o.PanelRunUUID, o.PanelRole = &runUUID, storage.PanelRoleSynthesis
	o.PanelName, o.ClaimBlocked = panelName, true
	o.PanelMemberConfigJSON = snapshot
	return o, nil
}
