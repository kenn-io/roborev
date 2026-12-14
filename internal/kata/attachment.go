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

var attachmentIDPattern = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
var attachmentHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ResolveAttachment requires an exact attachment ID on an issue in the bound project.
func (c *APIClient) ResolveAttachment(ctx context.Context, issue, id string) (Attachment, error) {
	var result Attachment
	if !attachmentIDPattern.MatchString(id) {
		return result, fmt.Errorf("%w: attachment ID must be a full ULID", ErrRequestRejected)
	}
	projectID, project, _, err := c.selectProject(ctx, "", false)
	if err != nil {
		return result, err
	}
	if p, ref, ok := strings.Cut(issue, "#"); ok {
		if p != project {
			return result, fmt.Errorf("%w: issue belongs to another project", ErrRequestRejected)
		}
		issue = ref
	}
	if err := validatePathSegment(issue); err != nil {
		return result, err
	}
	shown, _, err := c.showProjectIssue(ctx, projectID, project, issue)
	if err != nil {
		return result, err
	}
	if shown.Issue.ShortID == "" {
		return result, fmt.Errorf("%w: issue has no short ID", ErrInvalidResponse)
	}
	if shown.Issue.ProjectID != projectID {
		return result, fmt.Errorf("%w: issue moved to another project", ErrRequestRejected)
	}
	raw, ok := shown.Issue.Metadata["attachment."+id]
	if !ok {
		return result, fmt.Errorf("%w: attachment %s", ErrNotFound, id)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return result, ErrInvalidResponse
	}
	var meta struct {
		Name    string `json:"name"`
		Origin  string `json:"origin"`
		Version string `json:"docbank_version"`
		SHA256  string `json:"sha256"`
		Size    *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &meta); err != nil || meta.Size == nil || *meta.Size < 0 || *meta.Size > maxReviewAttachmentBytes || !attachmentHashPattern.MatchString(meta.SHA256) {
		return result, fmt.Errorf("%w: invalid attachment size or checksum", ErrInvalidResponse)
	}
	version, err := uuid.Parse(meta.Version)
	if err != nil || version == uuid.Nil() || version.String() != meta.Version {
		return result, fmt.Errorf("%w: invalid attachment version", ErrInvalidResponse)
	}
	if meta.Origin != "" && !attachmentIDPattern.MatchString(meta.Origin) {
		return result, fmt.Errorf("%w: invalid attachment origin", ErrInvalidResponse)
	}
	if !utf8.ValidString(meta.Name) || meta.Name == "" || path.Base(meta.Name) != meta.Name || strings.ContainsAny(meta.Name, `\\/`) || strings.ContainsFunc(meta.Name, unicode.IsControl) || !strings.HasSuffix(meta.Name, ".md") {
		return result, fmt.Errorf("%w: attachment name must be a Markdown basename", ErrInvalidResponse)
	}
	if err := validatePathSegment(shown.Issue.UID); err != nil {
		return result, err
	}
	return Attachment{IssueUID: shown.Issue.UID, Issue: shown.Issue.ShortID, Project: project, ID: id, Origin: meta.Origin, Name: meta.Name, Version: meta.Version, SHA256: meta.SHA256, Size: *meta.Size}, nil
}

// ReadAttachment fetches precisely the declared length and verifies its checksum.
func (c *APIClient) ReadAttachment(ctx context.Context, a Attachment) ([]byte, error) {
	projectID, project, _, err := c.selectProject(ctx, "", false)
	if err != nil {
		return nil, err
	}
	if project != a.Project {
		return nil, fmt.Errorf("%w: project changed", ErrConflict)
	}
	if a.Size < 0 || a.Size > maxReviewAttachmentBytes || !attachmentIDPattern.MatchString(a.ID) || validatePathSegment(a.IssueUID) != nil {
		return nil, ErrInvalidResponse
	}
	resp, err := c.tr.send(ctx, http.MethodGet, projectPath(projectID)+"/issues/"+a.IssueUID+"/attachments/"+a.ID+"/content", nil, nil, nil, true, http.StatusOK)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return readAttachmentContent(resp.Body, a)
}

func readAttachmentContent(body io.Reader, a Attachment) ([]byte, error) {
	if a.Size < 0 || a.Size > maxReviewAttachmentBytes {
		return nil, fmt.Errorf("%w: attachment exceeds review ceiling", ErrInvalidResponse)
	}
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
