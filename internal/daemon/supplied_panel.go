package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"uuid"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

// SuppliedPanelExecution selects an agent without consulting repository policy.
type SuppliedPanelExecution struct {
	Agent     string `json:"agent" minLength:"1"`
	Model     string `json:"model,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}

type SuppliedPanelMember struct {
	SuppliedPanelExecution
	Name           string                           `json:"name" minLength:"1"`
	ReviewPrompt   string                           `json:"review_prompt,omitempty" minLength:"1" doc:"Complete review prompt; omit it to have roborev build one for the review type"`
	Instructions   string                           `json:"instructions,omitempty" doc:"Reviewer instructions added to the end of the prompt"`
	ReviewSettings daemonapi.SuppliedReviewSettings `json:"review_settings"`
	ReviewType     string                           `json:"review_type,omitempty"`
	MinSeverity    string                           `json:"min_severity,omitempty"`
}

// SuppliedPanelContext is what built prompts show besides the change itself.
type SuppliedPanelContext struct {
	Guidelines  string                    `json:"guidelines,omitempty" doc:"Project review guidelines"`
	PullRequest *SuppliedPanelPullRequest `json:"pull_request,omitempty" doc:"Pull request text shown with a commit range"`
	Additional  string                    `json:"additional,omitempty" doc:"Markdown shown before the diff, such as pull request discussion"`
}

// SuppliedPanelCheck tries the combined findings in a disposable copy of the
// reviewed head and drops the ones it refutes before the review is stored.
type SuppliedPanelCheck struct {
	Model       string                    `json:"model,omitempty" doc:"Codex model for the check and rewrite calls"`
	Reasoning   string                    `json:"reasoning,omitempty"`
	Rewrite     bool                      `json:"rewrite,omitempty" doc:"Restate the kept findings in plain words"`
	PullRequest *SuppliedPanelPullRequest `json:"pull_request,omitempty" doc:"Pull request text the rewrite may use as context"`
}

type SuppliedPanelPullRequest struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type SuppliedPanelSynthesis struct {
	SuppliedPanelExecution
	Instructions string                   `json:"instructions,omitempty"`
	MinSeverity  string                   `json:"min_severity,omitempty"`
	Check        *SuppliedPanelCheck      `json:"check,omitempty"`
	Tools        *config.ReviewToolPolicy `json:"tools,omitempty"`
	BackupAgent  string                   `json:"backup_agent,omitempty"`
	BackupModel  string                   `json:"backup_model,omitempty"`
}

type EnqueueSuppliedPanelInput struct {
	RawBody []byte
	Body    struct {
		RequestID     *uuid.UUID             `json:"request_id,omitempty" doc:"Retry an identical submission with this ID to recover its original panel"`
		RepoPath      string                 `json:"repo_path" minLength:"1"`
		GitRef        string                 `json:"git_ref" minLength:"1" doc:"Commit or range resolved once for every reviewer and synthesis"`
		Members       []SuppliedPanelMember  `json:"members" minItems:"1"`
		Context       *SuppliedPanelContext  `json:"context,omitempty" doc:"Context for the prompts roborev builds"`
		Synthesis     SuppliedPanelSynthesis `json:"synthesis"`
		HoldSynthesis bool                   `json:"hold_synthesis,omitempty"`
	}
}

func (s *Server) humaEnqueueSuppliedPanel(ctx context.Context, input *EnqueueSuppliedPanelInput) (*daemonapi.RawJSONOutput, error) {
	req := input.Body
	var request storage.PanelEnqueueRequest
	if req.RequestID != nil {
		if *req.RequestID == uuid.Nil() {
			return errorJSON(http.StatusBadRequest, "request_id must be a nonzero UUID"), nil
		}
		// Hash the wire input so changes to Go fields or JSON tags cannot strand a receipt.
		data := jsontext.Value(input.RawBody)
		if err := data.Canonicalize(); err != nil {
			return errorJSON(http.StatusBadRequest, fmt.Sprintf("invalid request JSON: %v", err)), nil
		}
		request = storage.PanelEnqueueRequest{ID: *req.RequestID, Hash: fmt.Sprintf("%x", sha256.Sum256(data))}
		job, found, err := s.db.GetPanelEnqueueRequest(ctx, request)
		if err != nil {
			return suppliedPanelRequestError(err)
		}
		if found {
			return s.replaySuppliedPanel(job, len(req.Members))
		}
	}
	if strings.TrimSpace(req.RepoPath) == "" || strings.TrimSpace(req.GitRef) == "" || req.GitRef == "dirty" || len(req.Members) == 0 {
		return errorJSON(http.StatusBadRequest, "repo_path, a committed git_ref, and at least one member are required"), nil
	}
	metadata := git.OpenEnqueueMetadataReader(ctx, req.RepoPath)
	checkoutRoot, err := metadata.Root()
	if err != nil {
		return errorJSON(http.StatusBadRequest, fmt.Sprintf("not a git repository: %v", err)), nil
	}
	repoRoot, err := gitrepo.MainRoot(ctx, checkoutRoot)
	if err != nil {
		return errorJSON(http.StatusBadRequest, err.Error()), nil
	}
	identity, source := config.ResolveRepoIdentitySource(repoRoot, nil)
	repo, err := s.db.GetOrCreateRepo(repoRoot, identity, source)
	if err != nil {
		return errorJSON(http.StatusInternalServerError, err.Error()), nil
	}
	// An explicit empty policy prevents branch/commit exclusions from the checkout.
	descriptor, early := s.buildTargetDescriptor(ctx, freezeInputs{
		repo: repo, gitRef: req.GitRef, checkoutRoot: checkoutRoot, repoRoot: repoRoot, metadata: metadata,
		req: daemonapi.EnqueueRequest{Source: storage.JobSourceReviewPrompt, ReviewSettings: &daemonapi.SuppliedReviewSettings{}},
	})
	if early != nil {
		return early, nil
	}
	descriptor.JobType = storage.JobTypeForEnqueue(descriptor.BaseOpts())
	descriptor.Branch = git.InferBranchForCommit(ctx, checkoutRoot, descriptor.SessionSHA)
	cfg := s.configWatcher.Config().ForRepo(checkoutRoot)
	buildsPrompt := func(m SuppliedPanelMember) bool { return m.ReviewPrompt == "" }
	if req.Context != nil && !slices.ContainsFunc(req.Members, buildsPrompt) {
		return errorJSON(http.StatusBadRequest, "context applies only to members without a review_prompt"), nil
	}
	run := uuid.New()
	members := make([]storage.EnqueueOpts, len(req.Members))
	names := make(map[string]bool, len(req.Members))
	for i, member := range req.Members {
		member.Name = strings.TrimSpace(member.Name)
		if member.Name == "" || names[member.Name] {
			return errorJSON(http.StatusBadRequest, "member names must be nonempty and unique"), nil
		}
		names[member.Name] = true
		memberReq := daemonapi.EnqueueRequest{
			Agent: member.Agent, Model: member.Model, Provider: member.Provider, Reasoning: member.Reasoning,
			ReviewPrompt: member.ReviewPrompt, ReviewSettings: &member.ReviewSettings,
			ReviewType: member.ReviewType, MinSeverity: member.MinSeverity,
		}
		if buildsPrompt(member) {
			// The prompt depends on the resolved agent, so it is built below.
			memberReq.ReviewPrompt = "built"
		}
		members[i], err = suppliedPanelJobOpts(descriptor, memberReq, reviewplan.SuppliedReviewSnapshot{
			Instructions: strings.TrimSpace(member.Instructions), BuiltPrompt: buildsPrompt(member),
		}, cfg)
		if err != nil {
			return errorJSON(http.StatusBadRequest, fmt.Sprintf("member %q: %v", member.Name, err)), nil
		}
		if buildsPrompt(member) {
			if !config.IsBuiltInReviewType(members[i].ReviewType) {
				return errorJSON(http.StatusBadRequest, fmt.Sprintf(
					"member %q: custom review type %q requires review_prompt", member.Name, members[i].ReviewType)), nil
			}
			members[i].Prompt, err = req.Context.buildPrompt(ctx, checkoutRoot, members[i], member.ReviewSettings.ExcludePatterns)
			if err != nil {
				return nil, fmt.Errorf("build prompt for member %q: %w", member.Name, err)
			}
		}
		members[i].PanelRunUUID, members[i].PanelRole = &run, storage.PanelRoleMember
		members[i].PanelName, members[i].PanelMemberName, members[i].PanelMemberIndex = "supplied", member.Name, i
	}
	synth := req.Synthesis
	synthesis, err := suppliedPanelJobOpts(descriptor, daemonapi.EnqueueRequest{
		Agent: synth.Agent, Model: synth.Model, Provider: synth.Provider, Reasoning: synth.Reasoning,
		// This is only execution resolution. The synthesis worker builds its prompt
		// from completed member results and the frozen instructions below.
		ReviewPrompt: "synthesis", ReviewSettings: &daemonapi.SuppliedReviewSettings{
			Tools: synth.Tools, BackupAgent: synth.BackupAgent, BackupModel: synth.BackupModel,
		},
		MinSeverity: synth.MinSeverity,
	}, reviewplan.SuppliedReviewSnapshot{}, cfg)
	if err != nil {
		return errorJSON(http.StatusBadRequest, fmt.Sprintf("synthesis: %v", err)), nil
	}
	check, err := synth.Check.jobConfig()
	if err != nil {
		return errorJSON(http.StatusBadRequest, fmt.Sprintf("synthesis check: %v", err)), nil
	}
	var frozen reviewplan.SuppliedReviewSnapshot
	if err := json.Unmarshal([]byte(synthesis.PanelMemberConfigJSON), &frozen); err != nil {
		return nil, err
	}
	synthesis.JobType, synthesis.Prompt, synthesis.PromptPrebuilt = storage.JobTypeSynthesis, "", false
	synthesis.PanelRunUUID, synthesis.PanelRole, synthesis.PanelName = &run, storage.PanelRoleSynthesis, "supplied"
	synthesis.PanelMemberConfigJSON, err = (reviewplan.SynthesisJobConfig{
		Instructions: synth.Instructions, Check: check, HoldSynthesis: req.HoldSynthesis, Supplied: &frozen,
	}).Encode()
	if err != nil {
		return nil, err
	}
	var jobs []*storage.ReviewJob
	var parent *storage.ReviewJob
	var replayed bool
	if req.RequestID != nil {
		jobs, parent, replayed, err = s.db.EnqueuePanelRunRequest(ctx, members, synthesis, request)
	} else {
		jobs, parent, err = s.db.EnqueuePanelRun(members, synthesis)
	}
	if err != nil {
		return suppliedPanelRequestError(err)
	}
	if replayed {
		return s.replaySuppliedPanel(parent, len(req.Members))
	}
	ids := make([]int64, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	parent.RepoPath, parent.RepoName = repo.RootPath, repo.Name
	s.logEnqueueSideEffects(parent, enqueueSideEffectInputs{repo: repo, gitRef: descriptor.GitRef, agentName: parent.Agent, reviewType: parent.ReviewType})
	return rawJSONOutput(http.StatusCreated, daemonapi.PanelEnqueueResponse{ReviewJob: parent, PanelRunUUID: run, MemberJobIDs: ids})
}

// buildPrompt builds the prompt a member runs, retries, and reruns with. It
// reads the change from Git and its policy from the request alone.
func (c *SuppliedPanelContext) buildPrompt(
	ctx context.Context, repoPath string, opts storage.EnqueueOpts, excludes []string,
) (string, error) {
	if c == nil {
		c = &SuppliedPanelContext{}
	}
	var pr prompt.PullRequest
	if c.PullRequest != nil {
		pr = prompt.PullRequest{Title: c.PullRequest.Title, Description: c.PullRequest.Description}
	}
	return prompt.NewBuilder(nil).
		WithContext(ctx).
		ForRepo(repoPath, 0).
		WithSuppliedPolicy(prompt.SuppliedPolicy{Guidelines: c.Guidelines, ExcludePatterns: excludes}).
		WithStructuredOutput(true).
		WithPullRequest(pr).
		BuildWithAdditionalContext(opts.GitRef, 0, opts.Agent, opts.ReviewType, opts.MinSeverity, c.Additional)
}

func (c *SuppliedPanelCheck) jobConfig() (*reviewplan.CiCheckConfig, error) {
	if c == nil {
		return nil, nil
	}
	reasoning, err := config.NormalizeReasoning(c.Reasoning)
	if err != nil {
		return nil, err
	}
	check := &reviewplan.CiCheckConfig{Model: strings.TrimSpace(c.Model), Reasoning: reasoning, Rewrite: c.Rewrite}
	if c.Rewrite && c.PullRequest != nil {
		check.PullRequest = prompt.PullRequestBlock(prompt.PullRequest{Title: c.PullRequest.Title, Description: c.PullRequest.Description})
	}
	return check, nil
}

func suppliedPanelRequestError(err error) (*daemonapi.RawJSONOutput, error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, config.ErrInvalidModelSpec):
		status = http.StatusBadRequest
	case errors.Is(err, storage.ErrPanelRequestConflict):
		status = http.StatusConflict
	}
	return errorJSON(status, fmt.Sprintf("enqueue panel: %v", err)), nil
}

func (s *Server) replaySuppliedPanel(receipt *storage.ReviewJob, memberCount int) (*daemonapi.RawJSONOutput, error) {
	parent, err := s.db.GetSynthesisJob(*receipt.PanelRunUUID)
	if err != nil {
		return suppliedPanelRequestError(err)
	}
	if parent == nil || parent.ID != receipt.ID {
		return errorJSON(http.StatusGone, "the panel for request_id has been deleted"), nil
	}
	members, err := s.db.GetPanelMembers(*receipt.PanelRunUUID)
	if err != nil {
		return suppliedPanelRequestError(err)
	}
	// Parts that replaced a member too large to review are not new members.
	members = configuredPanelMembers(members)
	if len(members) != memberCount {
		return errorJSON(http.StatusGone, "the panel for request_id has been deleted"), nil
	}
	ids := make([]int64, len(members))
	for i, member := range members {
		ids[i] = member.ID
	}
	return rawJSONOutput(http.StatusCreated, daemonapi.PanelEnqueueResponse{ReviewJob: parent, PanelRunUUID: *receipt.PanelRunUUID, MemberJobIDs: ids})
}

func suppliedPanelJobOpts(
	descriptor cipoll.TargetDescriptor, req daemonapi.EnqueueRequest, frozen reviewplan.SuppliedReviewSnapshot, cfg *config.Config,
) (storage.EnqueueOpts, error) {
	if strings.TrimSpace(req.Agent) == "" {
		return storage.EnqueueOpts{}, fmt.Errorf("agent is required")
	}
	if err := validateSuppliedReviewSettings(&req); err != nil {
		return storage.EnqueueOpts{}, err
	}
	if req.ReviewType == "" {
		req.ReviewType = config.ReviewTypeDefault
	}
	if req.ReviewType == config.ReviewTypeGoal {
		return storage.EnqueueOpts{}, fmt.Errorf("panels require code reviews")
	}
	types, err := config.ValidateReviewTypesFromConfig([]string{req.ReviewType}, nil, cfg)
	if err != nil {
		return storage.EnqueueOpts{}, err
	}
	req.ReviewType = types[0]
	reasoning, err := config.ResolveReviewReasoningForTypeFromConfig(req.Reasoning, nil, cfg, req.ReviewType)
	if err != nil {
		return storage.EnqueueOpts{}, err
	}
	execution, err := resolveSuppliedReviewExecution(singleAgentInputs{
		req: req, cfg: cfg, workflow: config.WorkflowForReviewType(req.ReviewType), reasoning: reasoning, requestedModel: strings.TrimSpace(req.Model),
	})
	if err != nil {
		return storage.EnqueueOpts{}, err
	}
	opts := descriptor.BaseOpts()
	opts.Agent, opts.Model, opts.Provider, opts.Reasoning = execution.Agent, execution.Model, strings.TrimSpace(req.Provider), reasoning
	opts.RequestedModel, opts.RequestedProvider = strings.TrimSpace(req.Model), opts.Provider
	opts.ReviewType, opts.Prompt, opts.PromptPrebuilt = req.ReviewType, req.ReviewPrompt, true
	opts.BackupAgent, opts.BackupModel = execution.BackupAgent, execution.BackupModel
	if strings.TrimSpace(req.MinSeverity) != "" {
		opts.MinSeverity, err = config.NormalizeMinSeverity(req.MinSeverity)
		if err != nil {
			return storage.EnqueueOpts{}, err
		}
	}
	frozen.SuppliedReviewSettings = *req.ReviewSettings
	if err := snapshotSuppliedReviewSettings(&opts, frozen); err != nil {
		return storage.EnqueueOpts{}, err
	}
	return opts, nil
}
