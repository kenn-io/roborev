package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"uuid"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/spf13/cobra"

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
			id, err := strconv.ParseInt(args[0], 10, 64)
			if write && (err != nil || id <= 0) {
				return validationErr(cmd, fmt.Errorf("job must be a positive numeric ID"))
			}
			query, err := kataPublicationSelector(args[0], issueSelector, project)
			if err != nil {
				return validationErr(cmd, err)
			}
			if findings != "" && findings != "comments" && findings != "summary" {
				return validationErr(cmd, fmt.Errorf("findings must be comments or summary"))
			}
			if err := ensureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			api := getDaemonEndpoint().APIClient(0)
			var response *generated.KataPublicationBody
			if write {
				body := generated.KataPublicationRequest{JobID: id}
				if findings != "" {
					body.Findings = &findings
				}
				response, err = api.KataPublish(cmd.Context(), &generated.KataPublishRequestOptions{Body: &body})
			} else {
				response, err = api.KataPublication(cmd.Context(), &generated.KataPublicationRequestOptions{Query: query})
			}
			if err != nil {
				// A daemon without the route answers with a plain 404 the
				// client cannot decode; a structured 404 is a missing review.
				if decode, ok := errors.AsType[*runtime.ResponseDecodeError](err); ok && decode.StatusCode == http.StatusNotFound {
					return fmt.Errorf("daemon does not support Kata publication; restart it")
				}
				if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Detail != nil {
					detail := sanitizeSearchSingleLine(*problem.Detail)
					if strings.TrimSpace(detail) == "" {
						detail = "daemon returned no error detail"
						var status interface{ StatusCode() int }
						if errors.As(err, &status) {
							detail = fmt.Sprintf("daemon returned HTTP %d (%s) without error detail", status.StatusCode(), http.StatusText(status.StatusCode()))
						}
					}
					return kataPublicationError{detail: detail, cause: err}
				}
				return daemonRequestError("Kata publication", err)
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
					fmt.Fprintf(out, "; UID: %s):\n%s", sanitizeSearchSingleLine(root.Comment.UID), sanitizeSearchExcerpt(root.Comment.Body))
				}
				fmt.Fprintln(out)
			}
			showKataDiscussion(out, response.Comments, response.Roots)
			if response.Message != nil && strings.TrimSpace(*response.Message) != "" {
				return fmt.Errorf("publication incomplete: %s", sanitizeSearchSingleLine(*response.Message))
			}
			return nil
		}
	}
	show.RunE = run(false)
	show.Flags().BoolVar(&issueSelector, "issue", false, "read the selector as a Kata issue, including a numeric short ID")
	show.Flags().StringVar(&project, "project", "", "Kata project for a bare issue ref")
	create.RunE = run(true)
	create.Flags().StringVar(&findings, "findings", "", "disclosure for a previously unmarked review: comments or summary")
	root.AddCommand(show, create, kataResponseCmd())
	return root
}

// kataPublicationSelector selects a review job, review UUID, or Kata issue. Numeric
// selectors are jobs unless asIssue is set.
func kataPublicationSelector(selector string, asIssue bool, project string) (*generated.KataPublicationQuery, error) {
	query := &generated.KataPublicationQuery{}
	if id, err := strconv.ParseInt(selector, 10, 64); err == nil && !asIssue {
		if id <= 0 {
			return nil, errors.New("job must be a positive numeric ID")
		}
		query.JobID = &id
	} else if reviewID, err := uuid.Parse(selector); err == nil && !asIssue { //nolint:forbidigo // CLI selector text boundary.
		query.ReviewUUID = &reviewID
	} else {
		query.Issue = &selector
	}
	if project != "" {
		if query.Issue == nil {
			return nil, errors.New("--project requires an issue selector")
		}
		query.Project = &project
	}
	return query, nil
}

// kataPublicationError shows the daemon's sanitized detail while keeping its
// original error, with the HTTP status and generated error, as the cause.
type kataPublicationError struct {
	detail string
	cause  error
}

func (e kataPublicationError) Error() string { return "Kata publication: " + e.detail }
func (e kataPublicationError) Unwrap() error { return e.cause }
