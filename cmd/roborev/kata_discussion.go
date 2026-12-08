package main

import (
	"fmt"
	"io"
	"time"

	"go.kenn.io/roborev/pkg/client/generated"
)

// showKataDiscussion prints stored replies, top-level comments that are not
// finding roots, and the backlinks of every comment, including finding roots
// that have no header of their own here.
func showKataDiscussion(out io.Writer, comments []generated.KataComment, roots []generated.KataRoot) {
	rootUIDs := make(map[string]bool, len(roots))
	for _, root := range roots {
		if root.Comment != nil {
			rootUIDs[root.Comment.UID] = true
		}
	}
	// Kata reports in-issue replies both as comments and as backlinks; show each
	// comment once, but keep backlinks whose source is hidden or target was edited.
	displayed := make(map[string]bool, len(comments))
	for _, comment := range comments {
		if comment.UID != "" && !rootUIDs[comment.UID] {
			displayed[comment.UID] = true
		}
	}
	for _, comment := range comments {
		if !rootUIDs[comment.UID] {
			showKataComment(out, comment)
		}
		for _, link := range comment.Backlinks {
			if link.UID != nil && displayed[*link.UID] && (link.TargetEdited == nil || !*link.TargetEdited) {
				continue
			}
			showKataLink(out, comment.UID, link)
		}
		if comment.BacklinksTruncated != nil && *comment.BacklinksTruncated {
			fmt.Fprintf(out, "Backlinks truncated for %s\n", sanitizeSearchSingleLine(comment.UID))
		}
	}
}

func showKataComment(out io.Writer, comment generated.KataComment) {
	kind := sanitizeSearchSingleLine(deref(comment.ReplyKind))
	if kind != "" {
		kind = "; " + kind
	}
	label, target := "Comment", ""
	if comment.ReplyToUID != nil {
		label, target = "Reply", " to "+sanitizeSearchSingleLine(*comment.ReplyToUID)
	}
	fmt.Fprintf(out, "%s %s (%s%s) by %s%s", label, sanitizeSearchSingleLine(deref(comment.Handle)), sanitizeSearchSingleLine(comment.UID), kind, sanitizeSearchSingleLine(comment.Author), target)
	if comment.Teammate != nil {
		fmt.Fprintf(out, " (%s)", sanitizeSearchSingleLine(*comment.Teammate))
	}
	if comment.EditedAt != nil {
		fmt.Fprint(out, " [edited]")
	}
	fmt.Fprintf(out, ":\n%s\n", sanitizeSearchExcerpt(comment.Body))
}

func showKataLink(out io.Writer, enclosingUID string, link generated.CommentLink) {
	fmt.Fprintf(out, "Backlink for %s: %s (%s; %s)", sanitizeSearchSingleLine(enclosingUID), sanitizeSearchSingleLine(deref(link.Handle)), sanitizeSearchSingleLine(deref(link.UID)), sanitizeSearchSingleLine(link.Kind))
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"author", link.Author}, {"teammate", link.Teammate}, {"issue", link.IssueShortID}, {"issue UID", link.IssueUID}, {"project UID", link.ProjectUID}, {"status", link.Status},
	} {
		if field.value != nil {
			fmt.Fprintf(out, "; %s: %s", field.name, sanitizeSearchSingleLine(*field.value))
		}
	}
	if link.ProjectID != nil {
		fmt.Fprintf(out, "; project ID: %d", *link.ProjectID)
	}
	if link.CreatedAt != nil {
		fmt.Fprintf(out, "; created: %s", link.CreatedAt.Format(time.RFC3339Nano))
	}
	if link.EditedAt != nil {
		fmt.Fprintf(out, "; edited: %s", link.EditedAt.Format(time.RFC3339Nano))
	}
	if link.TargetEdited != nil {
		fmt.Fprintf(out, "; target edited: %t", *link.TargetEdited)
	}
	if link.Body != nil {
		fmt.Fprintf(out, ":\n%s", sanitizeSearchExcerpt(*link.Body))
	}
	fmt.Fprintln(out)
}
