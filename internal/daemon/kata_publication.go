package daemon

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/hookrun"
	"go.kenn.io/roborev/internal/daemonapi"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

type KataDiscussionInput struct {
	JobID   int64  `query:"job_id" doc:"Local roborev job ID"`
	Issue   string `query:"issue" doc:"Explicit Kata issue reference (project#short, short ID, or UID)"`
	Workdir string `query:"workdir" doc:"Optional working directory for resolving a bare Kata short ID"`
}

type KataDiscussionOutput struct {
	Body daemonapi.KataDiscussionResponse
}

type KataPublishInput struct {
	Body daemonapi.KataPublishRequest
}

type KataCommentInput struct {
	Body daemonapi.KataCommentRequest
}

type KataCommentOutput struct {
	Body daemonapi.KataCommentResponse
}

func (s *Server) registerKataAPI(api huma.API) {
	huma.Get(api, "/api/kata/discussion", s.humaKataDiscussion, op("kata-discussion", "Inspect Kata finding comments and replies for a review or issue (read-only)", "kata"))
	huma.Post(api, "/api/kata/publish", s.humaKataPublish, op("kata-publish", "Publish or resume Kata finding comments for an eligible failing review", "kata"))
	huma.Post(api, "/api/kata/comment", s.humaKataComment, op("kata-comment", "Send a typed reply to a Kata finding or comment", "kata"))
}

func requireLocalKataCaller(ctx context.Context) error {
	if remoteScoped(ctx) || remoteBrowserPrincipal(ctx) {
		return huma.Error403Forbidden("Kata operations are not available over remote connections")
	}
	return nil
}

func (s *Server) currentKataTime() time.Time {
	if s.kataNow != nil {
		return s.kataNow()
	}
	return time.Now()
}

type kataPublishLock struct {
	mu   sync.Mutex
	refs int
}

func (s *Server) lockKataReview(reviewID uuid.UUID) func() {
	s.kataPublishMu.Lock()
	if s.kataPublishLocks == nil {
		s.kataPublishLocks = map[uuid.UUID]*kataPublishLock{}
	}
	entry := s.kataPublishLocks[reviewID]
	if entry == nil {
		entry = &kataPublishLock{}
		s.kataPublishLocks[reviewID] = entry
	}
	entry.refs++
	s.kataPublishMu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.kataPublishMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(s.kataPublishLocks, reviewID)
		}
		s.kataPublishMu.Unlock()
	}
}

func (s *Server) kataAPIClient(workdir string) (*kata.APIClient, config.KataIntegrationConfig, error) {
	var cfg config.KataIntegrationConfig
	if s.configWatcher != nil && s.configWatcher.Config() != nil {
		cfg = s.configWatcher.Config().Integrations.Kata
	}
	if !cfg.Enabled {
		return nil, cfg, errors.New("kata API connection is not enabled; configure [integrations.kata] enabled = true")
	}
	client, err := kata.NewAPIClient(workdir, cfg)
	if err != nil {
		return nil, cfg, err
	}
	return client, cfg, nil
}

func (s *Server) humaKataDiscussion(ctx context.Context, in *KataDiscussionInput) (*KataDiscussionOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	hasJob := in.JobID > 0
	issueRef := strings.TrimSpace(in.Issue)
	hasIssue := issueRef != ""
	if hasJob == hasIssue {
		return nil, huma.Error400BadRequest("provide exactly one of job_id or issue")
	}
	if hasIssue {
		resp, err := s.readKataIssueDiscussion(ctx, strings.TrimSpace(in.Workdir), issueRef)
		if err != nil {
			return nil, mapKataHumaError(err)
		}
		return &KataDiscussionOutput{Body: resp}, nil
	}
	resp, err := s.readKataJobDiscussion(ctx, in.JobID)
	if err != nil {
		return nil, mapKataHumaError(err)
	}
	return &KataDiscussionOutput{Body: resp}, nil
}

func (s *Server) humaKataPublish(ctx context.Context, in *KataPublishInput) (*KataDiscussionOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	if in.Body.JobID <= 0 {
		return nil, huma.Error400BadRequest("job_id must be positive")
	}
	job, err := s.db.GetJobByIDContext(ctx, in.Body.JobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("job not found")
		}
		return nil, huma.Error500InternalServerError("load job", err)
	}
	hook, workdir, err := s.resolveMatchingKataPublicationHook(job)
	if err != nil {
		return nil, err
	}
	resp, err := s.publishJobToKata(ctx, job.ID, hook, workdir)
	if err != nil {
		return nil, mapKataHumaError(err)
	}
	return &KataDiscussionOutput{Body: resp}, nil
}

func (s *Server) humaKataComment(ctx context.Context, in *KataCommentInput) (*KataCommentOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	req := in.Body
	hasJob := req.JobID > 0
	issueRef := strings.TrimSpace(req.Issue)
	hasIssue := issueRef != ""
	if hasJob == hasIssue {
		return nil, huma.Error400BadRequest("provide exactly one of job_id or issue")
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	var kataKind gen.CommentRequestBodyKind
	switch kind {
	case "reply":
		kataKind = gen.Reply
	case "confirm":
		kataKind = gen.Confirm
	case "refute":
		kataKind = gen.Refute
	case "supersede":
		kataKind = gen.Supersede
	default:
		return nil, huma.Error400BadRequest("kind must be reply, confirm, refute, or supersede")
	}
	targetRef := strings.TrimSpace(req.Target)
	if targetRef == "" {
		return nil, huma.Error400BadRequest("target is required")
	}
	if strings.TrimSpace(req.Body) == "" {
		return nil, huma.Error400BadRequest("body is required")
	}
	encodedBody, err := kata.EncodeRefuteReason(kind, req.Body, req.Reason)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	reason := ""
	if req.Reason != nil {
		reason = *req.Reason
	}
	teammateOverride := strings.TrimSpace(req.Teammate)
	if teammateOverride != "" {
		if err := config.ValidateKataTeammate(teammateOverride); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
	}

	workdir := strings.TrimSpace(req.Workdir)
	var reviewID uuid.UUID
	var findingCount int
	var shown *gen.ShowIssueResponseBody
	var projectName string

	if hasJob {
		job, review, doc, err := s.loadReviewForKata(ctx, req.JobID)
		if err != nil {
			return nil, mapKataHumaError(err)
		}
		workdir = effectiveJobWorkdir(job)
		apiClient, kataCfg, err := s.kataAPIClient(workdir)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if _, err := apiClient.EnsurePublicationSchema(ctx); err != nil {
			return nil, mapKataHumaError(err)
		}
		if review.UUID != nil {
			reviewID = *review.UUID
		}
		if doc != nil {
			findingCount = len(doc.Findings)
		}
		lookup, err := s.findIssueForReview(ctx, apiClient, req.JobID, review)
		if err != nil {
			return nil, mapKataHumaError(err)
		}
		if lookup.deletedPin {
			return nil, huma.Error404NotFound(fmt.Sprintf("pinned Kata issue %s was deleted or is no longer accessible", lookup.localState.IssueUID))
		}
		if lookup.shown == nil {
			return nil, huma.Error404NotFound("no published Kata issue found for this review")
		}
		out, err := postKataReply(ctx, apiClient, kataCfg, lookup.shown, lookup.projectName, reviewID, findingCount, targetRef, kataKind, reason, teammateOverride, encodedBody, req.Force)
		if err != nil {
			return nil, mapKataHumaError(err)
		}
		return &KataCommentOutput{Body: out}, nil
	}

	apiClient, kataCfg, err := s.kataAPIClient(workdir)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	shown, projectName, err = apiClient.ShowIssueThread(ctx, issueRef)
	if err != nil {
		return nil, mapKataHumaError(err)
	}
	out, err := postKataReply(ctx, apiClient, kataCfg, shown, projectName, uuid.Nil(), 0, targetRef, kataKind, reason, teammateOverride, encodedBody, req.Force)
	if err != nil {
		return nil, mapKataHumaError(err)
	}
	return &KataCommentOutput{Body: out}, nil
}

func postKataReply(
	ctx context.Context,
	apiClient *kata.APIClient,
	kataCfg config.KataIntegrationConfig,
	shown *gen.ShowIssueResponseBody,
	projectName string,
	reviewID uuid.UUID,
	findingCount int,
	targetRef string,
	kind gen.CommentRequestBodyKind,
	reason string,
	teammateOverride string,
	body string,
	force bool,
) (daemonapi.KataCommentResponse, error) {
	// Let Kata check idempotency receipts before enforcing open-issue status so
	// retries of an already-committed reply succeed even if the issue closed.
	truncated := shown.CommentsTruncated != nil && *shown.CommentsTruncated
	analysis := kata.AnalyzeThread(reviewID, findingCount, shown.Issue, shown.Comments, truncated)
	target, err := kata.ResolveReplyTarget(analysis, shown.Comments, targetRef)
	if err != nil {
		return daemonapi.KataCommentResponse{}, err
	}
	teammate := teammateOverride
	if teammate == "" {
		teammate = kataCfg.ResolvedTeammate()
	}
	commentReq := gen.CommentRequestBody{
		Actor:    new(kata.WriteActor),
		Teammate: &teammate,
		Body:     body,
		ReplyTo:  &target.UID,
		Kind:     &kind,
	}
	if force {
		commentReq.Force = new(true)
	}
	key := kata.ReplyIdempotencyKey(shown.Issue.UID, target.UID, teammate, string(kind), body, force)
	posted, err := apiClient.CreateComment(ctx, shown.Issue.ProjectID, shown.Issue.UID, commentReq, key)
	if err != nil {
		return daemonapi.KataCommentResponse{}, err
	}
	issueRef := shown.Issue.ShortID
	if projectName != "" && issueRef != "" {
		issueRef = projectName + "#" + issueRef
	}
	return daemonapi.KataCommentResponse{
		IssueUID:   shown.Issue.UID,
		IssueRef:   issueRef,
		Project:    projectName,
		CommentUID: posted.Comment.UID,
		Author:     posted.Comment.Author,
		Teammate:   events.DerefString(posted.Comment.Teammate),
		Kind:       string(kind),
		Reason:     reason,
		ReplyToUID: target.UID,
		Changed:    posted.Changed,
	}, nil
}

// publishJobFromHook is invoked by HookRunner on a matching review.completed
// hook with findings = "comments" or "summary". It runs under the hook runner's
// daemon-lifetime context so large reviews are not cut off by a 30s timeout.
func (s *Server) publishJobFromHook(ctx context.Context, hook config.HookConfig, event daemonapi.Event, workdir string) {
	resp, err := s.publishJobToKata(ctx, event.JobID, hook, workdir)
	if err != nil {
		log.Printf("kata publication hook (job %d): %v", event.JobID, err)
		return
	}
	if resp.Message != "" {
		log.Printf("kata publication hook (job %d, issue %s): %s", event.JobID, resp.IssueShortID, resp.Message)
		return
	}
	log.Printf("kata publication hook: published %d finding(s) on %s (job %d)", len(resp.Roots), resp.IssueShortID, event.JobID)
}

func (s *Server) publishJobToKata(ctx context.Context, jobID int64, hook config.HookConfig, workdir string) (daemonapi.KataDiscussionResponse, error) {
	policy := strings.TrimSpace(hook.Findings)
	if policy != config.KataFindingsComments && policy != config.KataFindingsSummary {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: unsupported findings policy %q", kata.ErrRequestRejected, policy)
	}

	job, review, doc, err := s.loadReviewForKata(ctx, jobID)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	if err := checkPublishEligibility(job, review, doc); err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	reviewID := *review.UUID
	unlock := s.lockKataReview(reviewID)
	defer unlock()

	// Re-read inside the per-review lock in case a rerun replaced or deleted the review.
	job, review, doc, err = s.loadReviewForKata(ctx, jobID)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	if err := checkPublishEligibility(job, review, doc); err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	if *review.UUID != reviewID {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: review changed while waiting to publish", kata.ErrConflict)
	}

	if workdir == "" {
		workdir = effectiveJobWorkdir(job)
	}
	apiClient, kataCfg, err := s.kataAPIClient(workdir)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: %w", kata.ErrRequestRejected, err)
	}
	projectID, projectName, err := apiClient.ResolvePublicationProject(ctx, hook.Project, true)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}

	localState, err := s.db.GetReviewKataPublicationByUUID(ctx, jobID, reviewID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: review changed while publishing", kata.ErrConflict)
		}
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("read local kata publication state: %w", err)
	}
	if localState.Policy != "" && localState.Policy != policy {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: review was authorized with findings = %q, not %q", kata.ErrConflict, localState.Policy, policy)
	}

	repoName := job.RepoName
	if repoName == "" && job.RepoPath != "" {
		repoName = filepath.Base(job.RepoPath)
	}
	shortRef := gitpkg.ShortSHA(hookrun.ReviewedHead(job.GitRef))
	issueReq := kata.BuildPublicationIssue(reviewID, repoName, shortRef, policy, len(doc.Findings), hook.Labels, hook.Priority)
	if err := kata.CheckRequestBodyLimit(issueReq); err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	teammate := kataCfg.ResolvedTeammate()
	commentReqs := make([]gen.CommentRequestBody, len(doc.Findings))
	for i, finding := range doc.Findings {
		commentReqs[i] = gen.CommentRequestBody{
			Actor:    new(kata.WriteActor),
			Teammate: &teammate,
			Body:     kata.BuildFindingCommentBody(reviewID, i, finding, policy),
		}
		if err := kata.CheckRequestBodyLimit(commentReqs[i]); err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
	}

	checkWindow := func() error {
		if !review.CreatedAt.IsZero() && s.currentKataTime().Sub(review.CreatedAt) > kata.PublicationRetryWindow {
			return fmt.Errorf("%w: review exceeded the 7-day Kata publication window; inspection remains read-only", kata.ErrConflict)
		}
		return nil
	}

	var shown *gen.ShowIssueResponseBody
	if localState.IssueUID != "" {
		shown, err = apiClient.ShowIssueByUID(ctx, localState.IssueUID)
		if err != nil {
			if errors.Is(err, kata.ErrNotFound) {
				return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: pinned Kata issue %s was deleted or is no longer accessible; refusing to recreate", kata.ErrConflict, localState.IssueUID)
			}
			return daemonapi.KataDiscussionResponse{}, err
		}
		if err := verifyIssueMatchesPublication(shown.Issue, reviewID, projectID, policy); err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
		if localState.Policy == "" {
			if err := s.db.SetReviewKataPublication(ctx, jobID, reviewID, policy, ""); err != nil {
				return daemonapi.KataDiscussionResponse{}, fmt.Errorf("record kata publication policy: %w", err)
			}
		}
	} else {
		existing, err := apiClient.FindReviewIssue(ctx, reviewID)
		if err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
		var issueUID string
		if existing != nil {
			if existing.ProjectID != projectID {
				return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: existing Kata issue %s belongs to project %q, not %q", kata.ErrConflict, existing.ShortID, existing.ProjectName, projectName)
			}
			issueUID = existing.UID
		} else {
			if err := checkWindow(); err != nil {
				return daemonapi.KataDiscussionResponse{}, err
			}
			// Record authorization before creating a new issue so an
			// interrupted first create can be resumed without changing policy.
			if localState.Policy == "" {
				if err := s.db.SetReviewKataPublication(ctx, jobID, reviewID, policy, ""); err != nil {
					return daemonapi.KataDiscussionResponse{}, fmt.Errorf("record kata publication policy: %w", err)
				}
			}
			created, createErr := apiClient.CreatePublicationIssue(ctx, projectID, issueReq, kata.IssueIdempotencyKey(reviewID))
			if createErr != nil {
				if errors.Is(createErr, kata.ErrConflict) {
					// On 409 idempotency_mismatch or concurrent creation, search
					// again rather than minting a new key.
					existing, findErr := apiClient.FindReviewIssue(ctx, reviewID)
					if findErr != nil || existing == nil {
						return daemonapi.KataDiscussionResponse{}, createErr
					}
					if existing.ProjectID != projectID {
						return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: existing Kata issue %s belongs to project %q, not %q", kata.ErrConflict, existing.ShortID, existing.ProjectName, projectName)
					}
					issueUID = existing.UID
				} else {
					return daemonapi.KataDiscussionResponse{}, createErr
				}
			} else {
				issueUID = created.Issue.UID
			}
		}
		shown, err = apiClient.ShowIssueByUID(ctx, issueUID)
		if err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
		if err := verifyIssueMatchesPublication(shown.Issue, reviewID, projectID, policy); err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
		if err := s.db.SetReviewKataPublication(ctx, jobID, reviewID, policy, issueUID); err != nil {
			return daemonapi.KataDiscussionResponse{}, fmt.Errorf("record kata issue UID: %w", err)
		}
	}

	truncated := shown.CommentsTruncated != nil && *shown.CommentsTruncated
	analysis := kata.AnalyzeThread(reviewID, len(doc.Findings), shown.Issue, shown.Comments, truncated)
	missing := analysis.MissingPositions()
	if len(missing) > 0 {
		if analysis.BlockedReason != "" {
			return buildDiscussionResponse(jobID, review, doc, shown, projectName, analysis, s.currentKataTime()), nil
		}
		if shown.Issue.Status != "open" {
			analysis.BlockedReason = fmt.Sprintf("Kata issue %s is %s; refusing to post remaining findings", shown.Issue.ShortID, shown.Issue.Status)
			return buildDiscussionResponse(jobID, review, doc, shown, projectName, analysis, s.currentKataTime()), nil
		}
		for _, pos := range missing {
			if err := checkWindow(); err != nil {
				return daemonapi.KataDiscussionResponse{}, err
			}
			posted, err := apiClient.CreateComment(ctx, projectID, shown.Issue.UID, commentReqs[pos], kata.FindingIdempotencyKey(reviewID, pos))
			if err != nil {
				return daemonapi.KataDiscussionResponse{}, err
			}
			if shown.Issue.Author != "" && posted.Comment.Author != "" && posted.Comment.Author != shown.Issue.Author {
				return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: Kata authenticated this comment as %q, which differs from the issue author %q; resume with the original Kata credential", kata.ErrConflict, posted.Comment.Author, shown.Issue.Author)
			}
		}
		shown, err = apiClient.ShowIssueByUID(ctx, shown.Issue.UID)
		if err != nil {
			return daemonapi.KataDiscussionResponse{}, err
		}
		truncated = shown.CommentsTruncated != nil && *shown.CommentsTruncated
		analysis = kata.AnalyzeThread(reviewID, len(doc.Findings), shown.Issue, shown.Comments, truncated)
	}
	return buildDiscussionResponse(jobID, review, doc, shown, projectName, analysis, s.currentKataTime()), nil
}

func (s *Server) readKataJobDiscussion(ctx context.Context, jobID int64) (daemonapi.KataDiscussionResponse, error) {
	job, review, doc, err := s.loadReviewForKata(ctx, jobID)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	now := s.currentKataTime()
	expired := !review.CreatedAt.IsZero() && now.Sub(review.CreatedAt) > kata.PublicationRetryWindow

	apiClient, _, err := s.kataAPIClient(effectiveJobWorkdir(job))
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: %w", kata.ErrRequestRejected, err)
	}
	if _, err := apiClient.EnsurePublicationSchema(ctx); err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}

	lookup, err := s.findIssueForReview(ctx, apiClient, jobID, review)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	if lookup.deletedPin {
		return daemonapi.KataDiscussionResponse{
			State:      "deleted",
			Expired:    expired,
			Policy:     lookup.localState.Policy,
			JobID:      jobID,
			ReviewUUID: review.UUID,
			IssueUID:   lookup.localState.IssueUID,
			Roots:      []kata.FindingRoot{},
			Message:    fmt.Sprintf("pinned Kata issue %s was deleted or is no longer accessible", lookup.localState.IssueUID),
		}, nil
	}
	if lookup.shown == nil {
		msg := ""
		if lookup.localState.Policy != "" && !expired {
			msg = fmt.Sprintf("publication was authorized but has not created an issue yet; run `roborev kata create %d` to resume", jobID)
		}
		return daemonapi.KataDiscussionResponse{
			State:      "not_published",
			Expired:    expired,
			Policy:     lookup.localState.Policy,
			JobID:      jobID,
			ReviewUUID: review.UUID,
			Roots:      []kata.FindingRoot{},
			Message:    msg,
		}, nil
	}
	findingCount := 0
	if doc != nil {
		findingCount = len(doc.Findings)
	}
	truncated := lookup.shown.CommentsTruncated != nil && *lookup.shown.CommentsTruncated
	analysis := kata.AnalyzeThread(*review.UUID, findingCount, lookup.shown.Issue, lookup.shown.Comments, truncated)
	return buildDiscussionResponse(jobID, review, doc, lookup.shown, lookup.projectName, analysis, now), nil
}

func (s *Server) readKataIssueDiscussion(ctx context.Context, workdir, ref string) (daemonapi.KataDiscussionResponse, error) {
	apiClient, _, err := s.kataAPIClient(workdir)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, fmt.Errorf("%w: %w", kata.ErrRequestRejected, err)
	}
	shown, projectName, err := apiClient.ShowIssueThread(ctx, ref)
	if err != nil {
		return daemonapi.KataDiscussionResponse{}, err
	}
	truncated := shown.CommentsTruncated != nil && *shown.CommentsTruncated
	analysis := kata.AnalyzeThread(uuid.Nil(), 0, shown.Issue, shown.Comments, truncated)
	return buildDiscussionResponse(0, nil, nil, shown, projectName, analysis, s.currentKataTime()), nil
}

type reviewIssueLookup struct {
	localState  storage.KataPublicationState
	shown       *gen.ShowIssueResponseBody
	projectName string
	deletedPin  bool
}

func (s *Server) findIssueForReview(ctx context.Context, apiClient *kata.APIClient, jobID int64, review *storage.Review) (reviewIssueLookup, error) {
	if review == nil || review.UUID == nil {
		return reviewIssueLookup{}, nil
	}
	return s.findReviewIssue(ctx, apiClient, jobID, *review.UUID, true)
}

func (s *Server) findReviewIssue(ctx context.Context, apiClient *kata.APIClient, jobID int64, reviewID uuid.UUID, resolveProject bool) (reviewIssueLookup, error) {
	localState, err := s.db.GetReviewKataPublicationByUUID(ctx, jobID, reviewID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewIssueLookup{}, fmt.Errorf("%w: review changed during Kata lookup", kata.ErrConflict)
		}
		return reviewIssueLookup{}, fmt.Errorf("read local kata publication state: %w", err)
	}
	res := reviewIssueLookup{localState: localState}
	if localState.IssueUID != "" {
		shown, showErr := apiClient.ShowIssueByUID(ctx, localState.IssueUID)
		if showErr != nil {
			if errors.Is(showErr, kata.ErrNotFound) {
				res.deletedPin = true
				return res, nil
			}
			return reviewIssueLookup{}, showErr
		}
		if resolveProject {
			projectName, nameErr := apiClient.ProjectName(ctx, shown.Issue.ProjectID)
			if nameErr != nil {
				log.Printf("kata issue lookup (job %d): resolve project %d name: %v", jobID, shown.Issue.ProjectID, nameErr)
			}
			res.projectName = projectName
		}
		res.shown = shown
		return res, nil
	}
	found, err := apiClient.FindReviewIssue(ctx, reviewID)
	if err != nil || found == nil {
		return res, err
	}
	shown, err := apiClient.ShowIssueByUID(ctx, found.UID)
	if err != nil {
		return reviewIssueLookup{}, err
	}
	res.shown = shown
	res.projectName = found.ProjectName
	return res, nil
}

// fetchKataDiscussionForPrompt performs a best-effort, strictly read-only Kata
// discussion lookup for background fix jobs. CI reviews and disabled Kata
// connections return "".
func (s *Server) fetchKataDiscussionForPrompt(ctx context.Context, job *storage.ReviewJob, review *storage.Review) string {
	if job == nil || review == nil || job.IsCIReview() || review.UUID == nil || review.Verdict() != "F" {
		return ""
	}
	if s.configWatcher == nil || s.configWatcher.Config() == nil || !s.configWatcher.Config().Integrations.Kata.Enabled {
		return ""
	}
	doc, ok := decodeReviewDocument(review)
	if !ok || len(doc.Findings) == 0 {
		return ""
	}
	apiClient, _, err := s.kataAPIClient(effectiveJobWorkdir(job))
	if err != nil {
		log.Printf("fix job for parent %d: kata client unavailable: %v", job.ID, err)
		return ""
	}
	if _, err := apiClient.EnsurePublicationSchema(ctx); err != nil {
		log.Printf("fix job for parent %d: kata discussion skipped: %v", job.ID, err)
		return ""
	}
	lookup, err := s.findIssueForReview(ctx, apiClient, job.ID, review)
	if err != nil {
		log.Printf("fix job for parent %d: kata discussion lookup failed: %v", job.ID, err)
		return ""
	}
	if lookup.shown == nil {
		return ""
	}
	truncated := lookup.shown.CommentsTruncated != nil && *lookup.shown.CommentsTruncated
	analysis := kata.AnalyzeThread(*review.UUID, len(doc.Findings), lookup.shown.Issue, lookup.shown.Comments, truncated)
	return prompt.FormatKataDiscussion(analysis, doc)
}

func buildDiscussionResponse(
	jobID int64,
	review *storage.Review,
	doc *structuredreview.Document,
	shown *gen.ShowIssueResponseBody,
	projectName string,
	analysis kata.ThreadAnalysis,
	now time.Time,
) daemonapi.KataDiscussionResponse {
	resp := daemonapi.KataDiscussionResponse{
		Policy:          analysis.Policy,
		JobID:           jobID,
		Project:         projectName,
		IssueUID:        shown.Issue.UID,
		IssueShortID:    shown.Issue.ShortID,
		IssueStatus:     shown.Issue.Status,
		IssueTitle:      shown.Issue.Title,
		Roots:           analysis.Roots,
		GeneralComments: analysis.GeneralComments,
		PromptText:      prompt.FormatKataDiscussion(analysis, doc),
	}
	if resp.Roots == nil {
		resp.Roots = []kata.FindingRoot{}
	}
	if analysis.ReviewUUID != uuid.Nil() {
		id := analysis.ReviewUUID
		resp.ReviewUUID = &id
	}
	if review != nil && !review.CreatedAt.IsZero() {
		resp.Expired = now.Sub(review.CreatedAt) > kata.PublicationRetryWindow
	}
	missing := analysis.MissingPositions()
	switch {
	case len(analysis.Roots) == 0:
		resp.State = "issue"
		if analysis.Truncated {
			resp.Message = analysis.BlockedReason
		}
	case analysis.Truncated:
		resp.State = "partial"
		resp.Message = analysis.BlockedReason
	case analysis.HasAmbiguousRoots():
		resp.State = "partial"
		resp.Message = analysis.BlockedReason
		if resp.Message == "" {
			resp.Message = "duplicate finding root comments found on this Kata issue"
		}
	case len(missing) > 0:
		resp.State = "partial"
		if analysis.BlockedReason != "" {
			resp.Message = analysis.BlockedReason
		} else if jobID > 0 && !resp.Expired {
			resp.Message = fmt.Sprintf("%d of %d finding(s) not yet published; run `roborev kata create %d` to resume", len(missing), len(analysis.Roots), jobID)
		} else {
			resp.Message = fmt.Sprintf("%d of %d finding(s) not published", len(missing), len(analysis.Roots))
		}
	default:
		resp.State = "complete"
	}
	return resp
}

func (s *Server) loadReviewForKata(ctx context.Context, jobID int64) (*storage.ReviewJob, *storage.Review, *structuredreview.Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	review, err := s.db.GetReviewByJobID(jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, fmt.Errorf("%w: review for job %d not found", kata.ErrNotFound, jobID)
		}
		return nil, nil, nil, err
	}
	doc, _ := decodeReviewDocument(review)
	return review.Job, review, doc, nil
}

func decodeReviewDocument(review *storage.Review) (*structuredreview.Document, bool) {
	if review == nil || review.StructuredOutput == nil {
		return nil, false
	}
	raw, err := json.Marshal(review.StructuredOutput)
	if err != nil {
		return nil, false
	}
	doc, err := structuredreview.Decode(raw)
	if err != nil || doc.Legacy != nil {
		return nil, false
	}
	return &doc, true
}

func checkPublishEligibility(job *storage.ReviewJob, review *storage.Review, doc *structuredreview.Document) error {
	if job.IsCIReview() {
		return fmt.Errorf("%w: CI reviews are excluded from Kata finding publication", kata.ErrRequestRejected)
	}
	if job.PanelRole == storage.PanelRoleMember {
		return fmt.Errorf("%w: panel member reviews are excluded; publish the synthesis review instead", kata.ErrRequestRejected)
	}
	if job.Source == storage.JobSourceRebuttal {
		return fmt.Errorf("%w: rebuttal jobs are excluded from Kata finding publication", kata.ErrRequestRejected)
	}
	if review.Verdict() != "F" {
		return fmt.Errorf("%w: only failing reviews can publish finding comments", kata.ErrRequestRejected)
	}
	if review.UUID == nil {
		return fmt.Errorf("%w: review has no UUID", kata.ErrRequestRejected)
	}
	if doc == nil || len(doc.Findings) == 0 {
		return fmt.Errorf("%w: review has no structured findings to publish", kata.ErrRequestRejected)
	}
	return nil
}

func verifyIssueMatchesPublication(issue gen.ShowIssueOut, expectedReviewID uuid.UUID, expectedProjectID int64, expectedPolicy string) error {
	if issue.ProjectID != expectedProjectID {
		return fmt.Errorf("%w: Kata issue %s is in a different project", kata.ErrConflict, issue.ShortID)
	}
	if got, ok := issue.Metadata[kata.MetaReviewUUID].(string); ok && got != "" && !strings.EqualFold(got, expectedReviewID.String()) {
		return fmt.Errorf("%w: Kata issue %s belongs to a different review (%s)", kata.ErrConflict, issue.ShortID, got)
	}
	if got, ok := issue.Metadata[kata.MetaPolicy].(string); ok && got != "" && got != expectedPolicy {
		return fmt.Errorf("%w: Kata issue %s was published with policy %q, not %q", kata.ErrConflict, issue.ShortID, got, expectedPolicy)
	}
	return nil
}

func effectiveJobWorkdir(job *storage.ReviewJob) string {
	if job == nil {
		return ""
	}
	if job.WorktreePath != "" && job.RepoPath != "" && gitpkg.ValidateWorktreeForRepo(job.WorktreePath, job.RepoPath) {
		return job.WorktreePath
	}
	return job.RepoPath
}

func (s *Server) resolveMatchingKataPublicationHook(job *storage.ReviewJob) (config.HookConfig, string, error) {
	var cfg *config.Config
	if s.configWatcher != nil {
		cfg = s.configWatcher.Config()
	}
	workdir := effectiveJobWorkdir(job)
	hooks := hookrun.CollectConfiguredHooks(cfg, workdir, events.HasSuppliedReviewSettings(job))
	chosen, ok, err := hookrun.SelectKataPublicationHook(hooks, job.HookBranch(), job.Source)
	if err != nil {
		return config.HookConfig{}, "", mapKataHumaError(err)
	}
	if !ok {
		return config.HookConfig{}, "", huma.Error400BadRequest("no configured Kata hook with findings = \"comments\" or \"summary\" matches this review")
	}
	return chosen, workdir, nil
}

func mapKataHumaError(err error) error {
	if _, ok := errors.AsType[huma.StatusError](err); ok {
		return err
	}
	msg := err.Error()
	switch {
	case errors.Is(err, kata.ErrNotFound), errors.Is(err, kata.ErrProjectNotFound):
		return huma.Error404NotFound(msg)
	case errors.Is(err, kata.ErrConflict):
		return huma.Error409Conflict(msg)
	case errors.Is(err, kata.ErrAuthenticationRequired):
		return huma.Error401Unauthorized(msg)
	case errors.Is(err, kata.ErrRequestRejected), errors.Is(err, kata.ErrInsecureEndpoint), errors.Is(err, kata.ErrNoBinding), errors.Is(err, kata.ErrInvalidBinding):
		return huma.Error400BadRequest(msg)
	case errors.Is(err, kata.ErrUnreachable), errors.Is(err, kata.ErrIncompatible):
		return huma.Error502BadGateway(msg)
	default:
		return huma.Error500InternalServerError(msg)
	}
}
