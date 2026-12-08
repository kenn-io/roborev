package daemon

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
)

type KataComment struct {
	Backlinks          []gen.CommentLink `json:"backlinks,omitempty"`
	BacklinksTruncated *bool             `json:"backlinks_truncated,omitempty"`

	UID        string     `json:"uid"`
	Handle     *string    `json:"handle,omitempty"`
	Body       string     `json:"body"`
	Author     string     `json:"author"`
	Teammate   *string    `json:"teammate,omitempty"`
	ReplyToUID *string    `json:"reply_to_uid,omitempty"`
	ReplyKind  *string    `json:"reply_kind,omitempty"`
	EditedAt   *time.Time `json:"edited_at,omitempty"`
}
type KataRoot struct {
	Position    int          `json:"position"`
	EndPosition *int         `json:"end_position,omitempty"`
	State       string       `json:"state"`
	Comment     *KataComment `json:"comment,omitempty"`
}
type KataPublicationBody struct {
	ReviewUUID    string        `json:"review_uuid"`
	DocumentHash  string        `json:"document_hash"`
	State         string        `json:"state"`
	Expired       bool          `json:"expired"`
	Policy        string        `json:"policy,omitempty"`
	DestinationID string        `json:"destination_id,omitempty"`
	ProjectUID    string        `json:"project_uid,omitempty"`
	Project       string        `json:"project,omitempty"`
	IssueUID      string        `json:"issue_uid,omitempty"`
	IssueShortID  string        `json:"issue_short_id,omitempty"`
	IssueAuthor   string        `json:"issue_author,omitempty"`
	IssueTeammate *string       `json:"issue_teammate,omitempty"`
	Roots         []KataRoot    `json:"roots"`
	Comments      []KataComment `json:"comments"`
	Message       string        `json:"message,omitempty"`
}
type KataPublicationInput struct {
	JobID      int64     `query:"job_id" minimum:"1" doc:"Review job; may be combined with review_uuid to bind the review identity"`
	ReviewUUID uuid.UUID `query:"review_uuid" doc:"Review UUID"`
	Issue      string    `query:"issue" doc:"Kata issue short ID, UID, or project#short ID; excludes job_id and review_uuid"`
	Project    string    `query:"project" doc:"Kata project for a bare issue ref"`
}
type KataPublicationRequest struct {
	JobID    int64  `json:"job_id" minimum:"1"`
	Findings string `json:"findings,omitempty"`
}
type (
	KataPublishInput      struct{ Body KataPublicationRequest }
	KataPublicationOutput struct{ Body KataPublicationBody }
)

func kataComment(c gen.CommentOut) KataComment {
	return KataComment{UID: c.UID, Handle: c.Handle, Body: c.Body, Author: c.Author, Teammate: c.Teammate, ReplyToUID: c.ReplyToUID, ReplyKind: c.ReplyKind, EditedAt: c.EditedAt, Backlinks: c.Backlinks, BacklinksTruncated: c.BacklinksTruncated}
}

func kataPublicationBody(status *KataPublicationStatus) KataPublicationBody {
	body := KataPublicationBody{ReviewUUID: status.ReviewUUID.String(), DocumentHash: status.DocumentHash, State: status.State, DestinationID: status.DestinationID, ProjectUID: status.Project.UID, Project: status.Project.Name, Roots: []KataRoot{}, Comments: []KataComment{}}
	if status.Issue != nil {
		issue := status.Issue.Issue
		body.IssueUID, body.IssueShortID, body.IssueAuthor, body.IssueTeammate = issue.UID, issue.ShortID, issue.Author, issue.Teammate
		if envelope, err := kata.ReadPublicationEnvelope(issue.Metadata); err == nil {
			body.Policy = envelope.Policy
		}
		for _, comment := range status.Issue.Comments {
			body.Comments = append(body.Comments, kataComment(comment))
		}
	}
	for _, root := range status.Roots {
		r := KataRoot{Position: root.Position, EndPosition: root.EndPosition, State: root.State}
		if root.Comment != nil {
			c := kataComment(*root.Comment)
			r.Comment = &c
		}
		body.Roots = append(body.Roots, r)
	}
	return body
}

func (s *Server) publicationResult(ctx context.Context, id int64, status *KataPublicationStatus, err error) (*KataPublicationOutput, error) {
	if status == nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("review not found")
		}
		if err != nil {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error500InternalServerError("publication unavailable")
	}
	body := kataPublicationBody(status)
	review, reviewErr := s.db.GetReviewByJobIDContext(ctx, id)
	if reviewErr == nil {
		body.Expired = !time.Now().Add(kata.DefaultRequestTimeout).Before(review.CreatedAt.Add(7 * 24 * time.Hour))
	}
	record, recordErr := s.db.GetKataPublication(ctx, id)
	if recordErr == nil && record.Marker != nil && body.Policy == "" {
		body.Policy = record.Marker.Policy
	}
	if err != nil {
		body.Message = err.Error()
	}
	return &KataPublicationOutput{Body: body}, nil
}

func (s *Server) humaKataPublication(ctx context.Context, in *KataPublicationInput) (*KataPublicationOutput, error) {
	hasReview := in.JobID != 0 || in.ReviewUUID != uuid.Nil()
	switch {
	case in.Issue != "" && hasReview:
		return nil, huma.Error400BadRequest("issue cannot be combined with job_id or review_uuid")
	case in.Issue != "":
		return s.kataIssueDiscussion(ctx, in.Issue, in.Project)
	case in.Project != "":
		return nil, huma.Error400BadRequest("project requires issue")
	case !hasReview:
		return nil, huma.Error400BadRequest("select a job_id, review_uuid, or issue")
	case in.JobID < 0:
		return nil, huma.Error400BadRequest("job_id must be positive")
	}
	if !s.configWatcher.Config().Integrations.Kata.Enabled {
		return nil, kataConnectionDisabled()
	}
	if in.JobID == 0 {
		record, err := s.db.GetKataPublicationByUUID(ctx, in.ReviewUUID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("review not found")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError("review lookup failed")
		}
		in.JobID = record.JobID
	}
	if s.hookRunner == nil || s.hookRunner.publisher == nil {
		return nil, huma.Error503ServiceUnavailable("Kata publication unavailable")
	}
	status, err := s.hookRunner.publisher.Inspect(ctx, in.JobID)
	// A rerun or sync can replace the job's review; its discussion belongs
	// to the new review, not the one the caller selected.
	if status != nil && in.ReviewUUID != uuid.Nil() && status.ReviewUUID != in.ReviewUUID {
		return nil, huma.Error409Conflict("review identity changed")
	}
	return s.publicationResult(ctx, in.JobID, status, err)
}

// kataIssueDiscussion presents an explicit issue's thread in the publication
// shape. Comments that may be incomplete are reported as unavailable.
func (s *Server) kataIssueDiscussion(ctx context.Context, ref, project string) (*KataPublicationOutput, error) {
	out, err := s.humaKataIssue(ctx, &KataIssueInput{Ref: ref, Project: project})
	if err != nil {
		return nil, err
	}
	issue := out.Body
	body := KataPublicationBody{
		State: "complete", Project: issue.Project, ProjectUID: issue.ProjectUID, DestinationID: issue.DestinationID,
		IssueUID: issue.UID, IssueShortID: issue.ShortID, IssueAuthor: issue.Author, IssueTeammate: issue.Teammate,
		Roots: append([]KataRoot{}, issue.Roots...), Comments: append([]KataComment{}, issue.Comments...),
	}
	if issue.Envelope != nil {
		body.ReviewUUID = issue.Envelope.ReviewUUID.String() //nolint:forbidigo // JSON response text boundary.
		body.DocumentHash, body.Policy = issue.Envelope.DocumentHash, issue.Envelope.Policy
	}
	// As with a job read, any finding that is not complete leaves it partial.
	for _, root := range body.Roots {
		if root.State != "complete" {
			body.State = "partial"
		}
	}
	// Older servers and the plain-issue fallback cannot say whether every
	// comment was returned.
	if issue.CommentsComplete == nil || !*issue.CommentsComplete {
		body.State, body.Message = "unavailable", "Kata comment completeness is unknown"
	}
	return &KataPublicationOutput{Body: body}, nil
}

func (s *Server) humaKataPublish(ctx context.Context, in *KataPublishInput) (*KataPublicationOutput, error) {
	req := in.Body
	if s.hookRunner == nil || s.hookRunner.publisher == nil {
		return nil, huma.Error503ServiceUnavailable("Kata publication unavailable")
	}
	if req.JobID <= 0 {
		return nil, huma.Error400BadRequest("job_id must be positive")
	}
	if req.Findings != "" && req.Findings != "comments" && req.Findings != "summary" {
		return nil, huma.Error400BadRequest("findings must be comments or summary")
	}
	record, err := s.db.GetKataPublication(ctx, req.JobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, huma.Error404NotFound("review not found")
	}
	if err != nil {
		return nil, huma.Error409Conflict(err.Error())
	}
	if record.Marker != nil && req.Findings != "" && req.Findings != record.Marker.Policy {
		return nil, huma.Error409Conflict("saved publication policy cannot be changed")
	}
	review, err := s.db.GetReviewByJobIDContext(ctx, req.JobID)
	if err != nil {
		return nil, huma.Error404NotFound("review not found")
	}
	if !time.Now().Add(kata.DefaultRequestTimeout).Before(review.CreatedAt.Add(7 * 24 * time.Hour)) {
		status, inspectErr := s.hookRunner.publisher.Inspect(ctx, req.JobID)
		if inspectErr == nil && (status == nil || status.State != "complete") {
			inspectErr = errors.New("kata publication window expired")
		}
		return s.publicationResult(ctx, req.JobID, status, inspectErr)
	}
	policy := ""
	if record.Marker == nil {
		if req.Findings == "" {
			return nil, huma.Error400BadRequest("findings is required for an unmarked review")
		}
		policy = req.Findings
	}
	status, err := s.hookRunner.publishKataManual(ctx, req.JobID, policy)
	return s.publicationResult(ctx, req.JobID, status, err)
}

// KataLinkPeer identifies a related Kata issue.
type KataLinkPeer struct {
	ShortID     string `json:"short_id"`
	Project     string `json:"project,omitempty"`
	QualifiedID string `json:"qualified_id,omitempty"`
	Status      string `json:"status,omitempty"`
}

// KataIssue is a Kata issue read back through the daemon's connection,
// including the publication envelope and finding comments it carries.
type KataIssue struct {
	UID              string                    `json:"uid,omitempty"`
	Author           string                    `json:"author,omitempty"`
	Teammate         *string                   `json:"teammate,omitempty"`
	Project          string                    `json:"project,omitempty"`
	ReplyTeammate    string                    `json:"reply_teammate,omitempty"`
	ProjectUID       string                    `json:"project_uid,omitempty"`
	DestinationID    string                    `json:"destination_id,omitempty"`
	Metadata         map[string]any            `json:"metadata,omitempty"`
	Comments         []KataComment             `json:"comments,omitempty"`
	CommentsComplete *bool                     `json:"comments_complete,omitempty"`
	Envelope         *kata.PublicationEnvelope `json:"publication_envelope,omitempty"`
	Roots            []KataRoot                `json:"roots,omitempty"`
	ShortID          string                    `json:"short_id"`
	QualifiedID      string                    `json:"qualified_id"`
	Title            string                    `json:"title"`
	Body             string                    `json:"body"`
	Status           string                    `json:"status"`
	Labels           []string                  `json:"labels"`
	Parent           *KataLinkPeer             `json:"parent,omitempty"`
	Blocks           []KataLinkPeer            `json:"blocks,omitempty"`
	BlockedBy        []KataLinkPeer            `json:"blocked_by,omitempty"`
	Related          []KataLinkPeer            `json:"related,omitempty"`
}

// KataIssueInput holds query parameters for GET /api/kata/issue.
type KataIssueInput struct {
	Ref     string `query:"ref" required:"true" doc:"Issue short ID, UID, or project#short ID"`
	Project string `query:"project" doc:"Project for a bare ref; empty selects the default project"`
}

// KataIssueOutput is the response for GET /api/kata/issue.
type KataIssueOutput struct{ Body KataIssue }

// kataProxyError turns a Kata failure into the daemon's response.
func kataProxyError(err error) error {
	switch {
	case errors.Is(err, kata.ErrNoBinding):
		return huma.Error404NotFound("no Kata project is selected: name one, or set integrations.kata.default_project")
	case errors.Is(err, kata.ErrProjectNotFound), errors.Is(err, kata.ErrNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, kata.ErrRequestRejected):
		return huma.Error400BadRequest(err.Error())
	}
	return huma.NewError(http.StatusBadGateway, "the daemon could not complete the Kata request: "+err.Error())
}

// KataConnectionDisabledDetail is the 409 detail for a daemon whose Kata API
// connection is off; prompt readers treat it as having no discussion to read.
const KataConnectionDisabledDetail = "the Kata API connection is not enabled; set [integrations.kata] in the daemon's config"

func kataConnectionDisabled() error {
	return huma.Error409Conflict(KataConnectionDisabledDetail)
}

// kataProxyClient builds the daemon's Kata client from one config snapshot, so
// a caller can compare the same snapshot before it writes.
func kataProxyClient(cfg config.KataIntegrationConfig) (*kata.APIClient, error) {
	if !cfg.Enabled {
		return nil, kataConnectionDisabled()
	}
	client, err := kata.NewAPIClient("", cfg)
	if err != nil {
		return nil, huma.NewError(http.StatusBadGateway, "the Kata connection is misconfigured: "+err.Error())
	}
	return client, nil
}

func kataIssueFromClient(issue kata.Issue) KataIssue {
	return KataIssue{
		ShortID: issue.ShortID, QualifiedID: issue.QualifiedID, Title: issue.Title, Body: issue.Body,
		Status: issue.Status, Labels: issue.Labels, Parent: kataPeer(issue.Parent),
		Blocks: kataPeers(issue.Blocks), BlockedBy: kataPeers(issue.BlockedBy), Related: kataPeers(issue.Related),
	}
}

func kataPeer(peer *kata.LinkPeer) *KataLinkPeer {
	if peer == nil {
		return nil
	}
	return &KataLinkPeer{ShortID: peer.ShortID, Project: peer.Project, QualifiedID: peer.QualifiedID, Status: peer.Status}
}

func kataPeers(peers []kata.LinkPeer) []KataLinkPeer {
	var out []KataLinkPeer
	for i := range peers {
		out = append(out, *kataPeer(&peers[i]))
	}
	return out
}

// humaKataIssue reads one issue back through the daemon's connection. The
// daemon's own directory names no workspace, so a bare ref uses the named
// project or the configured default project.
func (s *Server) humaKataIssue(ctx context.Context, in *KataIssueInput) (*KataIssueOutput, error) {
	ref := strings.TrimSpace(in.Ref)
	project := strings.TrimSpace(in.Project)
	if refProject, _, qualified := strings.Cut(ref, "#"); qualified && project != "" && refProject != project {
		return nil, huma.Error400BadRequest("qualified issue ref and project disagree")
	}
	cfg := s.configWatcher.Config().Integrations.Kata
	if !cfg.Enabled {
		return nil, kataConnectionDisabled()
	}
	if project == "" && !strings.Contains(ref, "#") {
		project = strings.TrimSpace(cfg.DefaultProject)
	}
	if project != "" && !strings.Contains(ref, "#") {
		ref = project + "#" + ref
	}
	client, err := kataProxyClient(cfg)
	if err != nil {
		return nil, err
	}
	projectName := project
	issueRef := ref
	if named, rest, qualified := strings.Cut(ref, "#"); qualified {
		if named == "" {
			return nil, huma.Error400BadRequest("empty project in issue reference")
		}
		projectName, issueRef = named, rest
	}
	destination, err := client.ResolvePublicationProject(ctx, projectName)
	var full kata.PublicationIssue
	if err == nil {
		full, err = client.ShowPublicationIssue(ctx, destination, issueRef)
	}
	if errors.Is(err, kata.ErrIncompatible) || errors.Is(err, kata.ErrProjectNotFound) || errors.Is(err, kata.ErrPublicationIdentityMismatch) {
		issue, showErr := client.Show(ctx, ref)
		if showErr != nil {
			return nil, kataProxyError(showErr)
		}
		return &KataIssueOutput{Body: kataIssueFromClient(issue)}, nil
	}
	if err != nil {
		return nil, kataProxyError(err)
	}
	result := kataIssueFromClient(full.Legacy)
	result.UID = full.Issue.UID
	result.Project = destination.Name
	result.ReplyTeammate = cfg.ResolvedTeammate()
	result.Author, result.Teammate = full.Issue.Author, full.Issue.Teammate
	result.ProjectUID = destination.UID
	result.DestinationID = kataDestinationID(client.PublicationEndpoint(), destination.UID)
	result.Metadata = full.Issue.Metadata
	result.CommentsComplete = new(!full.Truncated)
	for _, comment := range full.Comments {
		result.Comments = append(result.Comments, kataComment(comment))
	}
	if err := presentKataEnvelope(&result, full); err != nil {
		return nil, kataProxyError(err)
	}
	return &KataIssueOutput{Body: result}, nil
}

// presentKataEnvelope adds a readable v1 envelope and its roots to the issue.
// Ordinary or malformed metadata leaves the issue unannotated, but a
// recognized future version is refused so its roots are not misreported.
func presentKataEnvelope(result *KataIssue, full kata.PublicationIssue) error {
	envelope, err := kata.ReadPublicationEnvelope(full.Issue.Metadata)
	if errors.Is(err, kata.ErrUnsupportedPublicationVersion) {
		return err
	}
	if err != nil {
		return nil
	}
	result.Envelope = &envelope
	for _, root := range kata.ReadPublicationRoots(envelope, full) {
		item := KataRoot{Position: root.Position, EndPosition: root.EndPosition, State: root.State}
		if root.Comment != nil {
			comment := kataComment(*root.Comment)
			item.Comment = &comment
		}
		result.Roots = append(result.Roots, item)
	}
	return nil
}
