package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	googlegithub "github.com/google/go-github/v93/github"

	"go.kenn.io/roborev/internal/review"
)

// CommentMarker is an invisible HTML marker embedded in every roborev PR
// comment so subsequent runs can find and update the existing comment
// instead of creating duplicates.
const CommentMarker = review.CommentMarker

// FindExistingComment searches for an existing roborev comment on the
// given PR. It returns the comment ID if found, or 0 if no match exists.
func (c *Client) FindExistingComment(ctx context.Context, ghRepo string, prNumber int) (int64, error) {
	return c.findCommentWith(ctx, ghRepo, prNumber, CommentMarker, false)
}

func (c *Client) findCommentWith(ctx context.Context, ghRepo string, prNumber int, marker string, first bool) (int64, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return 0, err
	}

	opts := &googlegithub.IssueListCommentsOptions{
		Sort:      ptr("created"),
		Direction: ptr("asc"),
		PerPage:   100,
	}

	var lastID int64
	for {
		comments, resp, err := readGitHub(ctx, "list issue comments", func() ([]*googlegithub.IssueComment, *googlegithub.Response, error) {
			return c.api.Issues.ListComments(ctx, owner, repo, prNumber, opts)
		})
		if err != nil {
			return 0, err
		}
		for _, comment := range comments {
			if strings.Contains(comment.GetBody(), marker) {
				if first {
					return comment.GetID(), nil
				}
				lastID = comment.GetID()
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return lastID, nil
		}
		opts.Page = resp.NextPage
	}
}

// prepareBody prepends the CommentMarker and truncates to
// review.MaxCommentLen, preserving UTF-8 safety.
func prepareBody(body string) string {
	return review.TruncateComment(CommentMarker + "\n" + body)
}

// CreatePRComment posts a new roborev PR comment. It prepends the
// CommentMarker and truncates to review.MaxCommentLen, then always
// creates a new comment (no find/patch).
func (c *Client) CreatePRComment(ctx context.Context, ghRepo string, prNumber int, body string) error {
	_, err := c.createPreparedComment(ctx, ghRepo, prNumber, prepareBody(body))
	return err
}

// RunMarker identifies a panel run in a comment.
func RunMarker(uuid string) string {
	return "<!-- roborev-panel-run:" + uuid + " -->"
}

// CreatePRCommentForRun adopts an existing comment for this run or creates it.
func (c *Client) CreatePRCommentForRun(ctx context.Context, ghRepo string, prNumber int, runUUID, body string) error {
	marker := RunMarker(runUUID)
	id, err := c.findCommentWith(ctx, ghRepo, prNumber, marker, true)
	if err != nil {
		return fmt.Errorf("find panel run comment: %w", err)
	}
	if id != 0 {
		log.Printf("found existing comment for panel run %s", runUUID)
		return nil
	}
	_, err = c.createPreparedComment(ctx, ghRepo, prNumber, prepareBody(body)+"\n"+marker)
	return err
}

// createPreparedComment posts a body that already went through prepareBody.
// Keeping the raw POST separate is what lets UpsertPRComment fall back to a
// create without prepending a second marker or truncating twice.
func (c *Client) createPreparedComment(ctx context.Context, ghRepo string, prNumber int, body string) (int64, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return 0, err
	}
	comment, _, err := c.api.Issues.CreateComment(ctx, owner, repo, prNumber, googlegithub.IssueCommentRequest{
		Body: body,
	})
	if err != nil {
		return 0, fmt.Errorf("create PR comment: %w", err)
	}
	return comment.GetID(), nil
}

// UpsertPRComment creates or updates a roborev PR comment. It prepends
// the CommentMarker, truncates to review.MaxCommentLen, and either
// patches an existing comment or creates a new one.
func (c *Client) UpsertPRComment(ctx context.Context, ghRepo string, prNumber int, body string, knownID int64) (int64, error) {
	body = prepareBody(body)

	patched, knownErr := c.patchKnown(ctx, ghRepo, knownID, body)
	if knownErr != nil && !isGitHubStatus(knownErr, 403) {
		return 0, knownErr
	}
	if patched {
		return knownID, nil
	}
	existingID, err := c.FindExistingComment(ctx, ghRepo, prNumber)
	if err != nil {
		return 0, fmt.Errorf("find existing comment: %w", err)
	}

	if knownErr != nil && existingID == knownID {
		return c.createPreparedComment(ctx, ghRepo, prNumber, body)
	}
	if existingID > 0 {
		if err := c.patchComment(ctx, ghRepo, existingID, body); err != nil {
			if isGitHubStatus(err, 403, 404) {
				log.Printf("warning: patch comment %d: %v (falling back to new comment)", existingID, err)
			} else {
				return 0, fmt.Errorf("patch comment %d: %w", existingID, err)
			}
		} else {
			return existingID, nil
		}
	}
	return c.createPreparedComment(ctx, ghRepo, prNumber, body)
}

// UpdateExistingPRComment updates a marker comment without creating a new one.
// Missing or concurrently deleted comments are successful no-ops. Other errors
// retain the caller's normal delivery and retry behavior.
func (c *Client) UpdateExistingPRComment(ctx context.Context, ghRepo string, prNumber int, body string, knownID int64) (int64, error) {
	body = prepareBody(body)
	patched, knownErr := c.patchKnown(ctx, ghRepo, knownID, body)
	if knownErr != nil && !isGitHubStatus(knownErr, 403) {
		return 0, knownErr
	}
	if patched {
		return knownID, nil
	}
	existingID, err := c.FindExistingComment(ctx, ghRepo, prNumber)
	if err != nil {
		return 0, fmt.Errorf("find existing comment: %w", err)
	}
	if existingID == 0 {
		return 0, nil
	}
	if knownErr != nil && existingID == knownID {
		return 0, knownErr
	}
	if err := c.patchComment(ctx, ghRepo, existingID, body); err != nil {
		if isGitHubStatus(err, 404) {
			return 0, nil
		}
		return 0, fmt.Errorf("patch comment %d: %w", existingID, err)
	}
	return existingID, nil
}

func (c *Client) patchKnown(ctx context.Context, ghRepo string, knownID int64, body string) (bool, error) {
	if knownID == 0 {
		return false, nil
	}
	if err := c.patchComment(ctx, ghRepo, knownID, body); err != nil {
		if isGitHubStatus(err, 404) {
			return false, nil
		}
		return false, fmt.Errorf("patch comment %d: %w", knownID, err)
	}
	return true, nil
}

func (c *Client) patchComment(ctx context.Context, ghRepo string, commentID int64, body string) error {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return err
	}
	_, _, err = c.api.Issues.UpdateComment(ctx, owner, repo, commentID, googlegithub.IssueCommentRequest{
		Body: body,
	})
	if err != nil {
		return fmt.Errorf("edit issue comment: %w", err)
	}
	return nil
}

func isGitHubStatus(err error, statuses ...int) bool {
	var githubErr *googlegithub.ErrorResponse
	if !errors.As(err, &githubErr) {
		return false
	}
	for _, status := range statuses {
		if githubErr.Response != nil && githubErr.Response.StatusCode == status {
			return true
		}
	}
	return false
}
