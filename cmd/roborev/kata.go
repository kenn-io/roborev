package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

func kataCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "kata",
		Short: "Inspect, publish, and reply to review findings in Kata",
	}
	root.AddCommand(kataShowCmd(), kataCreateCmd(), kataCommentCmd())
	return root
}

func kataShowCmd() *cobra.Command {
	var issueSelector bool
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "show <job-id|issue>",
		Short: "Inspect Kata finding comments and replies for a review or issue",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query, err := buildKataDiscussionQuery(args[0], issueSelector)
			if err != nil {
				return cli.ValidationError(cmd, err)
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			api := lifecycle.GetDaemonEndpoint().APIClient(0)
			resp, err := api.KataDiscussion(cmd.Context(), &generated.KataDiscussionRequestOptions{Query: query})
			if err != nil {
				return formatKataCLIError("Kata discussion", err)
			}
			if jsonOutput {
				return writeKataJSON(cmd.OutOrStdout(), resp)
			}
			renderKataDiscussion(cmd.OutOrStdout(), resp)
			return nil
		},
	}
	cmd.Flags().BoolVar(&issueSelector, "issue", false, "interpret selector as a Kata issue ref (project#short, short ID, or UID)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output as JSON")
	return cmd
}

func kataCreateCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "create <job-id>",
		Short: "Publish or resume Kata finding comments for an eligible failing review",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID, err := strconv.ParseInt(strings.TrimSpace(args[0]), 10, 64)
			if err != nil || jobID <= 0 {
				return cli.ValidationError(cmd, errors.New("job ID must be a positive integer"))
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			api := lifecycle.GetDaemonEndpoint().APIClient(0)
			resp, err := api.KataPublish(cmd.Context(), &generated.KataPublishRequestOptions{
				Body: &generated.KataPublishRequest{JobID: jobID},
			})
			if err != nil {
				return formatKataCLIError("Kata publication", err)
			}
			if jsonOutput {
				if err := writeKataJSON(cmd.OutOrStdout(), resp); err != nil {
					return err
				}
			} else {
				renderKataDiscussion(cmd.OutOrStdout(), resp)
			}
			if resp.State != "complete" {
				if resp.Message != nil && strings.TrimSpace(*resp.Message) != "" {
					return fmt.Errorf("publication incomplete: %s", sanitizeSearchSingleLine(*resp.Message))
				}
				return fmt.Errorf("publication incomplete (state: %s)", sanitizeSearchSingleLine(resp.State))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output as JSON")
	return cmd
}

func kataCommentCmd() *cobra.Command {
	var issueSelector, force, jsonOutput bool
	var message, reason, teammate string
	targets := map[string]*string{}
	cmd := &cobra.Command{
		Use:   "comment <job-id|issue>",
		Short: "Send a typed reply to a published Kata finding or comment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, target := "", ""
			for _, k := range []string{"reply", "confirm", "refute", "supersede"} {
				if cmd.Flags().Changed(k) {
					val := strings.TrimSpace(*targets[k])
					if kind != "" || val == "" {
						return cli.ValidationError(cmd, errors.New("specify exactly one non-empty target flag (--reply, --confirm, --refute, or --supersede)"))
					}
					kind, target = k, val
				}
			}
			if kind == "" {
				return cli.ValidationError(cmd, errors.New("specify one of --reply, --confirm, --refute, or --supersede"))
			}
			if strings.TrimSpace(message) == "" {
				return cli.ValidationError(cmd, errors.New("--message (-m) is required"))
			}
			var reasonPtr *string
			if cmd.Flags().Changed("reason") {
				reasonPtr = &reason
			}
			if _, err := kata.EncodeRefuteReason(kind, message, reasonPtr); err != nil {
				return cli.ValidationError(cmd, err)
			}
			var teammatePtr *string
			if cmd.Flags().Changed("teammate") {
				trimmed := strings.TrimSpace(teammate)
				if err := config.ValidateKataTeammate(trimmed); err != nil {
					return cli.ValidationError(cmd, err)
				}
				teammatePtr = &trimmed
			}
			req := generated.KataCommentRequest{
				Target:   target,
				Kind:     kind,
				Reason:   reasonPtr,
				Teammate: teammatePtr,
				Body:     message,
			}
			if force {
				req.Force = new(true)
			}
			sel := strings.TrimSpace(args[0])
			if issueSelector {
				req.Issue = &sel
				if wd, err := os.Getwd(); err == nil && wd != "" {
					req.Workdir = &wd
				}
			} else if id, err := strconv.ParseInt(sel, 10, 64); err == nil && id > 0 {
				req.JobID = &id
			} else {
				req.Issue = &sel
				if wd, err := os.Getwd(); err == nil && wd != "" {
					req.Workdir = &wd
				}
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			api := lifecycle.GetDaemonEndpoint().APIClient(0)
			resp, err := api.KataComment(cmd.Context(), &generated.KataCommentRequestOptions{Body: &req})
			if err != nil {
				return formatKataCLIError("Kata reply", err)
			}
			if jsonOutput {
				return writeKataJSON(cmd.OutOrStdout(), resp)
			}
			out := cmd.OutOrStdout()
			action := "Posted"
			if !resp.Changed {
				action = "Reused existing"
			}
			issueLabel := sanitizeSearchSingleLine(resp.IssueUID)
			if resp.IssueRef != nil && *resp.IssueRef != "" {
				issueLabel = fmt.Sprintf("%s (%s)", sanitizeSearchSingleLine(*resp.IssueRef), issueLabel)
			}
			fmt.Fprintf(out, "%s %s on %s\n", action, sanitizeSearchSingleLine(resp.Kind), issueLabel)
			if resp.Reason != nil && *resp.Reason != "" {
				fmt.Fprintf(out, "Reason: %s\n", sanitizeSearchSingleLine(*resp.Reason))
			}
			fmt.Fprintf(out, "Comment UID: %s\n", sanitizeSearchSingleLine(resp.CommentUID))
			fmt.Fprintf(out, "Reply to: %s\n", sanitizeSearchSingleLine(resp.ReplyToUID))
			author := sanitizeSearchSingleLine(resp.Author)
			if resp.Teammate != nil && *resp.Teammate != "" {
				fmt.Fprintf(out, "Author: %s (teammate: %s)\n", author, sanitizeSearchSingleLine(*resp.Teammate))
			} else {
				fmt.Fprintf(out, "Author: %s\n", author)
			}
			return nil
		},
	}
	for _, k := range []string{"reply", "confirm", "refute", "supersede"} {
		val := new(string)
		targets[k] = val
		cmd.Flags().StringVar(val, k, "", "target finding number, comment UID, or c:<handle>")
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "reply message or evidence")
	cmd.Flags().StringVar(&reason, "reason", "", "refute reason: false-positive, spurious, or risk-accepted")
	cmd.Flags().StringVar(&teammate, "teammate", "", "teammate handle overriding [integrations.kata].teammate")
	cmd.Flags().BoolVar(&issueSelector, "issue", false, "interpret selector as a Kata issue ref")
	cmd.Flags().BoolVar(&force, "force", false, "allow a duplicate reply kind from the same actor and teammate")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output as JSON")
	return cmd
}

func buildKataDiscussionQuery(selector string, forceIssue bool) (*generated.KataDiscussionQuery, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return nil, errors.New("selector must not be empty")
	}
	q := &generated.KataDiscussionQuery{}
	if !forceIssue {
		if id, err := strconv.ParseInt(selector, 10, 64); err == nil && id > 0 {
			q.JobID = &id
			return q, nil
		}
	}
	q.Issue = &selector
	if wd, err := os.Getwd(); err == nil && wd != "" {
		q.Workdir = &wd
	}
	return q, nil
}

func renderKataDiscussion(out io.Writer, resp *generated.KataDiscussionResponse) {
	if resp == nil {
		return
	}
	fmt.Fprintf(out, "Status: %s", sanitizeSearchSingleLine(resp.State))
	if resp.Expired != nil && *resp.Expired {
		fmt.Fprint(out, " (expired)")
	}
	fmt.Fprintln(out)
	if resp.Policy != nil && *resp.Policy != "" {
		fmt.Fprintf(out, "Policy: %s\n", sanitizeSearchSingleLine(*resp.Policy))
	}
	if resp.IssueUID != nil && *resp.IssueUID != "" {
		short := ""
		if resp.IssueShortID != nil && *resp.IssueShortID != "" {
			short = sanitizeSearchSingleLine(*resp.IssueShortID)
			if resp.Project != nil && *resp.Project != "" {
				short = sanitizeSearchSingleLine(*resp.Project) + "#" + short
			}
		}
		if short != "" {
			fmt.Fprintf(out, "Issue: %s (%s)\n", short, sanitizeSearchSingleLine(*resp.IssueUID))
		} else {
			fmt.Fprintf(out, "Issue: %s\n", sanitizeSearchSingleLine(*resp.IssueUID))
		}
	}
	if resp.IssueStatus != nil && *resp.IssueStatus != "" {
		fmt.Fprintf(out, "Issue status: %s\n", sanitizeSearchSingleLine(*resp.IssueStatus))
	}
	if resp.IssueTitle != nil && *resp.IssueTitle != "" {
		fmt.Fprintf(out, "Title: %s\n", sanitizeSearchSingleLine(*resp.IssueTitle))
	}
	for _, root := range resp.Roots {
		fmt.Fprintf(out, "\nFinding %d: %s", root.Position+1, sanitizeSearchSingleLine(root.State))
		if root.Handle != nil && *root.Handle != "" {
			fmt.Fprintf(out, " %s", sanitizeSearchSingleLine(*root.Handle))
		}
		if root.UID != nil && *root.UID != "" {
			fmt.Fprintf(out, " (UID: %s", sanitizeSearchSingleLine(*root.UID))
			if root.Author != nil && *root.Author != "" {
				fmt.Fprintf(out, ", author: %s", sanitizeSearchSingleLine(*root.Author))
			}
			if root.Teammate != nil && *root.Teammate != "" {
				fmt.Fprintf(out, ", teammate: %s", sanitizeSearchSingleLine(*root.Teammate))
			}
			if root.Edited != nil && *root.Edited {
				fmt.Fprint(out, ", edited")
			}
			fmt.Fprint(out, ")")
		}
		fmt.Fprintln(out)
		if root.Body != nil {
			if body := sanitizeSearchExcerpt(kata.StripFindingMarker(*root.Body)); body != "" {
				for line := range strings.SplitSeq(body, "\n") {
					fmt.Fprintf(out, "  %s\n", line)
				}
			}
		}
		if len(root.Backlinks) > 0 {
			safeLinks := make([]string, len(root.Backlinks))
			for i, bl := range root.Backlinks {
				safeLinks[i] = sanitizeSearchSingleLine(bl)
			}
			fmt.Fprintf(out, "  Backlinks: %s\n", strings.Join(safeLinks, ", "))
		}
		rootUID := ""
		if root.UID != nil {
			rootUID = *root.UID
		}
		for _, reply := range root.Replies {
			renderKataReply(out, "  ", reply, rootUID)
		}
	}
	if len(resp.GeneralComments) > 0 {
		fmt.Fprintln(out, "\nGeneral comments:")
		for _, c := range resp.GeneralComments {
			renderKataReply(out, "  ", c, "")
		}
	}
	if resp.Message != nil && strings.TrimSpace(*resp.Message) != "" {
		fmt.Fprintf(out, "\nNote: %s\n", sanitizeSearchSingleLine(*resp.Message))
	}
}

func renderKataReply(out io.Writer, indent string, reply generated.FindingReply, rootUID string) {
	kind := "reply"
	if reply.Kind != nil && *reply.Kind != "" {
		kind = sanitizeSearchSingleLine(*reply.Kind)
	}
	author := sanitizeSearchSingleLine(reply.Author)
	fmt.Fprintf(out, "%s- Kata %s by %s", indent, kind, author)
	if reply.Teammate != nil && *reply.Teammate != "" {
		fmt.Fprintf(out, "/%s", sanitizeSearchSingleLine(*reply.Teammate))
	}
	if reply.Handle != nil && *reply.Handle != "" {
		fmt.Fprintf(out, " %s", sanitizeSearchSingleLine(*reply.Handle))
	}
	fmt.Fprintf(out, " (%s)", sanitizeSearchSingleLine(reply.UID))
	if reply.ReplyToUID != nil && *reply.ReplyToUID != "" && !strings.EqualFold(*reply.ReplyToUID, rootUID) {
		parent := ""
		if reply.ReplyToHandle != nil {
			parent = sanitizeSearchSingleLine(*reply.ReplyToHandle)
		}
		if parent == "" {
			parent = sanitizeSearchSingleLine(*reply.ReplyToUID)
		}
		fmt.Fprintf(out, " [in reply to %s]", parent)
	}
	if reply.ReasonState != nil && *reply.ReasonState == kata.ReasonStateExplicit && reply.Reason != nil && *reply.Reason != "" {
		fmt.Fprintf(out, " [%s]", sanitizeSearchSingleLine(*reply.Reason))
	} else if reply.ReasonState != nil && *reply.ReasonState == kata.ReasonStateInvalid {
		fmt.Fprint(out, " [invalid reason]")
	}
	if reply.EditedAt != nil {
		fmt.Fprint(out, " [edited]")
	}
	fmt.Fprintln(out)
	rawBody := reply.Body
	if reply.ReasonState != nil && *reply.ReasonState == kata.ReasonStateExplicit && reply.Evidence != nil {
		rawBody = *reply.Evidence
	}
	body := sanitizeSearchExcerpt(rawBody)
	for line := range strings.SplitSeq(body, "\n") {
		fmt.Fprintf(out, "%s    %s\n", indent, line)
	}
}

func formatKataCLIError(action string, err error) error {
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Detail != nil {
		detail := sanitizeSearchSingleLine(*problem.Detail)
		problem.Detail = &detail
		err = problem
	}
	return session.DaemonRequestError(action, err)
}

func writeKataJSON(out io.Writer, value any) error {
	data, err := json.Marshal(value, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", data)
	return err
}

// fetchKataDiscussionPromptForJob performs a best-effort read of Kata finding
// replies for foreground fix/refine flows. CI jobs, disabled Kata connections,
// unpublished reviews, and responses whose review UUID does not match the
// already-fetched review return "" cleanly without blocking the workflow.
func fetchKataDiscussionPromptForJob(ctx context.Context, addr string, job *storage.ReviewJob, review *storage.Review) string {
	if job == nil || job.ID <= 0 || job.IsCIReview() || job.PanelRole == storage.PanelRoleMember || job.Source == storage.JobSourceRebuttal {
		return ""
	}
	if review == nil || review.UUID == nil {
		return ""
	}
	httpClient := lifecycle.GetDaemonHTTPClientForURL(addr, 15*time.Second)
	api := session.NewDaemonAPI(addr, httpClient)
	jobID := job.ID
	resp, err := api.KataDiscussion(ctx, &generated.KataDiscussionRequestOptions{
		Query: &generated.KataDiscussionQuery{JobID: &jobID},
	})
	if err != nil || resp == nil || resp.PromptText == nil {
		return ""
	}
	if resp.ReviewUUID == nil || *resp.ReviewUUID != *review.UUID {
		return ""
	}
	return strings.TrimSpace(*resp.PromptText)
}
