package tui

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/storage"
	daemonclient "go.kenn.io/roborev/pkg/client/generated"
)

// tui_actions.go contains action/mutation functions extracted from tui.go.
// These are TUI commands that perform side effects: clipboard operations,
// and server API calls (close, cancel, rerun, comment).

func formatClipboardContent(
	review *storage.Review,
	responses []storage.Response,
) string {
	if review == nil || review.Output == "" {
		return ""
	}

	// Build header: "Review #ID /repo/path abc1234"
	// Always use job ID for consistency with queue and review screen display
	// ID priority: Job.ID → JobID → review.ID
	var id int64
	if review.Job != nil && review.Job.ID != 0 {
		id = review.Job.ID
	} else if review.JobID != 0 {
		id = review.JobID
	} else {
		id = review.ID
	}

	var header string
	if id != 0 {
		if review.Job != nil && review.Job.RepoPath != "" {
			// Include repo path and git ref when available
			gitRef := review.Job.GitRef
			// Truncate SHA if it's a full 40-char hex SHA (not a range or branch name)
			if fullSHAPattern.MatchString(gitRef) {
				gitRef = gitrepo.ShortSHA(gitRef)
			}
			header = fmt.Sprintf("Review #%d %s %s\n\n", id, review.Job.RepoPath, gitRef)
		} else {
			header = fmt.Sprintf("Review #%d\n\n", id)
		}
	}

	var b strings.Builder
	b.WriteString(header)
	b.WriteString(review.Output)

	if len(responses) > 0 {
		b.WriteString("\n\n--- Comments ---\n")
		for _, r := range responses {
			timestamp := r.CreatedAt.Format("Jan 02 15:04")
			fmt.Fprintf(&b, "\n[%s] %s:\n", timestamp, r.Responder)
			b.WriteString(r.Response)
			b.WriteString("\n")
		}
	}

	return b.String()
}

func (m model) copyToClipboard(
	review *storage.Review,
	responses []storage.Response,
) tea.Cmd {
	view := m.currentView // Capture view at trigger time
	content := formatClipboardContent(review, responses)
	return func() tea.Msg {
		if content == "" {
			return clipboardResultMsg{err: fmt.Errorf("no content to copy"), view: view}
		}
		err := m.clipboard.WriteText(content)
		return clipboardResultMsg{err: err, view: view}
	}
}

// postClosed sends a closed state change to the server.
// Translates "not found" to a context-specific error message.
func (m model) postClosed(jobID int64, newState bool, notFoundMsg string) error {
	resp, err := m.api.CloseReviewWithResponse(
		m.apiContext(),
		&daemonclient.CloseReviewRequestOptions{
			Body: &daemonclient.CloseReviewRequest{JobID: jobID, Closed: newState},
		},
	)
	if err != nil && resp == nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		err = apiStatusError(resp.StatusCode, resp.Body)
	}
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("%s", notFoundMsg)
	}
	if err != nil {
		return fmt.Errorf("mark review: %w", err)
	}
	return nil
}

func (m model) closeReview(reviewID, jobID int64, newState, oldState bool, seq uint64) tea.Cmd {
	return func() tea.Msg {
		err := m.postClosed(jobID, newState, "review not found")
		return closedResultMsg{fromKey: true, reviewID: reviewID, jobID: jobID, reviewView: true, oldState: oldState, newState: newState, seq: seq, err: err}
	}
}

// closeReviewInBackground updates closed status by job ID.
// Used for optimistic updates from queue view - UI already updated, this syncs to server.
// On error, returns closedResultMsg with oldState for rollback.
func (m model) closeReviewInBackground(msg closedResultMsg) tea.Cmd {
	return func() tea.Msg {
		msg.err = m.postClosed(msg.jobID, msg.newState, "no review for this job")
		return msg
	}
}

// cancelJob sends a cancel request to the server.
// restoreSelection tells the result handler to reselect the job
// if the request fails and the optimistic update is rolled back.
func (m model) cancelJob(
	jobID int64, oldStatus storage.JobStatus,
	oldFinishedAt *time.Time, restoreSelection bool,
) tea.Cmd {
	return func() tea.Msg {
		resp, err := m.api.CancelJobWithResponse(
			m.apiContext(),
			&daemonclient.CancelJobRequestOptions{
				Body: &daemonclient.CancelJobRequest{JobID: jobID},
			},
		)
		if resp != nil && resp.StatusCode != http.StatusOK {
			err = apiStatusError(resp.StatusCode, resp.Body)
		}
		return cancelResultMsg{
			jobID:            jobID,
			oldState:         oldStatus,
			oldFinishedAt:    oldFinishedAt,
			restoreSelection: restoreSelection,
			err:              err,
		}
	}
}

// togglePauseCmd pauses or resumes daemon queue processing, reporting the
// outcome so the optimistic badge update can be reconciled or rolled back.
func (m model) togglePauseCmd(paused bool) tea.Cmd {
	return func() tea.Msg {
		return pauseResultMsg{paused: paused, err: m.callPauseAPI(paused)}
	}
}

func (m model) callPauseAPI(paused bool) error {
	if paused {
		resp, err := m.api.PauseQueueWithResponse(m.apiContext())
		if resp != nil && resp.StatusCode != http.StatusOK {
			err = apiStatusError(resp.StatusCode, resp.Body)
		}
		return err
	}
	resp, err := m.api.UnpauseQueueWithResponse(m.apiContext())
	if resp != nil && resp.StatusCode != http.StatusOK {
		err = apiStatusError(resp.StatusCode, resp.Body)
	}
	return err
}

// startRerun captures rollback state and updates the queue before sending the request.
func (m *model) startRerun(job *storage.ReviewJob, selectedAgent string) tea.Cmd {
	snap := rerunSnapshot{
		jobID: job.ID, agent: selectedAgent, oldAgent: job.Agent,
		oldStatus: job.Status, oldStartedAt: job.StartedAt,
		oldFinishedAt: job.FinishedAt, oldError: job.Error,
		oldClosed: job.Closed, oldVerdict: job.Verdict,
		spawnsNewRun: job.IsSynthesisJob(),
	}
	if snap.spawnsNewRun {
		// Panel reruns create a new run; the original row remains history.
		m.markPanelRerunInFlight(job.ID)
	} else {
		if selectedAgent != "" {
			job.Agent = selectedAgent
		}
		job.Status = storage.JobStatusQueued
		job.StartedAt = nil
		job.FinishedAt = nil
		job.Error = ""
		job.Closed = nil
		job.Verdict = nil
	}
	return m.rerunJob(snap)
}

// rerunJob sends a rerun request to the server for failed/canceled jobs.
func (m model) rerunJob(snap rerunSnapshot) tea.Cmd {
	return func() tea.Msg {
		body := &daemonclient.RerunJobRequest{JobID: snap.jobID}
		if snap.agent != "" {
			body.Agent = &snap.agent
		}
		resp, err := m.api.RerunJobWithResponse(
			m.apiContext(),
			&daemonclient.RerunJobRequestOptions{
				Body: body,
			},
		)
		if resp != nil && resp.StatusCode != http.StatusOK {
			err = apiStatusError(resp.StatusCode, resp.Body)
		}
		return rerunResultMsg{
			jobID:         snap.jobID,
			agent:         snap.agent,
			oldAgent:      snap.oldAgent,
			oldState:      snap.oldStatus,
			oldStartedAt:  snap.oldStartedAt,
			oldFinishedAt: snap.oldFinishedAt,
			oldError:      snap.oldError,
			oldClosed:     snap.oldClosed,
			oldVerdict:    snap.oldVerdict,
			spawnsNewRun:  snap.spawnsNewRun,
			err:           err,
		}
	}
}

// rerunSnapshot captures job state before an optimistic rerun
// update so it can be rolled back if the server request fails.
type rerunSnapshot struct {
	jobID         int64
	agent         string
	oldAgent      string
	oldStatus     storage.JobStatus
	oldStartedAt  *time.Time
	oldFinishedAt *time.Time
	oldError      string
	oldClosed     *bool
	oldVerdict    *string
	// spawnsNewRun is true when the daemon will answer this rerun by
	// enqueueing a BRAND-NEW run with new job IDs instead of re-running
	// this job in place -- i.e. this job is a panel synthesis parent
	// (internal/daemon/server.go routes those to rerunPanelRun, which
	// clones the members and the synthesis row under a fresh
	// panel_run_uuid and leaves the original run intact as history).
	//
	// Captured HERE, at dispatch, rather than looked up when the result
	// lands: both dispatchers already hold the job, whereas by the time
	// rerunResultMsg arrives the job may have left m.jobs (a filter change
	// or a refresh), and a failed lookup would silently pick the wrong
	// branch in handleRerunResultMsg -- which is the one thing this flag
	// exists to get right. See that handler and m.jobAttemptGen's contract
	// clause 2 (tui.go).
	spawnsNewRun bool
}

func (m model) submitComment(jobID int64, text string) tea.Cmd {
	return func() tea.Msg {
		commenter := os.Getenv("USER")
		if commenter == "" {
			commenter = "anonymous"
		}
		resp, err := m.api.AddCommentWithResponse(
			m.apiContext(),
			&daemonclient.AddCommentRequestOptions{
				Body: &daemonclient.AddCommentRequest{
					JobID:     &jobID,
					Commenter: commenter,
					Comment:   strings.TrimSpace(text),
				},
			},
		)
		if resp != nil && resp.StatusCode != http.StatusCreated {
			err = apiStatusError(resp.StatusCode, resp.Body)
		}
		if err != nil {
			return commentResultMsg{jobID: jobID, err: fmt.Errorf("submit comment: %w", err)}
		}

		return commentResultMsg{
			jobID: jobID, err: nil,
			responder: commenter, comment: strings.TrimSpace(text),
		}
	}
}
