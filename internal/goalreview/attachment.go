package goalreview

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"go.kenn.io/roborev/internal/kata"
)

type AttachmentClient interface {
	kata.Client
	ResolveAttachment(context.Context, string, string) (kata.Attachment, error)
	ReadAttachment(context.Context, kata.Attachment) ([]byte, error)
}

// CaptureAttachments freezes explicit attachment references and the open graph.
func CaptureAttachments(ctx context.Context, client AttachmentClient, issue, specID, planID string) (Snapshot, error) {
	if issue == "" || specID == "" || specID == planID {
		return Snapshot{}, fmt.Errorf("issue and distinct spec attachment are required")
	}
	snapshot := Snapshot{Source: "superpowers", Stage: "spec", Issues: []kata.Issue{}, Edges: []Edge{}}
	ids := []string{specID}
	if planID != "" {
		ids = append(ids, planID)
		snapshot.Stage = "plan"
	}
	refs := make([]kata.Attachment, 0, len(ids))
	for i, id := range ids {
		role := "spec"
		if i == 1 {
			role = "plan"
		}
		ref, err := client.ResolveAttachment(ctx, issue, id)
		if err != nil {
			return Snapshot{}, fmt.Errorf("%s attachment: %w", role, err)
		}
		data, err := client.ReadAttachment(ctx, ref)
		if err != nil {
			return Snapshot{}, fmt.Errorf("%s attachment: %w", role, err)
		}
		if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
			return Snapshot{}, fmt.Errorf("%s attachment must contain nonempty UTF-8 text", role)
		}
		refs = append(refs, ref)
		snapshot.Artifacts = append(snapshot.Artifacts, Artifact{Kind: role, Path: ref.Name + "@" + ref.Version, Content: string(data), Attachment: ref})
	}
	if len(refs) == 2 {
		if refs[0].IssueUID != refs[1].IssueUID || refs[0].Project != refs[1].Project {
			return Snapshot{}, fmt.Errorf("attachments must belong to the same issue and project")
		}
		if refs[0].Name == refs[1].Name {
			return Snapshot{}, fmt.Errorf("spec and plan names must differ")
		}
		ref, err := specReference(snapshot.Artifacts[1].Content)
		if err != nil {
			return Snapshot{}, err
		}
		if ref != "" && (ref != refs[0].Name) {
			return Snapshot{}, fmt.Errorf("plan Spec reference must name the spec attachment without escaping")
		}
	}
	if err := captureGraph(ctx, &snapshot, client); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Project != refs[0].Project {
		return Snapshot{}, fmt.Errorf("Kata project changed during capture")
	}
	for i, ref := range refs {
		again, err := client.ResolveAttachment(ctx, issue, ids[i])
		if err != nil {
			return Snapshot{}, err
		}
		if again != ref {
			return Snapshot{}, fmt.Errorf("attachment changed during capture")
		}
	}
	return snapshot.canonical(), nil
}
