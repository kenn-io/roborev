package jobs

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/telemetry"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

func CommentCmd() *cobra.Command {
	var (
		commenter    string
		message      string
		forceJobID   bool
		rebuttalOpts rebuttalOptions
	)

	cmd := &cobra.Command{
		Use:   "comment <job_id|sha> [message]",
		Short: "Add a comment to a review",
		Long: `Add a comment or note to a review.

The first argument can be either a job ID (numeric) or a commit SHA.
Using job IDs is recommended since they are displayed in the TUI.

Examples:
  roborev comment 42 "Fixed the null pointer issue"
  roborev comment 42 "Fixed in abc123" --close
  roborev comment 42 -m "Added missing error handling"
  roborev comment abc123 "Addressed by refactoring"
  roborev comment 42     # Opens editor for message
  roborev comment --job 1234567 "msg"  # Force numeric arg as job ID`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := rebuttalOpts.validate(); err != nil {
				return cli.UsageError(cmd, err)
			}
			ref := args[0]

			// Check if ref is a job ID (numeric) or SHA
			var jobID int64
			var sha string

			if forceJobID || rebuttalOpts.enabled || rebuttalOpts.close {
				id, err := strconv.ParseInt(ref, 10, 64)
				if err != nil {
					if rebuttalOpts.enabled {
						return cli.ValidationError(cmd, fmt.Errorf("--rebuttal requires a numeric review job ID, got %q", ref))
					}
					if rebuttalOpts.close {
						return cli.ValidationError(cmd, fmt.Errorf("--close requires a numeric review job ID, got %q", ref))
					}
					return cli.ValidationError(cmd, fmt.Errorf("--job requires numeric job ID, got %q", ref))
				}
				if id <= 0 {
					if rebuttalOpts.enabled {
						return cli.ValidationError(cmd, fmt.Errorf("--rebuttal requires a positive job ID"))
					}
					if rebuttalOpts.close {
						return cli.ValidationError(cmd, fmt.Errorf("--close requires a positive job ID"))
					}
					return cli.ValidationError(cmd, fmt.Errorf("--job requires a positive job ID"))
				}
				jobID = id
			} else {
				// A numeric ref can also be a Git object.
				if root, err := gitrepo.Root(ctx, "."); err == nil {
					if resolved, err := gitrepo.Resolve(ctx, root, ref); err == nil {
						sha = resolved
					}
				}

				if sha == "" {
					if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
						jobID = id
					} else if !utf8.ValidString(ref) {
						return cli.ValidationError(cmd, fmt.Errorf("encode comment request: invalid UTF-8 in ref"))
					} else {
						sha = ref
					}
				}
			}

			// Ensure daemon is running
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			ep := lifecycle.GetDaemonEndpoint()

			// Pin the review before the editor opens so a rerun while the
			// user types can't receive this comment or be closed by it.
			var expectedReviewUUID *uuid.UUID
			if rebuttalOpts.close && !rebuttalOpts.enabled {
				review, err := daemonapi.NewHTTPClient(ep).GetReviewByJobID(ctx, jobID)
				if err != nil {
					return fmt.Errorf("look up review for job %d: %w", jobID, err)
				}
				if review == nil {
					return fmt.Errorf("job %d has no review to close", jobID)
				}
				expectedReviewUUID = review.UUID
			}

			// Message can be positional argument or flag
			if len(args) > 1 {
				message = args[1]
			}

			// If no message provided, open editor
			if message == "" {
				editor := os.Getenv("EDITOR")
				if editor == "" {
					editor = "vim"
				}

				tmpfile, err := os.CreateTemp("", "roborev-comment-*.md")
				if err != nil {
					return fmt.Errorf("create temp file: %w", err)
				}
				tmpfile.Close()
				defer os.Remove(tmpfile.Name())

				editorCmd := exec.CommandContext(cmd.Context(), editor, tmpfile.Name())
				editorCmd.Stdin = os.Stdin
				editorCmd.Stdout = os.Stdout
				editorCmd.Stderr = os.Stderr
				if err := editorCmd.Run(); err != nil {
					return fmt.Errorf("editor failed: %w", err)
				}

				content, err := os.ReadFile(tmpfile.Name())
				if err != nil {
					return fmt.Errorf("read comment: %w", err)
				}
				message = strings.TrimSpace(string(content))
			}

			if message == "" {
				return fmt.Errorf("empty comment, aborting")
			}

			if commenter == "" {
				commenter = os.Getenv("USER")
				if commenter == "" {
					commenter = "anonymous"
				}
			}

			message = strings.ToValidUTF8(message, "\uFFFD")
			commenter = strings.ToValidUTF8(commenter, "\uFFFD")
			if rebuttalOpts.enabled {
				rebuttalOpts.finding = strings.ToValidUTF8(rebuttalOpts.finding, "\uFFFD")
				return runCommentRebuttal(cmd, jobID, commenter, message, rebuttalOpts)
			}

			reqBody, err := json.Marshal(daemonapi.AddCommentRequest{
				JobID: jobID, SHA: sha, Commenter: commenter, Comment: message,
				ExpectedReviewUUID: expectedReviewUUID,
			})
			if err != nil {
				return fmt.Errorf("encode comment request: %w", err)
			}
			resp, err := ep.APIClient(5*time.Second).AddCommentRaw(ctx, nil, roborevclient.WithBody(reqBody))
			if err != nil {
				return fmt.Errorf("failed to connect to daemon: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusConflict {
				return fmt.Errorf("review for job %d changed; neither the comment nor the close was applied", jobID)
			}
			if resp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("failed to add comment: %s", body)
			}

			fmt.Println("Comment added successfully")
			if rebuttalOpts.close {
				status, body, err := postCloseReview(ctx, daemonapi.CloseReviewRequest{
					JobID: jobID, Closed: true, ExpectedReviewUUID: expectedReviewUUID,
				})
				if err == nil && status == http.StatusConflict {
					return fmt.Errorf("comment recorded on job %d but the review changed before close; the new review was left open", jobID)
				}
				if err == nil && status != http.StatusOK {
					err = fmt.Errorf("%s", body)
				}
				if err != nil {
					return fmt.Errorf("comment recorded on job %d but close failed: %w", jobID, err)
				}
				fmt.Printf("Job %d closed\n", jobID)
				session.ReportActionOutput(os.Stdout, telemetry.EventReviewClosed)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&commenter, "commenter", "", "commenter name (default: $USER)")
	cmd.Flags().StringVarP(&message, "message", "m", "", "comment message (opens editor if not provided)")
	cmd.Flags().BoolVar(&forceJobID, "job", false, "force argument to be treated as job ID (not SHA)")

	cmd.Flags().BoolVar(&rebuttalOpts.enabled, "rebuttal", false, "re-evaluate one finding in the original agent session and wait")
	cmd.Flags().StringVar(&rebuttalOpts.finding, "finding", "", "original review excerpt to re-evaluate (requires --rebuttal)")
	cmd.Flags().BoolVar(&rebuttalOpts.close, "close", false, "close the review after recording the comment or rebuttal assessment (requires a numeric job ID, not a SHA)")

	return cmd
}

// RespondCmd returns an alias for CommentCmd
func RespondCmd() *cobra.Command {
	cmd := CommentCmd()
	cmd.Use = "respond <job_id|sha> [message]"
	cmd.Short = "Alias for 'comment' - add a comment to a review"
	return cmd
}

func CloseCmd() *cobra.Command {
	var reopen bool

	cmd := &cobra.Command{
		Use:     "close <job_id>",
		Short:   "Close a review (mark as resolved)",
		Aliases: []string{"address"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Ensure daemon is running
			jobID, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || jobID <= 0 {
				return cli.WithHint(cli.InvalidValue(fmt.Errorf("invalid job_id: %s", args[0])), "use a positive job ID from 'roborev list'")
			}

			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			closed := !reopen
			status, body, err := postCloseReview(cmd.Context(), daemonapi.CloseReviewRequest{JobID: jobID, Closed: closed})
			if err != nil {
				return fmt.Errorf("failed to connect to daemon: %w", err)
			}
			if status != http.StatusOK {
				return fmt.Errorf("failed to mark review: %s", body)
			}

			if closed {
				fmt.Printf("Job %d closed\n", jobID)
				session.ReportActionOutput(os.Stdout, telemetry.EventReviewClosed)
			} else {
				fmt.Printf("Job %d reopened\n", jobID)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&reopen, "reopen", false, "reopen a closed review")
	// Deprecated alias for --reopen
	cmd.Flags().BoolVar(&reopen, "unaddress", false, "deprecated: use --reopen")
	_ = cmd.Flags().MarkHidden("unaddress")

	return cmd
}

// postCloseReview sends a close or reopen request to the daemon and returns
// the response status with its body.
func postCloseReview(ctx context.Context, req daemonapi.CloseReviewRequest) (int, string, error) {
	reqBody, _ := json.Marshal(req)
	resp, err := lifecycle.GetDaemonEndpoint().APIClient(5*time.Second).CloseReviewRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), nil
}
