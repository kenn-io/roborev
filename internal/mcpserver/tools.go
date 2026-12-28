package mcpserver

import (
	"cmp"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

const (
	defaultJobLimit     = 50
	maxJobLimit         = 500
	maxOutputLines      = 2000
	defaultSearchLimit  = 20
	maxSearchLimit      = 100
	maxSearchQueryRunes = 2000
)

type statusInput struct{}

// statusOutput is the subset of the daemon status that is useful to an
// agent. It avoids types (UUIDs, nested snooze rows) whose generated JSON
// schema does not match their JSON encoding.
type statusOutput struct {
	Version        string `json:"version"`
	QueuedJobs     int    `json:"queued_jobs"`
	RunningJobs    int    `json:"running_jobs"`
	CompletedJobs  int    `json:"completed_jobs"`
	FailedJobs     int    `json:"failed_jobs"`
	CanceledJobs   int    `json:"canceled_jobs"`
	AppliedJobs    int    `json:"applied_jobs"`
	RebasedJobs    int    `json:"rebased_jobs"`
	SkippedJobs    int    `json:"skipped_jobs"`
	ActiveWorkers  int    `json:"active_workers"`
	MaxWorkers     int    `json:"max_workers"`
	QueuePaused    bool   `json:"queue_paused"`
	UpdateDraining bool   `json:"update_draining"`
	MachineID      string `json:"machine_id,omitempty"`
}

type listReposInput struct {
	Prefix string `json:"prefix,omitempty" jsonschema:"only repositories whose root path starts with this prefix"`
	Branch string `json:"branch,omitempty" jsonschema:"only repositories with jobs on this branch"`
}

type listReposOutput struct {
	Repos []listing.RepoWithCount `json:"repos"`
}

type listBranchesInput struct {
	RepoPath string `json:"repo_path" jsonschema:"repository root_path from roborev_list_repos"`
}

type listBranchesOutput struct {
	Branches []listing.BranchWithCount `json:"branches"`
}

type listJobsInput struct {
	PanelRun            string `json:"panel_run,omitempty" jsonschema:"panel_run_uuid of one run to list its synthesis and all members"`
	IncludePanelMembers bool   `json:"include_panel_members,omitempty" jsonschema:"include voting and non-voting members alongside synthesis jobs across runs"`

	RepoPath string `json:"repo_path,omitempty" jsonschema:"registered repository root or an absolute path inside its checkout or linked worktree"`
	Branch   string `json:"branch,omitempty" jsonschema:"branch name at enqueue time"`
	Status   string `json:"status,omitempty" jsonschema:"queued, running, done, failed, canceled, applied, rebased, or skipped"`
	JobType  string `json:"job_type,omitempty" jsonschema:"review, range, dirty, task, compact, or fix"`
	Closed   *bool  `json:"closed,omitempty" jsonschema:"true for addressed reviews, false for open reviews"`
	Limit    int    `json:"limit,omitempty" jsonschema:"maximum rows to return; default 50, max 500"`
	Cursor   string `json:"cursor,omitempty" jsonschema:"next_cursor from a previous page"`
}

type jobRow struct {
	PanelRunUUID    string `json:"panel_run_uuid,omitempty"`
	PanelMemberName string `json:"panel_member_name,omitempty"`
	NonVoting       *bool  `json:"non_voting,omitempty" jsonschema:"true for advisory panel members excluded from synthesis"`

	PanelRole     string                 `json:"panel_role,omitempty"`
	WebURL        string                 `json:"web_url,omitempty" jsonschema:"browser URL for this review on its owning daemon; use this URL when linking to the review"`
	ID            int64                  `json:"id"`
	UUID          string                 `json:"uuid,omitempty"`
	RepoPath      string                 `json:"repo_path,omitempty"`
	RepoName      string                 `json:"repo_name,omitempty"`
	GitRef        string                 `json:"git_ref"`
	Branch        string                 `json:"branch,omitempty"`
	CommitSubject string                 `json:"commit_subject,omitempty"`
	Agent         string                 `json:"agent"`
	Model         string                 `json:"model,omitempty"`
	JobType       string                 `json:"job_type"`
	ReviewType    string                 `json:"review_type,omitempty"`
	RubricSHA256  *string                `json:"rubric_sha256,omitempty"`
	Status        string                 `json:"status"`
	SkipReason    string                 `json:"skip_reason,omitempty"`
	Verdict       string                 `json:"verdict,omitempty"`
	Closed        *bool                  `json:"closed,omitempty"`
	FindingCounts *storage.FindingCounts `json:"finding_counts,omitempty"`
	Error         string                 `json:"error,omitempty"`
	EnqueuedAt    time.Time              `json:"enqueued_at"`
	StartedAt     *time.Time             `json:"started_at,omitempty"`
	FinishedAt    *time.Time             `json:"finished_at,omitempty"`
	ParentJobID   *int64                 `json:"parent_job_id,omitempty"`
}

type listJobsOutput struct {
	Jobs       []jobRow `json:"jobs"`
	HasMore    bool     `json:"has_more"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

type reviewRefInput struct {
	JobID int64  `json:"job_id,omitempty" jsonschema:"review job id; takes precedence over sha"`
	SHA   string `json:"sha,omitempty" jsonschema:"commit SHA whose latest review to return"`
}

type reviewOutput struct {
	ReviewState   string                 `json:"review_state,omitempty" jsonschema:"pending, not_queued, failed, canceled, or skipped when the review is not available"`
	Note          string                 `json:"note,omitempty"`
	WebURL        string                 `json:"web_url,omitempty" jsonschema:"browser URL for this review on its owning daemon; use this URL when linking to the review"`
	ID            int64                  `json:"id,omitempty" jsonschema:"review id; unset when review_state is set"`
	JobID         int64                  `json:"job_id,omitempty"`
	Agent         string                 `json:"agent" jsonschema:"review agent; empty when not available"`
	Verdict       string                 `json:"verdict,omitempty"`
	Closed        *bool                  `json:"closed,omitempty" jsonschema:"whether the review is closed; unset when review_state is set"`
	FindingCounts *storage.FindingCounts `json:"finding_counts,omitempty"`
	CreatedAt     time.Time              `json:"created_at,omitzero" jsonschema:"review creation time; unset when review_state is set"`
	Output        string                 `json:"output" jsonschema:"review text; empty when not available"`
	Job           *jobRow                `json:"job,omitempty"`
	// SynthesisJobID is set for a panel member: the synthesis parent to
	// comment on and close instead of the member.
	SynthesisJobID *int64 `json:"synthesis_job_id,omitempty" jsonschema:"for a panel member, the job id of its run's synthesis parent; comment on and close that review, not the member"`
	// PanelMembers is set for a panel's synthesis parent and for each member.
	PanelMembers []panelMemberRow `json:"panel_members,omitempty" jsonschema:"for a panel review, every reviewer in its run, including non-voting members; pass a member's job_id to roborev_get_review to read its own review"`
}

type panelMemberRow struct {
	JobID         int64                  `json:"job_id"`
	Name          string                 `json:"name"`
	Agent         string                 `json:"agent"`
	Model         string                 `json:"model,omitempty"`
	ReviewType    string                 `json:"review_type,omitempty"`
	Status        string                 `json:"status"`
	Verdict       string                 `json:"verdict,omitempty"`
	NonVoting     bool                   `json:"non_voting" jsonschema:"true for advisory members excluded from synthesis"`
	FindingCounts *storage.FindingCounts `json:"finding_counts,omitempty"`
}

type commentRow struct {
	ID        int64     `json:"id"`
	Responder string    `json:"responder"`
	Response  string    `json:"response"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type listCommentsOutput struct {
	Comments []commentRow `json:"comments"`
}

type jobOutputInput struct {
	JobID int64 `json:"job_id" jsonschema:"job id"`
	Tail  int   `json:"tail,omitempty" jsonschema:"return only the last N lines; default and maximum 2000"`
}

type jobOutputResult struct {
	JobID  int64        `json:"job_id"`
	Status string       `json:"status"`
	Lines  []OutputLine `json:"lines"`
	// AvailableLines is the size of the daemon's retained snapshot, not the
	// number of lines the agent produced: running output is bounded by the
	// daemon buffer and persisted logs keep only their tail.
	AvailableLines int  `json:"available_lines"`
	Truncated      bool `json:"truncated" jsonschema:"true when this response omits lines from the daemon snapshot"`
	HasMore        bool `json:"has_more"`
}

type searchInput struct {
	Query   string `json:"query"`
	Mode    string `json:"mode,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Since   string `json:"since,omitempty"`
	Verdict string `json:"verdict,omitempty"`
	State   string `json:"state,omitempty"`
	Limit   *int   `json:"limit,omitempty"`
}

// readToolAnnotations describes retrieval from the daemon. Search may also
// send a query to an embedding provider, so it needs an open-world hint.
func readToolAnnotations(openWorld bool) *mcp.ToolAnnotations {
	destructive := false
	return &mcp.ToolAnnotations{
		ReadOnlyHint: true, DestructiveHint: &destructive,
		IdempotentHint: true, OpenWorldHint: &openWorld,
	}
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "roborev_status",
		Description: "Report roborev daemon version, queue counts, and worker usage. " +
			"Call this first to confirm the daemon is reachable.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.status))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "roborev_list_repos",
		Description: "List repositories tracked by roborev with their review job counts. " +
			"Use the returned root_path as repo_path in other tools.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.listRepos))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "roborev_list_branches",
		Description: "List branches with review job counts for one tracked repository.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.listBranches))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "roborev_list_jobs",
		Description: "List review jobs (metadata only, newest first) filtered by repository, " +
			"branch, status, job type, or closed state. Panels show only synthesis jobs unless panel_run or include_panel_members is set. Use next_cursor to page.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.listJobs))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "roborev_get_review",
		Description: "Return the full review or analysis output, verdict, and finding counts for a job id " +
			"or the latest review of a commit SHA. When there is no output because the job is queued, running, failed, canceled, or skipped, or no review job matches a commit, return review_state and a note instead of an error. " +
			"For a panel, panel_members lists every reviewer, including non-voting ones.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.getReview))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "roborev_list_comments",
		Description: "List developer responses attached to a review by job id or commit SHA.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.listComments))
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "roborev_get_job_output",
		Description: "Return the last lines of the agent's streamed output for a job, at most 2000. " +
			"available_lines is the size of the daemon's retained snapshot, which is itself bounded, " +
			"so earlier output of very long jobs may be gone. Useful for running or failed jobs; " +
			"completed reviews are better read with roborev_get_review.",
		Annotations: readToolAnnotations(false),
	}, wrapTool(s.getJobOutput))
	s.registerSearchTool()
}

func (s *Server) registerSearchTool() {
	outputSchema, err := jsonschema.For[storage.SearchResponse](&jsonschema.ForOptions{})
	if err != nil {
		panic(fmt.Errorf("build review search output schema: %w", err))
	}
	s.mcp.AddTool(&mcp.Tool{
		Name: "roborev_search_reviews",
		Description: "Search completed review history. Use auto for discovery, lexical for exact paths, " +
			"identifiers, or quoted errors, and semantic for wording-independent retrieval when specifically needed. " +
			"Semantic and hybrid modes may send the query to the configured embedding provider.",
		Annotations: readToolAnnotations(true),
		InputSchema: searchToolInputSchema(), OutputSchema: outputSchema,
	}, s.callSearchTool)
}

func searchToolInputSchema() *jsonschema.Schema {
	minQueryRunes := 1
	maxQueryRunes := maxSearchQueryRunes
	minimumLimit := float64(1)
	maximumLimit := float64(maxSearchLimit)
	return &jsonschema.Schema{
		Type: "object", Required: []string{"query"},
		Properties: map[string]*jsonschema.Schema{
			"query": {
				Type: "string", MinLength: &minQueryRunes, MaxLength: &maxQueryRunes,
				Description: "review search query",
			},
			"mode": {
				Type:    "string",
				Enum:    []any{"auto", "lexical", "hybrid", "semantic"},
				Default: jsonv1.RawMessage(`"auto"`),
			},
			"repo":    {Type: "string", Description: "repository path, name, or registered identity"},
			"branch":  {Type: "string", Description: "exact branch name"},
			"since":   {Type: "string", Description: "positive Go duration or RFC3339 lower bound"},
			"verdict": {Type: "string", Enum: []any{"pass", "fail"}},
			"state": {
				Type:    "string",
				Enum:    []any{"all", "open", "closed"},
				Default: jsonv1.RawMessage(`"all"`),
			},
			"limit": {
				Type:    "integer",
				Minimum: &minimumLimit, Maximum: &maximumLimit,
				Default: jsonv1.RawMessage(`20`),
			},
		},
	}
}

func (s *Server) callSearchTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input searchInput
	if len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			return toolErrorResult(NewError(ErrorCodeInvalidArgument, "search arguments are invalid"))
		}
	}
	output, err := s.search(ctx, input)
	if err != nil {
		return toolErrorResult(err)
	}
	// Review text can hold invalid UTF-8; replace it rather than fail.
	content, err := json.Marshal(output, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil, fmt.Errorf("marshal MCP search output: %w", err)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(content)}},
		StructuredContent: jsonv1.RawMessage(content),
	}, nil
}

type toolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type toolErrorOutput struct {
	Error toolError `json:"error"`
}

// wrapTool adapts a plain handler into the SDK signature, converting errors
// into tool results that carry a stable error code.
func wrapTool[In, Out any](
	fn func(context.Context, In) (Out, error),
) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, err := fn(ctx, in)
		if err == nil {
			return nil, out, nil
		}
		result, resultErr := toolErrorResult(err)
		return result, out, resultErr
	}
}

func toolErrorResult(err error) (*mcp.CallToolResult, error) {
	payload := toolErrorOutput{Error: toolError{Code: errorCode(err), Message: err.Error()}}
	content, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return nil, fmt.Errorf("marshal MCP tool error: %w", marshalErr)
	}
	result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(content)}}}
	result.SetError(err)
	return result, nil
}

func (s *Server) status(ctx context.Context, _ statusInput) (statusOutput, error) {
	status, err := s.backend.Status(ctx)
	if err != nil {
		return statusOutput{}, err
	}
	out := statusOutput{
		Version:        status.Version,
		QueuedJobs:     status.QueuedJobs,
		RunningJobs:    status.RunningJobs,
		CompletedJobs:  status.CompletedJobs,
		FailedJobs:     status.FailedJobs,
		CanceledJobs:   status.CanceledJobs,
		AppliedJobs:    status.AppliedJobs,
		RebasedJobs:    status.RebasedJobs,
		SkippedJobs:    status.SkippedJobs,
		ActiveWorkers:  status.ActiveWorkers,
		MaxWorkers:     status.MaxWorkers,
		QueuePaused:    status.QueuePaused,
		UpdateDraining: status.UpdateDraining,
	}
	if status.MachineID != nil {
		out.MachineID = status.MachineID.String()
	}
	return out, nil
}

func (s *Server) listRepos(ctx context.Context, in listReposInput) (listReposOutput, error) {
	repos, err := s.backend.ListRepos(ctx, ReposQuery{
		Prefix: strings.TrimSpace(in.Prefix),
		Branch: strings.TrimSpace(in.Branch),
	})
	if err != nil {
		return listReposOutput{}, err
	}
	if repos == nil {
		repos = []listing.RepoWithCount{}
	}
	return listReposOutput{Repos: repos}, nil
}

func (s *Server) resolveRepoPath(ctx context.Context, path string) (string, error) {
	if !filepath.IsAbs(path) && !storage.IsWindowsAbsPath(path) {
		repo, err := s.backend.GetRepo(ctx, path)
		if errorCode(err) == ErrorCodeNotFound || err == nil && repo.RootPath != path {
			return "", NewError(ErrorCodeInvalidArgument, "repo_path must be an absolute path")
		}
		if err != nil {
			return "", err
		}
		return path, nil
	}
	return s.registeredCheckout(ctx, path)
}

func (s *Server) lookupRepoRoot(ctx context.Context, candidate string) (string, error) {
	repo, err := s.backend.GetRepo(ctx, candidate)
	if errorCode(err) == ErrorCodeNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return repo.RootPath, nil
}

func (s *Server) registeredCheckout(ctx context.Context, path string) (string, error) {
	root, err := git.ResolveRepoFilter(ctx, path, path, func(candidate string) (string, error) {
		return s.lookupRepoRoot(ctx, candidate)
	})
	if conflict, ok := errors.AsType[*git.RepoConflictError](err); ok {
		return "", NewError(ErrorCodeInvalidArgument, conflict.Error())
	}
	if err == nil && root == "" {
		return "", NewError(ErrorCodeNotFound, "repository not found")
	}
	return root, err
}

func (s *Server) listBranches(ctx context.Context, in listBranchesInput) (listBranchesOutput, error) {
	repoPath := strings.TrimSpace(in.RepoPath)
	if repoPath == "" {
		return listBranchesOutput{}, NewError(ErrorCodeInvalidArgument, "repo_path is required")
	}
	repoPath, err := s.resolveRepoPath(ctx, repoPath)
	if err != nil {
		return listBranchesOutput{}, err
	}
	branches, err := s.backend.ListBranches(ctx, repoPath)
	if err != nil {
		return listBranchesOutput{}, err
	}
	if branches == nil {
		branches = []listing.BranchWithCount{}
	}
	return listBranchesOutput{Branches: branches}, nil
}

func (s *Server) listJobs(ctx context.Context, in listJobsInput) (listJobsOutput, error) {
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = defaultJobLimit
	case limit > maxJobLimit:
		limit = maxJobLimit
	}
	path := strings.TrimSpace(in.RepoPath)
	if path != "" {
		var err error
		path, err = s.resolveRepoPath(ctx, path)
		if err != nil {
			return listJobsOutput{}, err
		}
	}
	query := JobsQuery{
		IncludePanelMembers: in.IncludePanelMembers,

		RepoPath: path,
		Branch:   strings.TrimSpace(in.Branch),
		Status:   strings.TrimSpace(in.Status),
		JobType:  strings.TrimSpace(in.JobType),
		Closed:   in.Closed,
		Limit:    limit,
		Cursor:   strings.TrimSpace(in.Cursor),
	}
	if in.PanelRun != "" {
		run, err := uuid.Parse(strings.TrimSpace(in.PanelRun)) //nolint:forbidigo // MCP tool input is a UUID string.
		if err != nil || run == uuid.Nil() {
			return listJobsOutput{}, NewError(ErrorCodeInvalidArgument, "panel_run must be a non-zero UUID")
		}
		query.PanelRun = run
	}
	page, err := s.backend.ListJobs(ctx, query)
	if err != nil {
		return listJobsOutput{}, err
	}
	out := listJobsOutput{
		Jobs:       make([]jobRow, 0, len(page.Jobs)),
		HasMore:    page.HasMore,
		NextCursor: page.NextCursor,
	}
	for i := range page.Jobs {
		out.Jobs = append(out.Jobs, newJobRow(&page.Jobs[i]))
	}
	return out, nil
}

func (s *Server) getReview(ctx context.Context, in reviewRefInput) (reviewOutput, error) {
	ref, err := in.ref()
	if err != nil {
		return reviewOutput{}, err
	}
	review, err := s.backend.GetReview(ctx, ref)
	if errorCode(err) == ErrorCodeNotFound {
		job, lookupErr := s.resolveJob(ctx, ref, isSHAReviewJob)
		if lookupErr != nil {
			return reviewOutput{}, lookupErr
		}
		switch {
		case job == nil && ref.JobID <= 0:
			return reviewOutput{ReviewState: "not_queued", Note: "No review job matches this exact reference. If it's an abbreviated commit ID, try again with the full SHA. A job may not have been queued yet; try again later, though it may never be queued."}, nil
		case job != nil:
			if job.Status != storage.JobStatusDone {
				out := unavailableReview(job)
				if err := s.addPanel(ctx, &out, job); err != nil {
					return reviewOutput{}, err
				}
				return out, nil
			}
			review, err = s.backend.GetReview(ctx, ref)
		}
	}
	if err != nil {
		return reviewOutput{}, err
	}
	out := reviewOutput{
		WebURL:    review.WebURL,
		ID:        review.ID,
		JobID:     review.JobID,
		Agent:     review.Agent,
		Closed:    &review.Closed,
		CreatedAt: review.CreatedAt,
		Output:    review.Output,
	}
	if review.Job != nil {
		row := newJobRow(review.Job)
		if err := s.addPanel(ctx, &out, review.Job); err != nil {
			return reviewOutput{}, err
		}
		out.Job = &row
		out.Verdict = row.Verdict
		out.FindingCounts = row.FindingCounts
	}
	if out.FindingCounts == nil {
		out.FindingCounts = storage.FindingCountsFromStructured(review.StructuredOutput)
	}
	if out.Verdict == "" && review.VerdictBool != nil {
		if *review.VerdictBool == 1 {
			out.Verdict = "pass"
		} else {
			out.Verdict = "fail"
		}
	}
	return out, nil
}

// unavailableReview describes a review job that has no review to return:
// pending while queued or running, otherwise in the job's terminal state.
func unavailableReview(job *storage.ReviewJob) reviewOutput {
	row := newJobRow(job)
	out := reviewOutput{ReviewState: "pending", JobID: job.ID, Agent: job.Agent, WebURL: job.WebURL, Job: &row}
	switch job.Status {
	case storage.JobStatusQueued, storage.JobStatusRunning:
		out.Note = "The job is still queued or running. Call roborev_get_review again once job.status is done."
	default:
		out.ReviewState = string(job.Status)
		out.Note = "This job ended with no final output. job.error or job.skip_reason gives the reason if one was recorded."
	}
	return out
}

// addPanel lists the reviewers of job's panel run in configured order, and
// names the synthesis parent when job is a member. It does nothing for a job
// outside a panel.
func (s *Server) addPanel(ctx context.Context, out *reviewOutput, job *storage.ReviewJob) error {
	if job.PanelRunUUID == nil || job.PanelRole == "" {
		return nil
	}
	run := *job.PanelRunUUID
	page, err := s.backend.ListJobs(ctx, JobsQuery{PanelRun: run})
	if err != nil {
		return err
	}
	slices.SortFunc(page.Jobs, func(a, b storage.ReviewJob) int {
		return cmp.Or(cmp.Compare(a.PanelMemberIndex, b.PanelMemberIndex), cmp.Compare(a.ID, b.ID))
	})
	for i := range page.Jobs {
		peer := &page.Jobs[i]
		if peer.PanelRunUUID == nil || *peer.PanelRunUUID != run {
			continue
		}
		switch peer.PanelRole {
		case storage.PanelRoleSynthesis:
			if job.PanelRole == storage.PanelRoleMember {
				out.SynthesisJobID = &peer.ID
			}
		case storage.PanelRoleMember:
			out.PanelMembers = append(out.PanelMembers, panelMemberRow{
				JobID: peer.ID, Name: peer.PanelMemberName, Agent: peer.Agent, Model: peer.Model,
				ReviewType: peer.ReviewType, Status: string(peer.Status), Verdict: verdictLabel(peer.Verdict),
				NonVoting: peer.NonVoting, FindingCounts: peer.FindingCounts,
			})
		}
	}
	return nil
}

func (s *Server) listComments(ctx context.Context, in reviewRefInput) (listCommentsOutput, error) {
	ref, err := in.ref()
	if err != nil {
		return listCommentsOutput{}, err
	}
	responses, err := s.allComments(ctx, ref)
	if err != nil {
		return listCommentsOutput{}, err
	}
	out := listCommentsOutput{Comments: make([]commentRow, 0, len(responses))}
	for _, r := range responses {
		out.Comments = append(out.Comments, commentRow{
			ID:        r.ID,
			Responder: r.Responder,
			Response:  r.Response,
			Source:    r.Source,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

func (s *Server) getJobOutput(ctx context.Context, in jobOutputInput) (jobOutputResult, error) {
	if in.JobID <= 0 {
		return jobOutputResult{}, NewError(ErrorCodeInvalidArgument, "job_id is required")
	}
	output, err := s.backend.GetJobOutput(ctx, in.JobID)
	if err != nil {
		return jobOutputResult{}, err
	}
	lines := output.Lines
	total := len(lines)
	keep := maxOutputLines
	if in.Tail > 0 && in.Tail < keep {
		keep = in.Tail
	}
	truncated := false
	if len(lines) > keep {
		lines = lines[len(lines)-keep:]
		truncated = true
	}
	if lines == nil {
		lines = []OutputLine{}
	}
	return jobOutputResult{
		JobID:          output.JobID,
		Status:         output.Status,
		Lines:          lines,
		AvailableLines: total,
		Truncated:      truncated,
		HasMore:        output.HasMore,
	}, nil
}

func (s *Server) search(ctx context.Context, in searchInput) (storage.SearchResponse, error) {
	query, err := normalizeSearchInput(in)
	if err != nil {
		return storage.SearchResponse{}, err
	}
	result, err := s.backend.Search(ctx, query)
	if err != nil {
		return storage.SearchResponse{}, privateSearchError(err)
	}
	if result.Hits == nil {
		result.Hits = []storage.SearchHit{}
	}
	return result, nil
}

func normalizeSearchInput(in searchInput) (SearchQuery, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument, "query is required")
	}
	if utf8.RuneCountInString(query) > maxSearchQueryRunes {
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument,
			fmt.Sprintf("query must be at most %d UTF-8 runes", maxSearchQueryRunes))
	}
	mode := in.Mode
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "lexical", "hybrid", "semantic":
	default:
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument,
			"mode must be auto, lexical, hybrid, or semantic")
	}
	state := in.State
	if state == "" {
		state = "all"
	}
	switch state {
	case "all", "open", "closed":
	default:
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument,
			"state must be all, open, or closed")
	}
	if in.Verdict != "" && in.Verdict != "pass" && in.Verdict != "fail" {
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument, "verdict must be pass or fail")
	}
	since := strings.TrimSpace(in.Since)
	if since != "" {
		if duration, parseErr := time.ParseDuration(since); parseErr != nil || duration <= 0 {
			if _, timestampErr := time.Parse(time.RFC3339, since); timestampErr != nil {
				return SearchQuery{}, NewError(ErrorCodeInvalidArgument,
					"since must be a positive Go duration or RFC3339 timestamp")
			}
		}
	}
	limit := defaultSearchLimit
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > maxSearchLimit {
		return SearchQuery{}, NewError(ErrorCodeInvalidArgument, "limit must be between 1 and 100")
	}
	return SearchQuery{
		Query: query, Mode: mode, Repo: strings.TrimSpace(in.Repo), Branch: in.Branch,
		Since: since, Verdict: in.Verdict, State: state, Limit: limit,
	}, nil
}

// isRepoNameAmbiguityMessage recognizes the daemon's catalog diagnostic so MCP
// can preserve checkout paths while still hiding arbitrary backend errors.
func isRepoNameAmbiguityMessage(message string) bool {
	return strings.HasPrefix(message, `repository name "`) &&
		strings.Contains(message, "\" is ambiguous; use a repository path:\n  ")
}

func privateSearchError(err error) error {
	backendErr, ok := errors.AsType[*Error](err)
	if !ok {
		return NewError(ErrorCodeInternal, "review search failed")
	}
	switch backendErr.Code {
	case ErrorCodeInvalidArgument:
		if backendErr.Message == "repository not found" || backendErr.Message == "search request is invalid" || isRepoNameAmbiguityMessage(backendErr.Message) {
			return NewError(ErrorCodeInvalidArgument, backendErr.Message)
		}
		return NewError(ErrorCodeInvalidArgument, "search request is invalid")
	case ErrorCodeUnavailable:
		if strings.HasPrefix(backendErr.Message, "no embedding API key (") {
			return NewError(ErrorCodeUnavailable, "no embedding API key")
		}
		switch backendErr.Message {
		case "embeddings are not configured", "semantic search is unavailable",
			"semantic candidate ceiling exhausted", "review search is unavailable",
			"roborev daemon is unavailable", "no embedding API key",
			"embedding authentication rejected (401)", "embedding authentication rejected (403)":
			return NewError(ErrorCodeUnavailable, backendErr.Message)
		default:
			return NewError(ErrorCodeUnavailable, "review search is unavailable")
		}
	case ErrorCodeInternal:
		if backendErr.Message == "invalid response from roborev daemon" {
			return NewError(ErrorCodeInternal, backendErr.Message)
		}
		return NewError(ErrorCodeInternal, "review search failed")
	default:
		return NewError(ErrorCodeInternal, "review search failed")
	}
}

// allComments merges job-linked comments with legacy commit-linked comments
// for the same review job, so callers see the full conversation regardless
// of which linkage each comment used. Linkage comes from the job row rather
// than the review, so an archived review awaiting conversion still yields
// its comments. Backend failures propagate; only a missing job falls back to
// the direct lookup, where legacy commit comments may still exist.
func (s *Server) allComments(ctx context.Context, ref ReviewRef) ([]storage.Response, error) {
	job, err := s.resolveJob(ctx, ref, isCanonicalReviewJob)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return s.backend.ListComments(ctx, CommentRef{JobID: ref.JobID, SHA: ref.SHA})
	}
	responses, err := s.backend.ListComments(ctx, CommentRef{JobID: job.ID})
	if err != nil {
		return nil, err
	}
	commitID, sha := job.LegacyCommentLookupTarget()
	if commitID == 0 && sha == "" {
		return responses, nil
	}
	legacy, err := s.backend.ListComments(ctx, CommentRef{CommitID: commitID, SHA: sha})
	if err != nil {
		if errorCode(err) == ErrorCodeNotFound {
			return responses, nil
		}
		return nil, err
	}
	return storage.MergeResponses(responses, legacy), nil
}

// resolveJob finds the job a review reference points at: the job itself by
// ID, or the newest job matching the selection rule for a commit SHA.
// It returns nil without error when no job matches.
func (s *Server) resolveJob(ctx context.Context, ref ReviewRef, matches func(*storage.ReviewJob) bool) (*storage.ReviewJob, error) {
	if ref.JobID > 0 {
		page, err := s.backend.ListJobs(ctx, JobsQuery{ID: ref.JobID, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(page.Jobs) == 0 {
			return nil, nil
		}
		return &page.Jobs[0], nil
	}
	query := JobsQuery{GitRef: ref.SHA, Limit: defaultJobLimit}
	for {
		page, err := s.backend.ListJobs(ctx, query)
		if err != nil {
			return nil, err
		}
		for i := range page.Jobs {
			job := &page.Jobs[i]
			if job.Source == storage.JobSourceAutoDesign {
				continue
			}
			if matches(job) {
				return job, nil
			}
		}
		if !page.HasMore || page.NextCursor == "" {
			return nil, nil
		}
		query.Cursor = page.NextCursor
	}
}

// isCanonicalReviewJob follows ReviewJob's review classification, including
// its legacy empty-type fallback, while also accepting compact and synthesis
// jobs that produce canonical review documents.
func isCanonicalReviewJob(job *storage.ReviewJob) bool {
	if job.PanelRole == storage.PanelRoleMember {
		return false
	}
	return job.IsReviewJob() || job.JobType == storage.JobTypeCompact ||
		job.IsSynthesisJob()
}

// isSHAReviewJob matches GetReviewByCommitSHA's job type and panel filters.
func isSHAReviewJob(job *storage.ReviewJob) bool {
	if job.PanelRole == storage.PanelRoleMember {
		return false
	}
	switch job.JobType {
	case storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty, storage.JobTypeSynthesis, storage.JobTypeCompact:
		return true
	default:
		return false
	}
}

func (in reviewRefInput) ref() (ReviewRef, error) {
	sha := strings.TrimSpace(in.SHA)
	if in.JobID <= 0 && sha == "" {
		return ReviewRef{}, NewError(ErrorCodeInvalidArgument, "job_id or sha is required")
	}
	return ReviewRef{JobID: in.JobID, SHA: sha}, nil
}

func newJobRow(job *storage.ReviewJob) jobRow {
	row := jobRow{
		PanelRole:     job.PanelRole,
		WebURL:        job.WebURL,
		ID:            job.ID,
		RepoPath:      job.RepoPath,
		RepoName:      job.RepoName,
		GitRef:        job.GitRef,
		Branch:        job.Branch,
		CommitSubject: job.CommitSubject,
		Agent:         job.Agent,
		Model:         job.Model,
		JobType:       job.JobType,
		ReviewType:    job.ReviewType,
		RubricSHA256:  job.RubricSHA256,
		Status:        string(job.Status),
		SkipReason:    job.SkipReason,
		Verdict:       verdictLabel(job.Verdict),
		Closed:        job.Closed,
		FindingCounts: job.FindingCounts,
		Error:         job.Error,
		EnqueuedAt:    job.EnqueuedAt,
		StartedAt:     job.StartedAt,
		FinishedAt:    job.FinishedAt,
		ParentJobID:   job.ParentJobID,
	}
	if job.UUID != nil {
		row.UUID = job.UUID.String()
	}
	if job.PanelRunUUID != nil {
		row.PanelRunUUID = job.PanelRunUUID.String()
	}
	if job.PanelRole == storage.PanelRoleMember {
		row.PanelMemberName = job.PanelMemberName
		row.NonVoting = &job.NonVoting
	}
	return row
}

func verdictLabel(verdict *string) string {
	if verdict == nil {
		return ""
	}
	switch storage.Verdict(*verdict) {
	case storage.VerdictPass:
		return "pass"
	case storage.VerdictFail:
		return "fail"
	default:
		return *verdict
	}
}
