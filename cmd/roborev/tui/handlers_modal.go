package tui

import (
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"go.kenn.io/roborev/internal/storage"
)

// inputDrafts holds unsent text by job ID, for this session only. Copies of
// the model share the map; Bubble Tea only ever continues from the latest one.
type inputDrafts map[int64]string

// save records the text for a job. Empty text removes the draft.
func (d *inputDrafts) save(jobID int64, text string) {
	if jobID == 0 {
		return
	}
	if text == "" {
		delete(*d, jobID)
		return
	}
	if *d == nil {
		*d = make(inputDrafts)
	}
	(*d)[jobID] = text
}

// openCommentDraft points the comment box at a job, saving the text of the
// job it last held and restoring this job's own.
func (m *model) openCommentDraft(jobID int64) {
	if m.commentJobID == jobID {
		return
	}
	m.commentDrafts.save(m.commentJobID, m.commentText)
	m.commentJobID = jobID
	m.commentText = m.commentDrafts[jobID]
	// The box now owns this text; a second copy would go stale as it is edited.
	delete(m.commentDrafts, jobID)
}

// clearPostedComment drops the text of a comment that was posted. Text that
// changed while the comment was being sent is kept.
func (m *model) clearPostedComment(jobID int64, posted string) {
	if strings.TrimSpace(m.commentDrafts[jobID]) == posted {
		m.commentDrafts.save(jobID, "")
	}
	if m.commentJobID != jobID || strings.TrimSpace(m.commentText) != posted {
		return
	}
	m.commentText = ""
	// A reopened box still needs its job for the next comment.
	if m.currentView != viewKindComment {
		m.commentJobID = 0
	}
}

// handleCommentKey handles key input in the comment modal.
func (m model) handleCommentKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		// The text stays as this job's draft (see openCommentDraft).
		m.currentView = m.commentFromView
		return m, nil
	case "enter":
		if strings.TrimSpace(m.commentText) != "" {
			text := m.commentText
			jobID := m.commentJobID
			m.currentView = m.commentFromView
			return m, m.submitComment(jobID, text)
		}
		return m, nil
	case "backspace":
		if len(m.commentText) > 0 {
			runes := []rune(m.commentText)
			m.commentText = string(runes[:len(runes)-1])
		}
		return m, nil
	default:
		if msg.String() == "shift+enter" || msg.String() == "ctrl+j" {
			m.commentText += "\n"
		} else if len(keyRunes(msg)) > 0 {
			for _, r := range keyRunes(msg) {
				if unicode.IsPrint(r) || r == '\n' || r == '\t' {
					m.commentText += string(r)
				}
			}
		}
		return m, nil
	}
}

// handleFilterKey handles key input in the unified tree filter modal.
func (m model) handleFilterKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.currentView = viewQueue
		m.filterSearch = ""
		m.filterBranchMode = false
		return m, nil
	case "up", "ctrl+p":
		m.filterNavigateUp()
		return m, nil
	case "down", "ctrl+n":
		m.filterNavigateDown()
		return m, nil
	case "right":
		// Expand a collapsed repo node, or retry a failed load
		entry := m.getSelectedFilterEntry()
		if entry != nil && entry.repoIdx >= 0 && entry.branchIdx == -1 {
			node := &m.filterTree[entry.repoIdx]
			needsFetch := node.children == nil && !node.loading
			if !node.expanded || needsFetch {
				node.userCollapsed = false
				if len(node.children) > 0 {
					node.expanded = true
					m.rebuildFilterFlatList()
				} else if !node.loading {
					node.expanded = true
					node.loading = true
					node.fetchFailed = false
					return m, m.fetchBranchesForRepo(
						node.branchScope(), entry.repoIdx, true, m.filterSearchSeq,
					)
				} else {
					// Load in-flight (search-triggered); mark
					// expanded so children show on arrival.
					node.expanded = true
				}
			}
		}
		return m, nil
	case "left":
		// Collapse an expanded repo, or if on a branch, collapse parent
		entry := m.getSelectedFilterEntry()
		if entry != nil {
			collapse := func(idx int) {
				m.filterTree[idx].expanded = false
				if m.filterSearch != "" {
					m.filterTree[idx].userCollapsed = true
				}
				m.rebuildFilterFlatList()
			}
			if entry.branchIdx >= 0 {
				// On a branch: collapse parent and move selection to parent
				collapse(entry.repoIdx)
				for i, e := range m.filterFlatList {
					if e.repoIdx == entry.repoIdx && e.branchIdx == -1 {
						m.filterSelectedIdx = i
						break
					}
				}
			} else if entry.repoIdx >= 0 {
				node := &m.filterTree[entry.repoIdx]
				if node.expanded ||
					(m.filterSearch != "" && !node.userCollapsed) {
					collapse(entry.repoIdx)
				}
			}
		}
		return m, nil
	case "enter":
		entry := m.getSelectedFilterEntry()
		if entry == nil {
			return m, nil
		}
		if entry.repoIdx == -1 {
			// "All" -- clear unlocked filters only
			if !m.lockedRepoFilter {
				m.activeRepoFilter = nil
				m.autoRepoFilter = false
				m.removeFilterFromStack(filterTypeRepo)
			}
			if !m.lockedBranchFilter {
				m.activeBranchFilter = ""
				m.removeFilterFromStack(filterTypeBranch)
			}
		} else if entry.branchIdx == -1 {
			// Repo node -- filter by repo only
			node := m.filterTree[entry.repoIdx]
			if !m.lockedRepoFilter {
				m.activeRepoFilter = node.branchScope()
				m.autoRepoFilter = false
				m.pushFilter(filterTypeRepo)
			}
			if !m.lockedBranchFilter {
				m.activeBranchFilter = ""
				m.removeFilterFromStack(filterTypeBranch)
			}
		} else {
			// Branch node -- filter by repo + branch
			node := m.filterTree[entry.repoIdx]
			branch := node.children[entry.branchIdx]
			if !m.lockedRepoFilter {
				m.activeRepoFilter = node.branchScope()
				m.autoRepoFilter = false
				m.pushFilter(filterTypeRepo)
			}
			if !m.lockedBranchFilter {
				m.activeBranchFilter = branch.name
				m.pushFilter(filterTypeBranch)
			}
		}
		m.currentView = viewQueue
		m.filterSearch = ""
		m.filterBranchMode = false
		m.resetQueueForFilterChange()
		// activeRepoFilter may have changed; refresh the cached
		// classify visibility so the next render/fetch sees the
		// repo-scoped value without hitting disk on the hot path.
		m.recomputeClassifyEffective()
		return m, m.fetchJobs()
	case "backspace":
		if len(m.filterSearch) > 0 {
			runes := []rune(m.filterSearch)
			m.filterSearch = string(runes[:len(runes)-1])
			m.filterSearchSeq++
			m.clearFetchFailed()
			m.filterSelectedIdx = 0
			m.rebuildFilterFlatList()
		}
		return m, m.fetchUnloadedBranches()
	default:
		if len(keyRunes(msg)) > 0 {
			for _, r := range keyRunes(msg) {
				if unicode.IsPrint(r) && !unicode.IsControl(r) {
					m.filterSearch += string(r)
					m.filterSelectedIdx = 0
				}
			}
			m.filterSearchSeq++
			m.clearFetchFailed()
			m.rebuildFilterFlatList()
		}
		return m, m.fetchUnloadedBranches()
	}
}

// clearFetchFailed resets fetchFailed on all tree nodes so that
// changed search text retries previously failed repos.
func (m *model) clearFetchFailed() {
	for i := range m.filterTree {
		m.filterTree[i].fetchFailed = false
	}
}

// maxSearchBranchFetches is the maximum number of concurrent
// search-triggered branch fetches. Counts both already in-flight
// and newly started requests.
const maxSearchBranchFetches = 5

// fetchUnloadedBranches triggers branch fetches for repos that
// haven't loaded branches yet while search text is active. Without
// this, searching for a branch name only matches already-expanded
// repos. At most maxSearchBranchFetches total requests are allowed
// in-flight at once; completions trigger top-up fetches via the
// repoBranchesMsg handler.
func (m *model) fetchUnloadedBranches() tea.Cmd {
	if m.filterSearch == "" {
		return nil
	}
	inFlight := 0
	for i := range m.filterTree {
		if m.filterTree[i].loading {
			inFlight++
		}
	}
	slots := maxSearchBranchFetches - inFlight
	if slots <= 0 {
		return nil
	}
	var cmds []tea.Cmd
	for i := range m.filterTree {
		node := &m.filterTree[i]
		if node.children == nil && !node.loading && !node.fetchFailed {
			node.loading = true
			cmds = append(cmds, m.fetchBranchesForRepo(
				node.branchScope(), i, false, m.filterSearchSeq,
			))
			if len(cmds) >= slots {
				break
			}
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

// handleLogKey handles key input in the log view.
func (m model) handleLogKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "ctrl+d", "esc", "q":
		m.currentView = m.logFromView
		m.fullLog.streaming = false
		return m, nil
	case "x":
		if m.fullLog.jobID > 0 && m.fullLog.streaming {
			if job := m.logViewLookupJob(); job != nil &&
				job.Status == storage.JobStatusRunning {
				oldStatus := job.Status
				oldFinishedAt := job.FinishedAt
				job.Status = storage.JobStatusCanceled
				now := time.Now()
				job.FinishedAt = &now
				m.fullLog.streaming = false
				return m, m.cancelJob(
					job.ID, oldStatus, oldFinishedAt,
					false,
				)
			}
		}
		return m, nil
	case "up", "k", "ctrl+p":
		m.logFollow = false
		if m.logScroll > 0 {
			m.logScroll--
		}
		return m, nil
	case "down", "j", "ctrl+n":
		m.logScroll++
		return m, nil
	case "pgup", "u":
		m.logFollow = false
		pageSize, maxScroll := m.navigationBounds()
		m.logScroll = max(0, min(m.logScroll, maxScroll)-pageSize)
		return m, tea.ClearScreen
	case "pgdown", "d":
		pageSize, maxScroll := m.navigationBounds()
		m.logScroll = min(maxScroll, m.logScroll+pageSize)
		return m, tea.ClearScreen
	case "home", "g":
		m.logFollow = false
		m.logScroll = 0
		return m, nil
	case "end", "G":
		m.logFollow = true
		_, m.logScroll = m.navigationBounds()
		return m, nil
	case "left":
		return m.handlePrevKey()
	case "right":
		return m.handleNextKey()
	case "i":
		m.logCmdExpanded = !m.logCmdExpanded
		return m, tea.ClearScreen
	case "?":
		m.helpFromView = m.currentView
		m.currentView = viewHelp
		m.helpScroll = 0
		return m, nil
	}
	return m, nil
}
