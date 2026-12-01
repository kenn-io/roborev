package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	client "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

func kataCmd() *cobra.Command {
	root := &cobra.Command{Use: "kata", Short: "Inspect or publish review findings in Kata"}
	var findings, project string
	var issueSelector bool
	show := &cobra.Command{Use: "show JOB|REVIEW-UUID|ISSUE", Short: "Show the Kata discussion for a review or issue", Args: cobra.ExactArgs(1)}
	create := &cobra.Command{Use: "create JOB", Short: "Create or resume the Kata publication for a review", Args: cobra.ExactArgs(1)}
	run := func(write bool) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			id, idErr := strconv.ParseInt(args[0], 10, 64)
			if write && (idErr != nil || id <= 0) {
				return validationErr(cmd, fmt.Errorf("job must be a positive numeric ID"))
			}
			if findings != "" && findings != "comments" && findings != "summary" {
				return validationErr(cmd, fmt.Errorf("findings must be comments or summary"))
			}
			if err := ensureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			api := getDaemonEndpoint().APIClient(0)
			var response *generated.KataPublicationBody
			var err error
			if write {
				body := generated.KataPublicationRequest{JobID: id}
				if findings != "" {
					body.Findings = &findings
				}
				response, err = api.KataPublish(cmd.Context(), &generated.KataPublishRequestOptions{Body: &body})
			} else {
				query := &generated.KataPublicationQuery{}
				if issueSelector {
					query.Issue = &args[0]
				} else if idErr == nil && id > 0 {
					query.JobID = &id
				} else if _, parseErr := uuid.Parse(args[0]); parseErr == nil { //nolint:forbidigo // Parse the user-supplied selector.
					query.ReviewUUID = &args[0]
				} else {
					query.Issue = &args[0]
				}
				if project != "" {
					query.Project = &project
				}
				response, err = api.KataPublication(cmd.Context(), &generated.KataPublicationRequestOptions{Query: query})
			}
			if err != nil {
				if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Detail != nil {
					detail := sanitizeSearchSingleLine(*problem.Detail)
					if strings.TrimSpace(detail) == "" {
						detail = "daemon returned no error detail"
						if status, answered := daemonAnswerStatus(err); answered {
							detail = fmt.Sprintf("daemon returned HTTP %d (%s) without error detail", status, http.StatusText(status))
						}
					}
					err = kataPublicationError{detail: detail, cause: err}
				}
				if !write {
					classified := client.ClassifyKataContextError(err)
					if errors.Is(classified, client.ErrKataAuthentication) || errors.Is(classified, client.ErrKataAccess) || errors.Is(classified, context.Canceled) || errors.Is(classified, context.DeadlineExceeded) {
						return fmt.Errorf("kata context: %w", classified)
					}
				}
				status, answered := daemonAnswerStatus(err)
				if answered && status == http.StatusNotFound {
					if _, structured := errors.AsType[generated.ErrorModel](err); !structured {
						return fmt.Errorf("daemon does not support Kata publication; restart it")
					}
				}
				return fmt.Errorf("kata publication: %w", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Status: %s", sanitizeSearchSingleLine(response.State))
			if response.Expired {
				fmt.Fprint(out, " (expired)")
			}
			fmt.Fprintln(out)
			project := sanitizeSearchSingleLine(deref(response.Project))
			if response.IssueUID != nil {
				shortID := sanitizeSearchSingleLine(deref(response.IssueShortID))
				if project != "" && shortID != "" {
					shortID = project + "#" + shortID
				}
				if shortID == "" {
					fmt.Fprintf(out, "Issue: %s\n", sanitizeSearchSingleLine(*response.IssueUID))
				} else {
					fmt.Fprintf(out, "Issue: %s (%s)\n", shortID, sanitizeSearchSingleLine(*response.IssueUID))
				}
			}
			if project != "" {
				fmt.Fprintf(out, "Project: %s\n", project)
			}
			if response.DestinationID != nil {
				fmt.Fprintf(out, "Destination: %s\n", sanitizeSearchSingleLine(*response.DestinationID))
			}
			if response.SourceOutput != nil && *response.SourceOutput != "" {
				fmt.Fprintf(out, "\nOriginal review:\n%s\n", sanitizeSearchExcerpt(*response.SourceOutput))
			}
			if response.Issue != nil {
				fmt.Fprintf(out, "\nIssue: %s\n%s\n", sanitizeSearchSingleLine(response.Issue.Title), sanitizeSearchExcerpt(response.Issue.Body))
			}
			displayedRoots := make(map[string]bool)
			for _, root := range response.Roots {
				handle := ""
				if root.Comment != nil {
					handle = sanitizeSearchSingleLine(deref(root.Comment.Handle))
				}
				if root.EndPosition != nil {
					fmt.Fprintf(out, "Findings %d-%d: %s", root.Position+1, *root.EndPosition+1, sanitizeSearchSingleLine(root.State))
				} else {
					fmt.Fprintf(out, "Finding %d: %s", root.Position+1, sanitizeSearchSingleLine(root.State))
				}
				if handle != "" {
					fmt.Fprintf(out, " %s", handle)
				}
				if root.Comment != nil {
					fmt.Fprintf(out, " (author: %s", sanitizeSearchSingleLine(root.Comment.Author))
					if root.Comment.Teammate != nil {
						fmt.Fprintf(out, "; teammate: %s", sanitizeSearchSingleLine(*root.Comment.Teammate))
					}
					fmt.Fprintf(out, "; UID: %s)", sanitizeSearchSingleLine(root.Comment.UID))
				}
				fmt.Fprintln(out)
				if (response.SourceOutput == nil || *response.SourceOutput == "") && root.Comment != nil && (root.Comment.UID == "" || !displayedRoots[root.Comment.UID]) {
					fmt.Fprintln(out, sanitizeSearchExcerpt(root.Comment.Body))
					if root.Comment.UID != "" {
						displayedRoots[root.Comment.UID] = true
					}
				}
			}
			showKataDiscussion(out, response.Comments, displayedRoots)
			if response.Message != nil && strings.TrimSpace(*response.Message) != "" {
				return fmt.Errorf("publication incomplete: %s", sanitizeSearchSingleLine(*response.Message))
			}
			return nil
		}
	}
	show.RunE = run(false)
	show.Flags().BoolVar(&issueSelector, "issue", false, "Interpret the selector as a Kata issue, including numeric short IDs")
	show.Flags().StringVar(&project, "project", "", "Kata project for an issue or unmarked review")
	create.RunE = run(true)
	create.Flags().StringVar(&findings, "findings", "", "disclosure for a previously unmarked review: comments or summary")
	root.AddCommand(show, create, kataResponseCmd())
	return root
}

// kataPublicationError displays sanitized detail while retaining the daemon's
// original error for HTTP status and cause classification.
type kataPublicationError struct {
	detail string
	cause  error
}

func (e kataPublicationError) Error() string { return e.detail }
func (e kataPublicationError) Unwrap() error { return e.cause }
