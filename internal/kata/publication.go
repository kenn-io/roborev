package kata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	gen "go.kenn.io/kata/pkg/client/generated"
	"golang.org/x/net/http/httpguts"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/pkg/structuredreview"
)

const (
	// PublicationAPISchemaVersion is the minimum Kata API schema that supports
	// typed comment replies, comment handles, reply_to_uid, and edited_at
	// (Kata v0.24.0 cmd/kata/api_compat.go).
	PublicationAPISchemaVersion = "0.28.0"

	// PublicationMaxBodyBytes matches Huma v2.41.0's default op.MaxBodyBytes
	// (huma.go:1626), which Kata v0.24.0 uses on issue and comment routes.
	// Huma rejects request bodies strictly larger than this limit.
	PublicationMaxBodyBytes = 1 << 20

	// PublicationRetryWindow matches Kata v0.24.0's 7-day idempotency window
	// (internal/daemon/handlers_issues.go:1553). Every write within this window
	// after review creation is replay-safe.
	PublicationRetryWindow = 7 * 24 * time.Hour

	// Metadata keys stored on published Kata issues for cross-machine lookup.
	MetaReviewUUID   = "roborev.review_uuid"
	MetaPolicy       = "roborev.policy"
	MetaFindingCount = "roborev.finding_count"
)

// FindingReply is a single Kata comment in a finding's discussion thread.
type FindingReply struct {
	UID           string     `json:"uid"`
	Handle        string     `json:"handle,omitempty"`
	Author        string     `json:"author"`
	Teammate      string     `json:"teammate,omitempty"`
	Kind          string     `json:"kind,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	ReasonState   string     `json:"reason_state,omitempty"`
	ReplyToUID    string     `json:"reply_to_uid,omitempty"`
	ReplyToHandle string     `json:"reply_to_handle,omitempty"`
	Body          string     `json:"body"`
	Evidence      string     `json:"evidence,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	EditedAt      *time.Time `json:"edited_at,omitempty"`
	Backlinks     []string   `json:"backlinks,omitempty"`
}

// FindingRoot represents one published (or missing) finding slot on a Kata issue.
type FindingRoot struct {
	Position  int             `json:"position"` // 0-based finding index
	State     string          `json:"state"`    // "complete" or "missing"
	Comment   *gen.CommentOut `json:"-"`
	UID       string          `json:"uid,omitempty"`
	Handle    string          `json:"handle,omitempty"`
	Author    string          `json:"author,omitempty"`
	Teammate  string          `json:"teammate,omitempty"`
	Body      string          `json:"body,omitempty"`
	Edited    bool            `json:"edited,omitempty"`
	Replies   []FindingReply  `json:"replies,omitempty"`
	Backlinks []string        `json:"backlinks,omitempty"`
}

// ThreadAnalysis summarizes the finding roots, threaded replies, and any
// blocking anomalies observed on a Kata issue.
type ThreadAnalysis struct {
	ReviewUUID      uuid.UUID
	Policy          string
	FindingCount    int
	Roots           []FindingRoot
	GeneralComments []FindingReply
	BlockedReason   string
	Truncated       bool
}

// HasReplies reports whether any finding root has at least one reply.
func (a ThreadAnalysis) HasReplies() bool {
	for _, r := range a.Roots {
		if len(r.Replies) > 0 {
			return true
		}
	}
	return false
}

// HasAmbiguousRoots reports whether any finding slot has multiple top-level
// root comments from the issue author.
func (a ThreadAnalysis) HasAmbiguousRoots() bool {
	for _, r := range a.Roots {
		if r.State == "ambiguous" {
			return true
		}
	}
	return false
}

// MissingPositions returns the 0-based finding indices whose root comments are
// not yet present on the issue.
func (a ThreadAnalysis) MissingPositions() []int {
	var missing []int
	for _, r := range a.Roots {
		if r.State == "missing" {
			missing = append(missing, r.Position)
		}
	}
	return missing
}

// EnsurePublicationSchema checks that the Kata server is reachable and reports
// an API schema supporting finding publication and typed replies.
func (c *APIClient) EnsurePublicationSchema(ctx context.Context) (ServerInfo, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return info, err
	}
	if !schemaAtLeast(info.APISchemaVersion, PublicationAPISchemaVersion) {
		return info, fmt.Errorf("%w: finding publication requires Kata API schema %s (server reports %q)", ErrIncompatible, PublicationAPISchemaVersion, info.APISchemaVersion)
	}
	return info, nil
}

// ResolvePublicationProject resolves the target project once and checks that
// the server meets PublicationAPISchemaVersion.
func (c *APIClient) ResolvePublicationProject(ctx context.Context, project string, useDefault bool) (int64, string, error) {
	id, name, info, err := c.selectProject(ctx, project, useDefault)
	if err != nil {
		return 0, "", err
	}
	if !schemaAtLeast(info.APISchemaVersion, PublicationAPISchemaVersion) {
		return 0, "", fmt.Errorf("%w: finding publication requires Kata API schema %s (server reports %q)", ErrIncompatible, PublicationAPISchemaVersion, info.APISchemaVersion)
	}
	return id, name, nil
}

// FindReviewIssue searches across all visible Kata projects for the issue
// carrying roborev.review_uuid=<reviewUUID>, including closed issues. It
// returns nil, nil when no issue matches and ErrConflict when more than one
// issue matches.
func (c *APIClient) FindReviewIssue(ctx context.Context, reviewUUID uuid.UUID) (*gen.ListGlobalIssueOut, error) {
	if reviewUUID == uuid.Nil() {
		return nil, fmt.Errorf("%w: missing review UUID", ErrRequestRejected)
	}
	query := url.Values{
		"meta":   {MetaReviewUUID + "=" + reviewUUID.String()},
		"status": {""},
		"limit":  {"2"},
	}
	var resp gen.ListAllIssuesResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, "/api/v1/issues", query, nil, nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	want := reviewUUID.String()
	var matches []gen.ListGlobalIssueOut
	for _, issue := range resp.Issues {
		if raw, ok := issue.Metadata[MetaReviewUUID].(string); ok && strings.EqualFold(raw, want) {
			matches = append(matches, issue)
		}
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("%w: multiple Kata issues match review %s", ErrConflict, reviewUUID)
	}
}

// ShowIssueByUID fetches an issue and all its comments across projects by UID.
func (c *APIClient) ShowIssueByUID(ctx context.Context, uid string) (*gen.ShowIssueResponseBody, error) {
	if err := validatePathSegment(uid); err != nil {
		return nil, err
	}
	var resp gen.ShowIssueResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, "/api/v1/issues/"+uid, nil, nil, nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	if resp.Issue.UID == "" || resp.Issue.ProjectID <= 0 {
		return nil, fmt.Errorf("%w: Kata returned incomplete issue identity", ErrInvalidResponse)
	}
	return &resp, nil
}

// ProjectName returns the canonical name of projectID.
func (c *APIClient) ProjectName(ctx context.Context, projectID int64) (string, error) {
	var resp gen.ShowProjectResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, projectPath(projectID), nil, nil, nil, &resp, http.StatusOK); err != nil {
		return "", err
	}
	if resp.Project.ID != projectID || resp.Project.Name == "" {
		return "", fmt.Errorf("%w: Kata returned invalid project details", ErrInvalidResponse)
	}
	return resp.Project.Name, nil
}

// ShowIssueThread resolves an explicit issue ref ("project#short", bound short
// ID, or UID) and returns its full issue + comments along with its project name.
func (c *APIClient) ShowIssueThread(ctx context.Context, ref string) (*gen.ShowIssueResponseBody, string, error) {
	project, id, err := splitRef(ref)
	if err != nil {
		return nil, "", err
	}
	if project != "" {
		projectID, projectName, err := c.ResolvePublicationProject(ctx, project, false)
		if err != nil {
			return nil, "", err
		}
		return c.showProjectIssue(ctx, projectID, projectName, id)
	}
	// Bare ref: try the bound workspace project first; if unbound or not found
	// in the bound project, try global UID lookup.
	projectID, projectName, err := c.ResolvePublicationProject(ctx, "", false)
	if err == nil {
		shown, name, showErr := c.showProjectIssue(ctx, projectID, projectName, id)
		if showErr == nil {
			return shown, name, nil
		}
		if !errors.Is(showErr, ErrNotFound) {
			return nil, "", showErr
		}
		// Fall through to global UID lookup in case the caller supplied an issue
		// UID from another project.
		shown, uidErr := c.ShowIssueByUID(ctx, id)
		if uidErr != nil {
			return nil, "", showErr
		}
		name, err = c.ProjectName(ctx, shown.Issue.ProjectID)
		if err != nil {
			return nil, "", err
		}
		return shown, name, nil
	}
	if !errors.Is(err, ErrNoBinding) {
		return nil, "", err
	}
	if _, err := c.EnsurePublicationSchema(ctx); err != nil {
		return nil, "", err
	}
	shown, err := c.ShowIssueByUID(ctx, id)
	if err != nil {
		return nil, "", err
	}
	name, err := c.ProjectName(ctx, shown.Issue.ProjectID)
	if err != nil {
		return nil, "", err
	}
	return shown, name, nil
}

func (c *APIClient) showProjectIssue(ctx context.Context, projectID int64, projectName, id string) (*gen.ShowIssueResponseBody, string, error) {
	var shown gen.ShowIssueResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, projectPath(projectID)+"/issues/"+id, nil, nil, nil, &shown, http.StatusOK); err != nil {
		return nil, "", err
	}
	if shown.Issue.UID == "" || shown.Issue.ProjectID <= 0 {
		return nil, "", fmt.Errorf("%w: Kata returned incomplete issue identity", ErrInvalidResponse)
	}
	if shown.Issue.ProjectID != projectID {
		name, err := c.ProjectName(ctx, shown.Issue.ProjectID)
		if err != nil {
			return nil, "", err
		}
		projectName = name
	}
	return &shown, projectName, nil
}

// CreatePublicationIssue creates a Kata issue using a prebuilt request body and
// idempotency key without re-probing server health.
func (c *APIClient) CreatePublicationIssue(ctx context.Context, projectID int64, body gen.CreateIssueRequestBody, idempotencyKey string) (gen.MutationResponseBody, error) {
	var out gen.MutationResponseBody
	if err := CheckRequestBodyLimit(body); err != nil {
		return out, err
	}
	if !httpguts.ValidHeaderFieldValue(idempotencyKey) {
		return out, fmt.Errorf("%w: invalid idempotency key", ErrRequestRejected)
	}
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {idempotencyKey}}
	}
	if _, err := c.tr.do(ctx, http.MethodPost, projectPath(projectID)+"/issues", nil, body, header, &out, http.StatusOK, http.StatusCreated); err != nil {
		return out, err
	}
	if out.Issue.UID == "" || out.Issue.ShortID == "" {
		return out, fmt.Errorf("%w: created issue has incomplete identity", ErrInvalidResponse)
	}
	return out, nil
}

// CreateComment posts a top-level or typed reply comment to a Kata issue.
func (c *APIClient) CreateComment(ctx context.Context, projectID int64, issueUID string, body gen.CommentRequestBody, idempotencyKey string) (gen.CommentResponseBody, error) {
	var out gen.CommentResponseBody
	if err := validatePathSegment(issueUID); err != nil {
		return out, err
	}
	if err := CheckRequestBodyLimit(body); err != nil {
		return out, err
	}
	if !httpguts.ValidHeaderFieldValue(idempotencyKey) {
		return out, fmt.Errorf("%w: invalid idempotency key", ErrRequestRejected)
	}
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {idempotencyKey}}
	}
	path := projectPath(projectID) + "/issues/" + issueUID + "/comments"
	if _, err := c.tr.do(ctx, http.MethodPost, path, nil, body, header, &out, http.StatusOK, http.StatusCreated); err != nil {
		return out, err
	}
	if out.Comment.UID == "" {
		return out, fmt.Errorf("%w: created comment has no UID", ErrInvalidResponse)
	}
	return out, nil
}

// CheckRequestBodyLimit verifies the JSON-encoded request fits within Kata's
// 1 MiB body limit so publication fails cleanly before any partial writes.
func CheckRequestBodyLimit(v any) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: encode Kata request: %w", ErrRequestRejected, err)
	}
	if len(encoded) > PublicationMaxBodyBytes {
		return fmt.Errorf("%w: Kata request is %d bytes, exceeding Kata's %d-byte body limit", ErrRequestRejected, len(encoded), PublicationMaxBodyBytes)
	}
	return nil
}

// IssueIdempotencyKey returns the deterministic Kata idempotency key for a
// review's published findings issue.
func IssueIdempotencyKey(reviewUUID uuid.UUID) string {
	return fmt.Sprintf("roborev:review:%s:issue", reviewUUID)
}

// FindingIdempotencyKey returns the deterministic Kata idempotency key for a
// single 0-based finding root comment.
func FindingIdempotencyKey(reviewUUID uuid.UUID, position int) string {
	return fmt.Sprintf("roborev:review:%s:finding:%d", reviewUUID, position)
}

// ReplyIdempotencyKey derives a deterministic Kata idempotency key from the
// reply's target, teammate, kind, body, and force flag so rerunning the exact
// same command replays cleanly within Kata's 7-day idempotency window without
// colliding across teammates or between non-forced and forced overrides.
func ReplyIdempotencyKey(issueUID, targetUID, teammate, kind, body string, force bool) string {
	h := sha256.New()
	forceTag := ""
	if force {
		forceTag = "force"
	}
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s", strings.ToLower(issueUID), strings.ToLower(targetUID), teammate, kind, forceTag, body)
	return "roborev:reply:" + hex.EncodeToString(h.Sum(nil)[:16])
}

// BuildPublicationIssue constructs a deterministic issue-creation payload from
// stored job/review fields only so retries produce identical Kata idempotency
// fingerprints across machines and rebases.
func BuildPublicationIssue(reviewUUID uuid.UUID, repoName, shortRef, policy string, findingCount int, extraLabels []string, priority *int) gen.CreateIssueRequestBody {
	title := "Roborev review findings"
	body := "A roborev review reported findings. Each finding has a separate comment."
	if policy == config.KataFindingsComments {
		switch {
		case repoName != "" && shortRef != "":
			title = fmt.Sprintf("Review findings for %s (%s)", repoName, shortRef)
		case repoName != "":
			title = fmt.Sprintf("Review findings for %s", repoName)
		}
		body = fmt.Sprintf("Structured findings from roborev review %s.\n\nEach finding is posted as a separate comment below.", reviewUUID)
	}
	labels := make([]string, 0, len(extraLabels)+1)
	labels = append(labels, RoborevLabel)
	for _, l := range extraLabels {
		if l != "" && !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	slices.Sort(labels)

	req := gen.CreateIssueRequestBody{
		Actor:    new(WriteActor),
		Title:    title,
		Body:     &body,
		Labels:   labels,
		ForceNew: new(true),
		Metadata: map[string]any{
			MetaReviewUUID:   reviewUUID.String(),
			MetaPolicy:       policy,
			MetaFindingCount: findingCount,
		},
	}
	if priority != nil {
		req.Priority = new(int64(*priority))
	}
	return req
}

// BuildFindingCommentBody renders one finding root comment with its correlation
// marker. Under "summary", no finding text, location, or fix is disclosed.
func BuildFindingCommentBody(reviewUUID uuid.UUID, position int, finding structuredreview.Finding, policy string) string {
	marker := fmt.Sprintf("<!-- roborev:v1 review=%s n=%d -->", reviewUUID, position)
	if policy == config.KataFindingsSummary {
		return fmt.Sprintf("Finding %d from a roborev review.\n\n%s", position+1, marker)
	}
	return strings.TrimRight(finding.Markdown(position+1), "\n") + "\n\n" + marker
}

var findingMarkerRE = regexp.MustCompile(`<!--\s*roborev:v1\s+review=([0-9a-fA-F-]+)\s+n=(-?\d+)\s*-->`)

// StripFindingMarker removes the internal roborev HTML correlation comment from
// a finding root body for human-readable display.
func StripFindingMarker(body string) string {
	return strings.TrimSpace(findingMarkerRE.ReplaceAllString(body, ""))
}

// ParseFindingMarker extracts the single roborev finding marker from a comment
// body. It returns ok=false when no marker exists and err!=nil when a comment
// contains multiple or malformed markers.
func ParseFindingMarker(body string) (reviewUUID uuid.UUID, position int, ok bool, err error) {
	matches := findingMarkerRE.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return uuid.Nil(), 0, false, nil
	}
	if len(matches) > 1 {
		return uuid.Nil(), 0, false, errors.New("comment contains multiple roborev finding markers")
	}
	id, parseErr := uuid.Parse(matches[0][1]) //nolint:forbidigo // Foreign text boundary: HTML comment marker from Kata comment body.
	if parseErr != nil {
		return uuid.Nil(), 0, false, fmt.Errorf("invalid review UUID in finding marker: %w", parseErr)
	}
	pos, posErr := strconv.Atoi(matches[0][2])
	if posErr != nil {
		return uuid.Nil(), 0, false, fmt.Errorf("invalid position in finding marker: %w", posErr)
	}
	return id, pos, true, nil
}

// AmbiguousFindingMarker reports malformed root comments that name this slot.
func AmbiguousFindingMarker(issue gen.ShowIssueOut, comments []gen.CommentOut, position int) bool {
	for _, c := range comments {
		if c.ReplyToUID != nil && *c.ReplyToUID != "" || issue.Author != "" && c.Author != issue.Author {
			continue
		}
		_, _, _, err := ParseFindingMarker(c.Body)
		if err == nil {
			continue
		}
		for _, match := range findingMarkerRE.FindAllStringSubmatch(c.Body, -1) {
			pos, err := strconv.Atoi(match[2])
			if err == nil && pos == position {
				return true
			}
		}
	}
	return false
}

// AnalyzeThread maps top-level finding root comments and threaded replies on a
// Kata issue, and flags any condition that makes resuming publication unsafe.
func AnalyzeThread(reviewUUID uuid.UUID, findingCount int, issue gen.ShowIssueOut, comments []gen.CommentOut, truncated bool) ThreadAnalysis {
	analysis := ThreadAnalysis{
		ReviewUUID:   reviewUUID,
		FindingCount: findingCount,
		Truncated:    truncated,
	}
	if raw, ok := issue.Metadata[MetaPolicy].(string); ok {
		analysis.Policy = raw
	}
	if analysis.ReviewUUID == uuid.Nil() {
		if raw, ok := issue.Metadata[MetaReviewUUID].(string); ok {
			if parsed, err := uuid.Parse(raw); err == nil { //nolint:forbidigo // Foreign text boundary: Kata metadata string value.
				analysis.ReviewUUID = parsed
			}
		}
	}
	if analysis.FindingCount <= 0 {
		if n, ok := metadataInt(issue.Metadata[MetaFindingCount]); ok && n > 0 {
			analysis.FindingCount = n
		}
	}

	block := func(reason string) {
		if analysis.BlockedReason == "" {
			analysis.BlockedReason = reason
		}
	}
	if truncated {
		block("Kata returned a truncated comment list; refusing to resume publication")
	}

	rootByPos := map[int]*gen.CommentOut{}
	dupPositions := map[int]bool{}
	rootPosByUID := map[string]int{}
	commentByUID := make(map[string]gen.CommentOut, len(comments))
	maxObservedPos := -1

	for i := range comments {
		c := comments[i]
		if c.UID != "" {
			commentByUID[strings.ToLower(c.UID)] = c
		}
		if c.ReplyToUID != nil && *c.ReplyToUID != "" {
			continue
		}
		// Only top-level comments authored by the issue author can establish or
		// affect finding roots; markers posted by other participants stay in
		// GeneralComments so no one can forge a finding root.
		if issue.Author != "" && c.Author != issue.Author {
			continue
		}
		markerUUID, pos, hasMarker, err := ParseFindingMarker(c.Body)
		if err != nil {
			block(err.Error())
			continue
		}
		if !hasMarker {
			if issue.Author != "" && c.Author == issue.Author {
				block("issue contains an unmarked top-level comment by the issue author; refusing to repost")
			}
			continue
		}
		if analysis.ReviewUUID != uuid.Nil() && markerUUID != analysis.ReviewUUID {
			block(fmt.Sprintf("finding marker references a different review (%s)", markerUUID))
			continue
		}
		if pos < 0 || (analysis.FindingCount > 0 && pos >= analysis.FindingCount) {
			block(fmt.Sprintf("finding marker position %d is out of range", pos))
			continue
		}
		if _, dup := rootByPos[pos]; dup {
			dupPositions[pos] = true
			if c.UID != "" {
				rootPosByUID[strings.ToLower(c.UID)] = pos
			}
			block(fmt.Sprintf("duplicate finding root comment for finding %d", pos+1))
			continue
		}
		cp := c
		rootByPos[pos] = &cp
		if c.UID != "" {
			rootPosByUID[strings.ToLower(c.UID)] = pos
		}
		if pos > maxObservedPos {
			maxObservedPos = pos
		}
	}

	slotCount := analysis.FindingCount
	if slotCount <= 0 && maxObservedPos >= 0 {
		slotCount = maxObservedPos + 1
	}
	analysis.FindingCount = slotCount
	analysis.Roots = make([]FindingRoot, slotCount)
	for pos := range slotCount {
		root := FindingRoot{Position: pos, State: "missing"}
		if dupPositions[pos] {
			root.State = "ambiguous"
		} else if c, ok := rootByPos[pos]; ok {
			root.State = "complete"
			root.Comment = c
			root.UID = c.UID
			root.Handle = derefStr(c.Handle)
			root.Author = c.Author
			root.Teammate = derefStr(c.Teammate)
			root.Body = c.Body
			root.Edited = c.EditedAt != nil
			root.Backlinks = collectBacklinkHandles(c.Backlinks)
		}
		analysis.Roots[pos] = root
	}

	// Attach replies to their ancestor finding root, and preserve general
	// comments (including duplicate roots) so `show` never hides discussion.
	for i := range comments {
		c := comments[i]
		if c.UID != "" {
			if pos, isRoot := rootPosByUID[strings.ToLower(c.UID)]; isRoot && !dupPositions[pos] {
				continue
			}
		}
		reply := toFindingReply(c, commentByUID)
		if pos, ok := ancestorRootPosition(c, commentByUID, rootPosByUID); ok {
			analysis.Roots[pos].Replies = append(analysis.Roots[pos].Replies, reply)
		} else {
			analysis.GeneralComments = append(analysis.GeneralComments, reply)
		}
	}

	return analysis
}

func ancestorRootPosition(c gen.CommentOut, byUID map[string]gen.CommentOut, rootPosByUID map[string]int) (int, bool) {
	if c.ReplyToUID == nil || *c.ReplyToUID == "" {
		return 0, false
	}
	seen := map[string]bool{}
	if c.UID != "" {
		seen[strings.ToLower(c.UID)] = true
	}
	cur := strings.ToLower(*c.ReplyToUID)
	for cur != "" {
		if pos, ok := rootPosByUID[cur]; ok {
			return pos, true
		}
		if seen[cur] {
			return 0, false
		}
		seen[cur] = true
		parent, ok := byUID[cur]
		if !ok || parent.ReplyToUID == nil {
			return 0, false
		}
		cur = strings.ToLower(*parent.ReplyToUID)
	}
	return 0, false
}

func toFindingReply(c gen.CommentOut, byUID map[string]gen.CommentOut) FindingReply {
	replyToUID := derefStr(c.ReplyToUID)
	replyToHandle := ""
	if c.Reply != nil {
		replyToHandle = derefStr(c.Reply.Handle)
	}
	if replyToHandle == "" && replyToUID != "" {
		if parent, ok := byUID[strings.ToLower(replyToUID)]; ok {
			replyToHandle = derefStr(parent.Handle)
		}
	}
	kind := derefStr(c.ReplyKind)
	decoded := DecodeCommentBody(kind, c.Body)
	reply := FindingReply{
		UID:           c.UID,
		Handle:        derefStr(c.Handle),
		Author:        c.Author,
		Teammate:      derefStr(c.Teammate),
		Kind:          kind,
		ReplyToUID:    replyToUID,
		ReplyToHandle: replyToHandle,
		Body:          c.Body,
		CreatedAt:     c.CreatedAt,
		EditedAt:      c.EditedAt,
		Backlinks:     collectBacklinkHandles(c.Backlinks),
	}
	switch decoded.ReasonState {
	case ReasonStateExplicit:
		reply.Reason = decoded.Reason
		reply.ReasonState = ReasonStateExplicit
		reply.Evidence = decoded.Evidence
	case ReasonStateInvalid:
		reply.ReasonState = ReasonStateInvalid
	}
	return reply
}

func collectBacklinkHandles(links []gen.CommentLink) []string {
	var handles []string
	for _, l := range links {
		ref := derefStr(l.Handle)
		if ref == "" {
			ref = derefStr(l.UID)
		}
		if ref != "" && !slices.Contains(handles, ref) {
			handles = append(handles, ref)
		}
	}
	return handles
}

// ResolveReplyTarget maps a caller's target selector — either a 1-based finding
// number (e.g. "2") or an exact comment UID or c:<handle> — to its CommentOut.
func ResolveReplyTarget(analysis ThreadAnalysis, comments []gen.CommentOut, target string) (gen.CommentOut, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return gen.CommentOut{}, fmt.Errorf("%w: reply target is required", ErrRequestRejected)
	}
	if n, err := strconv.Atoi(target); err == nil {
		if analysis.Truncated {
			return gen.CommentOut{}, fmt.Errorf("%w: Kata returned a truncated comment list; target a specific comment UID or handle instead of finding number %d", ErrConflict, n)
		}
		if n <= 0 || n > len(analysis.Roots) {
			return gen.CommentOut{}, fmt.Errorf("%w: finding %d not found on this issue", ErrNotFound, n)
		}
		root := analysis.Roots[n-1]
		if root.State == "ambiguous" {
			return gen.CommentOut{}, fmt.Errorf("%w: finding %d has duplicate root comments; target a specific comment UID or handle instead", ErrConflict, n)
		}
		if root.Comment == nil {
			return gen.CommentOut{}, fmt.Errorf("%w: finding %d has not been published yet", ErrNotFound, n)
		}
		return *root.Comment, nil
	}
	var matched []gen.CommentOut
	for _, c := range comments {
		if strings.EqualFold(c.UID, target) || (c.Handle != nil && strings.EqualFold(*c.Handle, target)) {
			matched = append(matched, c)
		}
	}
	switch len(matched) {
	case 0:
		if analysis.Truncated {
			return gen.CommentOut{}, fmt.Errorf("%w: Kata returned a truncated comment list and comment %q was not in the returned comments", ErrConflict, target)
		}
		return gen.CommentOut{}, fmt.Errorf("%w: comment %q not found on this issue", ErrNotFound, target)
	case 1:
		return matched[0], nil
	default:
		return gen.CommentOut{}, fmt.Errorf("%w: comment %q matched multiple comments", ErrConflict, target)
	}
}

func metadataInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	}
	return 0, false
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
