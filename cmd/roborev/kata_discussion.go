package main

import (
	"fmt"
	"io"
	"time"

	"go.kenn.io/roborev/pkg/client/generated"
)

func nonEmptyString(value *string) *string {
	if value == nil || *value == "" {
		return nil
	}
	return value
}

// showKataDiscussion prints stored replies and the backlinks of every
// comment, including finding roots that have no reply header of their own.
func showKataDiscussion(out io.Writer, comments []generated.KataComment, displayedRoots map[string]bool) {
	// Kata reports in-issue replies both as comments and as backlinks; show
	// each reply once, but keep any backlink whose source is not displayed.
	displayed := make(map[string]bool, len(comments))
	for _, comment := range comments {
		if comment.ReplyToUID != nil && comment.UID != "" {
			displayed[comment.UID] = true
		}
	}
	for _, comment := range comments {
		if comment.ReplyToUID != nil {
			showKataReply(out, comment)
		} else if comment.Lineage != nil && *comment.Lineage != "complete" {
			fmt.Fprintf(out, "Comment %s (%s) by %s", sanitizeSearchSingleLine(deref(comment.Handle)), sanitizeSearchSingleLine(comment.UID), sanitizeSearchSingleLine(comment.Author))
			if comment.Teammate != nil && *comment.Teammate != "" {
				fmt.Fprintf(out, "; teammate: %s", sanitizeSearchSingleLine(*comment.Teammate))
			}
			fmt.Fprintf(out, "; lineage: %s", sanitizeSearchSingleLine(*comment.Lineage))
			if displayedRoots[comment.UID] {
				fmt.Fprintln(out)
			} else {
				fmt.Fprintf(out, ":\n%s\n", sanitizeSearchExcerpt(comment.Body))
			}
			if comment.Reply != nil {
				showKataLink(out, "Reply target", comment.UID, *comment.Reply)
			}
		}
		for _, link := range comment.Backlinks {
			if link.UID != nil && displayed[*link.UID] {
				continue
			}
			showKataLink(out, "Backlink", comment.UID, link)
		}
		if comment.BacklinksTruncated != nil && *comment.BacklinksTruncated {
			fmt.Fprintf(out, "Backlinks truncated for %s\n", sanitizeSearchSingleLine(comment.UID))
		}
	}
}

func showKataReply(out io.Writer, comment generated.KataComment) {
	kind := sanitizeSearchSingleLine(deref(comment.ReplyKind))
	if kind != "" {
		kind = "; " + kind
	}
	fmt.Fprintf(out, "Reply %s (%s%s) by %s to %s", sanitizeSearchSingleLine(deref(comment.Handle)), sanitizeSearchSingleLine(comment.UID), kind, sanitizeSearchSingleLine(comment.Author), sanitizeSearchSingleLine(*comment.ReplyToUID))
	if comment.Teammate != nil {
		fmt.Fprintf(out, " (%s)", sanitizeSearchSingleLine(*comment.Teammate))
	}
	if comment.Lineage != nil {
		fmt.Fprintf(out, "; lineage: %s", sanitizeSearchSingleLine(*comment.Lineage))
	}
	if comment.EditedAt != nil {
		fmt.Fprint(out, " [edited]")
	}
	if comment.History != nil {
		fmt.Fprintf(out, "; edit history: %s", sanitizeSearchSingleLine(*comment.History))
	}
	fmt.Fprintf(out, ":\n%s\n", sanitizeSearchExcerpt(comment.Body))
	if comment.Reply != nil {
		showKataLink(out, "Reply target", comment.UID, *comment.Reply)
	}
}

func showKataLink(out io.Writer, label, enclosingUID string, link generated.CommentLink) {
	fmt.Fprintf(out, "%s for %s: %s (%s; %s)", label, sanitizeSearchSingleLine(enclosingUID), sanitizeSearchSingleLine(deref(link.Handle)), sanitizeSearchSingleLine(deref(link.UID)), sanitizeSearchSingleLine(link.Kind))
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"author", link.Author}, {"teammate", nonEmptyString(link.Teammate)}, {"issue", link.IssueShortID}, {"issue UID", link.IssueUID}, {"project UID", link.ProjectUID}, {"status", link.Status},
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
