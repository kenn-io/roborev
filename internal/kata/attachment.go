package kata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"
)

// Attachment identifies a pinned Kata attachment and its immutable content.
type Attachment struct {
	IssueUID string `json:"issue_uid"`
	Issue    string `json:"issue"`
	Project  string `json:"project"`
	ID       string `json:"id"`
	Origin   string `json:"origin,omitempty"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

// maxReviewAttachmentBytes is an explicit review ceiling, matching Kata's
// upload ceiling at kenn-io/kata@89bf5e69 internal/daemon/docbank_upload.go:24
// and internal/federationsigning/attachment_transfer.go:22. Kata GET does not
// itself impose this limit.
const maxReviewAttachmentBytes int64 = 256 << 20

// Kata validates these identifiers with its internal uid package, which cannot
// be imported here. Match its strict ULID format at this external boundary.
var (
	attachmentIDPattern   = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	attachmentHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ResolveAttachments reads all selected references from one issue response.
func (c *APIClient) ResolveAttachments(ctx context.Context, issue string, ids []string) ([]Attachment, error) {
	for _, id := range ids {
		if !attachmentIDPattern.MatchString(id) {
			return nil, fmt.Errorf("%w: attachment ID must be a full ULID", ErrRequestRejected)
		}
	}
	projectID, project, _, err := c.selectProject(ctx, "", false)
	if err != nil {
		return nil, err
	}
	if p, ref, ok := strings.Cut(issue, "#"); ok {
		if p != project {
			return nil, fmt.Errorf("%w: issue belongs to another project", ErrRequestRejected)
		}
		issue = ref
	}
	if err := validatePathSegment(issue); err != nil {
		return nil, err
	}
	shown, _, err := c.showProjectIssue(ctx, projectID, project, issue)
	if err != nil {
		return nil, err
	}
	if shown.Issue.ShortID == "" {
		return nil, fmt.Errorf("%w: issue has no short ID", ErrInvalidResponse)
	}
	if shown.Issue.ProjectID != projectID {
		return nil, fmt.Errorf("%w: issue moved to another project", ErrRequestRejected)
	}
	result := make([]Attachment, 0, len(ids))
	for _, id := range ids {
		ref, err := decodeAttachment(shown.Issue.Metadata, shown.Issue.UID, shown.Issue.ShortID, project, id)
		if err != nil {
			return nil, fmt.Errorf("attachment %s: %w", id, err)
		}
		result = append(result, ref)
	}
	return result, nil
}

func decodeAttachment(metadata map[string]any, issueUID, shortID, project, id string) (Attachment, error) {
	raw, ok := metadata["attachment."+id]
	if !ok {
		return Attachment{}, fmt.Errorf("%w: attachment %s", ErrNotFound, id)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return Attachment{}, ErrInvalidResponse
	}
	var meta struct {
		Name    string `json:"name"`
		Origin  string `json:"origin"`
		Version string `json:"docbank_version"`
		SHA256  string `json:"sha256"`
		Size    *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return Attachment{}, fmt.Errorf("%w: invalid attachment metadata", ErrInvalidResponse)
	}
	if meta.SHA256 == "" {
		return Attachment{}, fmt.Errorf("%w: attachment checksum missing; upgrade Kata to a version that saves attachment SHA-256 checksums and reattach the file", ErrInvalidResponse)
	}
	if meta.Size == nil || *meta.Size < 0 || *meta.Size > maxReviewAttachmentBytes || !attachmentHashPattern.MatchString(meta.SHA256) {
		return Attachment{}, fmt.Errorf("%w: invalid attachment size or checksum", ErrInvalidResponse)
	}
	version, err := uuid.Parse(meta.Version) //nolint:forbidigo // Kata metadata is a foreign JSON text boundary.
	if err != nil || version == uuid.Nil() || version.String() != meta.Version {
		return Attachment{}, fmt.Errorf("%w: invalid attachment version", ErrInvalidResponse)
	}
	if meta.Origin != "" && !attachmentIDPattern.MatchString(meta.Origin) {
		return Attachment{}, fmt.Errorf("%w: invalid attachment origin", ErrInvalidResponse)
	}
	if !utf8.ValidString(meta.Name) || meta.Name == "" || path.Base(meta.Name) != meta.Name || strings.ContainsAny(meta.Name, `\\/`) || strings.ContainsFunc(meta.Name, unicode.IsControl) || !strings.EqualFold(path.Ext(meta.Name), ".md") {
		return Attachment{}, fmt.Errorf("%w: attachment name must be a Markdown basename", ErrInvalidResponse)
	}
	if err := validatePathSegment(issueUID); err != nil {
		return Attachment{}, err
	}
	return Attachment{IssueUID: issueUID, Issue: shortID, Project: project, ID: id, Origin: meta.Origin, Name: meta.Name, Version: meta.Version, SHA256: meta.SHA256, Size: *meta.Size}, nil
}

// ReadAttachment fetches precisely the declared length and verifies its checksum.
// The default complete-download deadline matches Kata’s 75-minute streaming
// transfer budget; caller cancellation and an explicit timeout still apply.
func (c *APIClient) ReadAttachment(ctx context.Context, a Attachment) ([]byte, error) {
	if a.Size < 0 || a.Size > maxReviewAttachmentBytes || !attachmentIDPattern.MatchString(a.ID) || validatePathSegment(a.IssueUID) != nil {
		return nil, ErrInvalidResponse
	}
	projectID, project, _, err := c.selectProject(ctx, "", false)
	if err != nil {
		return nil, err
	}
	if project != a.Project {
		return nil, fmt.Errorf("%w: project changed", ErrConflict)
	}
	resp, err := c.tr.send(ctx, http.MethodGet, projectPath(projectID)+"/issues/"+a.IssueUID+"/attachments/"+a.ID+"/content", nil, nil, nil, true, http.StatusOK)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := readAttachmentContent(resp.Body, a)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}

func readAttachmentContent(body io.Reader, a Attachment) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, a.Size+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read attachment", ErrUnreachable)
	}
	if int64(len(data)) != a.Size {
		return nil, fmt.Errorf("%w: attachment size mismatch", ErrInvalidResponse)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return nil, fmt.Errorf("%w: attachment checksum mismatch", ErrInvalidResponse)
	}
	return data, nil
}
