package tui

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kit/tui/splitlayout"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	internalgit "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
)

func (m model) handlePromptKey() (tea.Model, tea.Cmd) {
	if job, ok := m.selectedJob(); m.currentView == viewQueue && ok {
		if job.Status == storage.JobStatusDone {
			m.promptFromQueue = true
			cmd := m.dispatchPromptFetch(job.ID)
			return m, cmd
		} else if (job.Status == storage.JobStatusRunning || job.Status == storage.JobStatusQueued) && job.Prompt != "" {
			jobCopy := *job
			m.currentReview = &storage.Review{
				Agent:  job.Agent,
				Prompt: job.Prompt,
				Job:    &jobCopy,
			}
			m.currentView = viewKindPrompt
			m.promptScroll = 0
			m.promptFromQueue = true
			return m, nil
		}
	} else if m.currentView == viewReview && m.currentReview != nil && m.currentReview.Prompt != "" {
		m.currentView = viewKindPrompt
		m.promptScroll = 0
		m.promptFromQueue = false
	} else if m.currentView == viewKindPrompt {
		if m.promptFromQueue {
			m.currentView = viewQueue
			m.promptScroll = 0
			m = m.preserveOrClearReviewOnQueueReturn()
		} else {
			m.currentView = viewReview
			m.promptScroll = 0
		}
	}
	return m, nil
}

func (m model) handleCloseKey() (tea.Model, tea.Cmd) {
	if m.currentView == viewReview && m.currentReview != nil && m.currentReview.ID > 0 {
		if m.currentReview.Job != nil && m.currentReview.Job.PanelRole == storage.PanelRoleMember {
			m.setFlash("Select the panel's synthesis row to close the panel", 3*time.Second, m.currentView)
			return m, nil
		}
		oldState := m.currentReview.Closed
		newState := !oldState
		m.closedSeq++
		seq := m.closedSeq
		m.currentReview.Closed = newState
		var jobID int64
		if m.currentReview.Job != nil {
			jobID = m.currentReview.Job.ID
			m.setJobClosed(jobID, newState)
			m.pendingClosed[jobID] = pendingState{newState: newState, seq: seq}
			m.applyStatsDelta(newState)
		} else {
			m.pendingReviewClosed[m.currentReview.ID] = pendingState{newState: newState, seq: seq}
		}
		return m, m.closeReview(m.currentReview.ID, jobID, newState, oldState, seq)
	} else if job, ok := m.selectedJob(); m.currentView == viewQueue && ok {
		if job.PanelRole == storage.PanelRoleMember {
			m.setFlash("Select the panel's synthesis row to close the panel", 3*time.Second, m.currentView)
			return m, nil
		}
		if job.Status == storage.JobStatusDone && job.Closed != nil {
			oldState := *job.Closed
			newState := !oldState
			m.closedSeq++
			seq := m.closedSeq
			restoreSelection := false
			*job.Closed = newState
			m.pendingClosed[job.ID] = pendingState{newState: newState, seq: seq}
			m.applyStatsDelta(newState)
			// Closing from the split list mutates the QUEUE row's job.Closed
			// above, but with list focus currentView stays viewQueue, so the
			// currentView==viewReview branch above (which flips
			// currentReview.Closed) never runs. Left alone, the detail
			// pane's header would keep showing the OLD closed state
			// indefinitely: splitReconcileDetail's Done-branch idempotency
			// check matches on JobID (and on
			// paneReviewSeenNonTerminal/FinishedAt) -- none of which this
			// close toggle changes, so reconciliation has no reason to
			// refetch and correct it. Flip it optimistically here too, keyed
			// by the SAME seq as the job's pendingClosed entry (no separate
			// pendingClosed-style map for the review side) so
			// handleClosedResultMsg's single rollback-on-failure path, gated
			// on that one seq, can't roll back one half without the other.
			if m.layout == splitlayout.Split && m.currentReview != nil && m.currentReview.JobID == job.ID {
				m.currentReview.Closed = newState
			}
			if m.hideClosed && newState {
				// The rollback restores by msg.jobID (selectJobByID), so it
				// works even when no visible job is left to select.
				m.selectNearestVisibleOrClear(m.selectedIdx)
				restoreSelection = true
			}
			return m, m.closeReviewInBackground(closedResultMsg{jobID: job.ID, newState: newState, oldState: oldState, seq: seq, restoreSelection: restoreSelection, fromKey: true})
		}
	}
	return m, nil
}

func (m model) handleCancelKey() (tea.Model, tea.Cmd) {
	job, ok := m.selectedJob()
	if m.currentView != viewQueue || !ok {
		return m, nil
	}
	if job.PanelRole == storage.PanelRoleMember {
		m.setFlash("Select the panel's synthesis row to cancel the panel", 3*time.Second, m.currentView)
		return m, nil
	}
	if job.Status == storage.JobStatusRunning || job.Status == storage.JobStatusQueued {
		oldStatus := job.Status
		oldFinishedAt := job.FinishedAt
		job.Status = storage.JobStatusCanceled
		now := time.Now()
		job.FinishedAt = &now
		// Canceled jobs are hidden when hideClosed is active
		restoreSelection := false
		if m.hideClosed {
			m.selectNearestVisibleOrClear(m.selectedIdx)
			restoreSelection = true
		}
		return m, m.cancelJob(
			job.ID, oldStatus, oldFinishedAt, restoreSelection,
		)
	}
	return m, nil
}

func (m model) handleRerunKey() (tea.Model, tea.Cmd) {
	job, ok := m.selectedJob()
	if m.currentView != viewQueue || !ok {
		return m, nil
	}
	if job.PanelRole == storage.PanelRoleMember {
		m.setFlash("Select the panel's synthesis row to rerun the panel", 3*time.Second, m.currentView)
		return m, nil
	}
	if job.Status == storage.JobStatusDone || job.Status == storage.JobStatusFailed ||
		job.Status == storage.JobStatusCanceled || job.Status == storage.JobStatusSkipped {
		// A synthesis parent's row stays terminal while its rerun is in
		// flight (see below), so the status check above cannot suppress
		// a second press the way it does for an ordinary job. Without
		// this, a fast double-'r' spawns two full panel runs: the daemon
		// accepts both, since the status IT checks is this same
		// unchanged row. See panelRerunInFlight (tui.go).
		if job.IsSynthesisJob() && m.panelRerunInFlight[job.ID] {
			m.setFlash(
				fmt.Sprintf("Panel rerun already in progress for job #%d", job.ID),
				3*time.Second, m.currentView,
			)
			return m, nil
		}
		cmd := m.startRerun(job, "")
		return m, cmd
	}
	return m, nil
}

func rerunAgentEligible(job *storage.ReviewJob) bool {
	if job == nil || job.PanelRole != "" || job.IsSynthesisJob() || len(job.Experiments) > 0 {
		return false
	}
	if job.Status == storage.JobStatusCanceled && job.WorkerID != "" {
		return false
	}
	return job.Status == storage.JobStatusDone ||
		job.Status == storage.JobStatusFailed ||
		job.Status == storage.JobStatusCanceled ||
		job.Status == storage.JobStatusSkipped
}

func (m model) availableRerunAgents(job *storage.ReviewJob) ([]string, error) {
	repoPath := job.RepoPath
	if job.IsGoalReviewJob() {
		repoPath = daemonapi.GoalReviewConfigRepoPath(job)
	} else if job.WorktreePath != "" {
		repoPath = job.WorktreePath
	}
	repoCfg, err := config.LoadRepoConfig(repoPath)
	if err != nil {
		return nil, err
	}
	cfg := m.globalCfg
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	// Bubble Tea updates carry no context, and a CI job's policy needs Git.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// The daemon checks the policy again with current settings. If it can't be
	// read here, or the TUI's settings predate the review type, offer every
	// agent and let the daemon refuse.
	tools, _ := workerpool.ReviewJobTools(ctx, job, repoPath, cfg)
	current := agent.StorageNameFromConfig(agent.CanonicalName(job.Agent), repoCfg, cfg)
	var available []string
	for _, name := range agent.AvailableNamesFromConfig(repoCfg, cfg) {
		if name == "test" || agent.StorageNameFromConfig(agent.CanonicalName(name), repoCfg, cfg) == current {
			continue
		}
		selected, err := agent.GetAvailableExactWithConfigFromConfig(repoCfg, name, cfg)
		if err != nil || (job.JobType == storage.JobTypeClassify && !agent.IsSchemaAgent(selected)) {
			continue
		}
		if job.IsGoalReviewJob() && goalreview.ValidateAgent(selected) != nil {
			continue
		}
		if agent.ValidateStructuredReviewSelection(job.ReviewType, selected) == nil &&
			agent.ValidateReviewToolSelection(tools, selected, job.Agentic) == nil {
			available = append(available, name)
		}
	}
	return available, nil
}

func (m model) handleRerunAgentKey() (tea.Model, tea.Cmd) {
	job, ok := m.selectedJob()
	if m.currentView != viewQueue || !ok || !rerunAgentEligible(job) {
		return m, nil
	}
	options, err := m.availableRerunAgents(job)
	if err != nil {
		m.setWarningFlash(
			fmt.Sprintf("Cannot load rerun agents: %v", err),
			4*time.Second, viewQueue,
		)
		return m, nil
	}
	if len(options) == 0 {
		m.setFlash("No alternate agents available", 3*time.Second, viewQueue)
		return m, nil
	}
	m.rerunAgentJobID = job.ID
	m.rerunAgentOptions = options
	m.rerunAgentSelected = 0
	m.currentView = viewRerunAgent
	return m, nil
}

func (m *model) closeRerunAgentPicker() {
	m.currentView = viewQueue
	m.rerunAgentJobID = 0
	m.rerunAgentOptions = nil
	m.rerunAgentSelected = 0
}

func (m model) handleRerunAgentPickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.closeRerunAgentPicker()
		return m, nil
	case "up", "k", "ctrl+p":
		if m.rerunAgentSelected > 0 {
			m.rerunAgentSelected--
		}
		return m, nil
	case "down", "j", "ctrl+n":
		if m.rerunAgentSelected < len(m.rerunAgentOptions)-1 {
			m.rerunAgentSelected++
		}
		return m, nil
	case "enter":
		return m.submitRerunAgentChoice()
	default:
		return m, nil
	}
}

func (m model) submitRerunAgentChoice() (tea.Model, tea.Cmd) {
	if m.rerunAgentSelected < 0 || m.rerunAgentSelected >= len(m.rerunAgentOptions) {
		m.closeRerunAgentPicker()
		return m, nil
	}
	var job *storage.ReviewJob
	for i := range m.jobs {
		if m.jobs[i].ID == m.rerunAgentJobID {
			job = &m.jobs[i]
			break
		}
	}
	if !rerunAgentEligible(job) {
		m.closeRerunAgentPicker()
		m.setWarningFlash("Job is no longer eligible for an alternate-agent rerun", 4*time.Second, viewQueue)
		return m, nil
	}
	selectedAgent := m.rerunAgentOptions[m.rerunAgentSelected]
	m.closeRerunAgentPicker()
	cmd := m.startRerun(job, selectedAgent)
	return m, cmd
}

func (m model) handleLogKey2() (tea.Model, tea.Cmd) {
	// From prompt view: view log for the job being viewed
	if m.currentView == viewKindPrompt && m.currentReview != nil && m.currentReview.Job != nil {
		job := m.currentReview.Job
		return m.openLogView(*job, viewQueue)
	}

	job, ok := m.selectedJob()
	if m.currentView != viewQueue || !ok {
		return m, nil
	}
	switch job.Status {
	case storage.JobStatusQueued:
		m.setFlash("Job is queued - not yet running", 2*time.Second, viewQueue)
		return m, nil
	default:
		return m.openLogView(*job, viewQueue)
	}
}

func (m model) handleCommentOpenKey() (tea.Model, tea.Cmd) {
	if job, ok := m.selectedJob(); m.currentView == viewQueue && ok {
		if job.Status == storage.JobStatusDone || job.Status == storage.JobStatusFailed {
			m.openCommentDraft(job.ID)
			m.commentCommit = internalgit.ShortSHA(job.GitRef)
			m.commentFromView = viewQueue
			m.currentView = viewKindComment
		}
		return m, nil
	} else if m.currentView == viewReview && m.currentReview != nil {
		m.openCommentDraft(m.currentReview.JobID)
		m.commentCommit = ""
		if m.currentReview.Job != nil {
			m.commentCommit = internalgit.ShortSHA(
				m.currentReview.Job.GitRef)
		}
		m.commentFromView = viewReview
		m.currentView = viewKindComment
		return m, nil
	}
	return m, nil
}

func (m model) handleCopyKey() (tea.Model, tea.Cmd) {
	if m.currentView == viewReview && m.currentReview != nil && m.currentReview.Output != "" {
		return m, m.copyToClipboard(m.currentReview, m.currentResponses)
	} else if job, ok := m.selectedJob(); m.currentView == viewQueue && ok {
		if job.Status == storage.JobStatusDone || job.Status == storage.JobStatusFailed {
			jobCopy := *job
			return m, m.fetchReviewAndCopy(job.ID, &jobCopy)
		}
		var status string
		switch job.Status {
		case storage.JobStatusQueued:
			status = "queued"
		case storage.JobStatusRunning:
			status = "in progress"
		case storage.JobStatusCanceled:
			status = "canceled"
		default:
			status = string(job.Status)
		}
		m.setFlash(fmt.Sprintf("Job #%d is %s — no review to copy", job.ID, status), 2*time.Second, viewQueue)
		return m, nil
	}
	return m, nil
}

func (m model) handleCommitMsgKey() (tea.Model, tea.Cmd) {
	if job, ok := m.selectedJob(); m.currentView == viewQueue && ok {
		m.commitMsgFromView = m.currentView
		m.commitMsgJobID = job.ID
		m.commitMsgContent = ""
		m.commitMsgScroll = 0
		jobCopy := *job
		return m, m.fetchCommitMsg(&jobCopy)
	} else if m.currentView == viewReview && m.currentReview != nil && m.currentReview.Job != nil {
		job := m.currentReview.Job
		m.commitMsgFromView = m.currentView
		m.commitMsgJobID = job.ID
		m.commitMsgContent = ""
		m.commitMsgScroll = 0
		return m, m.fetchCommitMsg(job)
	}
	return m, nil
}

// handleTabKey moves focus from the list pane to the detail pane in split
// layout when a review is loaded.
func (m model) handleTabKey() (tea.Model, tea.Cmd) {
	if m.layout == splitlayout.Split && m.currentView == viewQueue {
		if !m.selectedReviewLoaded() {
			// Either nothing is loaded, or the loaded review belongs to a
			// job other than the one currently highlighted (e.g. the
			// cursor moved to a running/queued job before the follow-fetch
			// for it landed) -- entering detail focus would hand review
			// actions (close/comment) to the wrong job.
			return m, nil
		}
		m.focus = focusDetail
		m.currentView = viewReview
		return m, nil
	}
	return m, nil
}

// markPanelRerunInFlight records that a panel rerun has been dispatched for
// jobID, so a second dispatch for the same job is suppressed until its
// result lands. See panelRerunInFlight's doc comment (tui.go) -- including
// why writing through a value receiver's shared map is the intended
// behaviour here, and the argument that every entry is removed again.
func (m *model) markPanelRerunInFlight(jobID int64) {
	if m.panelRerunInFlight == nil {
		m.panelRerunInFlight = make(map[int64]bool)
	}
	m.panelRerunInFlight[jobID] = true
}
