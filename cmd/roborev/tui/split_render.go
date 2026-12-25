package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"go.kenn.io/kit/tui/helplayout"
	"go.kenn.io/kit/tui/helprender"
	"go.kenn.io/kit/tui/splitlayout"

	"go.kenn.io/roborev/internal/config"
)

// splitFooterRows returns the help table for the focused pane.
func (m model) splitFooterRows() [][]helplayout.HelpItem {
	if m.focus == focusDetail {
		rows := [][]helplayout.HelpItem{
			{{Key: "p", Description: "prompt"}, {Key: "c", Description: "comment"}, {Key: "m", Description: "commit"}, {Key: "a", Description: "close"}, {Key: "y", Description: "copy"}},
			{{Key: "↑/↓", Description: "scroll"}, {Key: "←/→", Description: "prev/next"}, {Key: "L", Description: "layout"}, {Key: "esc", Description: "back to list"}, {Key: "?", Description: "commands"}},
		}
		if hint := m.foldHint(); hint != "" {
			rows[0] = append(rows[0], helplayout.HelpItem{Key: "e", Description: hint})
		}
		if m.tasksWorkflowEnabled() {
			rows[0] = append(rows[0], helplayout.HelpItem{Key: "F", Description: "fix"})
		}
		return rows
	}
	rows := filterHelpItem(m.queueHelpRows(), "↵")
	if hint := m.foldHint(); hint != "" {
		at := slices.IndexFunc(rows[0], func(item helplayout.HelpItem) bool { return item.Key == "y" }) + 1
		rows[0] = slices.Insert(rows[0], at, helplayout.HelpItem{Key: "e", Description: hint})
	}
	last := len(rows) - 1
	rows[last] = append(rows[last], helplayout.HelpItem{Key: "L", Description: "layout"}, helplayout.HelpItem{Key: "tab", Description: "focus detail"})
	return rows
}

// filterHelpItem returns a copy of rows with any entry whose key matches key
// removed. Enter is a no-op with the queue focused in split layout (the
// detail pane already follows the cursor), so the split footer omits the
// "↵ review" hint that queueHelpRows carries for the stacked layout.
func filterHelpItem(rows [][]helplayout.HelpItem, key string) [][]helplayout.HelpItem {
	out := make([][]helplayout.HelpItem, len(rows))
	for i, row := range rows {
		filtered := make([]helplayout.HelpItem, 0, len(row))
		for _, item := range row {
			if item.Key == key {
				continue
			}
			filtered = append(filtered, item)
		}
		out[i] = filtered
	}
	return out
}

// renderSplit composes the split screen: full-width title, two bordered
// panes, full-width info line and help footer.
func (m model) renderSplit() string {
	footerRows := m.splitFooterRows()
	footerLines := len(convertAndReflowHelpRows(footerRows, m.width))
	g := m.splitGeometry(m.width, m.height, footerLines)

	title := m.renderQueueTitle()

	listBorder := adaptiveColor("242", "246")
	if m.focus == focusList {
		listBorder = adaptiveColor("125", "205")
	}
	detailBorder := adaptiveColor("242", "246")
	if m.focus == focusDetail {
		detailBorder = adaptiveColor("125", "205")
	}

	listPane := splitlayout.PaneStyle(listBorder, g.ListOuterW, g.BodyH).
		Render(strings.Join(m.renderQueuePaneBody(g.ListInnerW, g.ListInnerH), "\n"))
	detailPane := splitlayout.PaneStyle(detailBorder, g.DetailOuterW, g.BodyH).
		Render(strings.Join(m.renderDetailPane(g.DetailInnerW, g.DetailInnerH), "\n"))
	body := lipgloss.JoinHorizontal(lipgloss.Top, listPane, detailPane)

	info := m.splitInfoLine(g)
	footer := helprender.RenderHelpTable(convertAndReflowHelpRows(footerRows, m.width), helpTableStyles)

	return title + "\x1b[K\n" + body + "\n" + info + "\x1b[K\n" + footer + "\x1b[K\x1b[J"
}

// splitInfoLine shows the flash (if any) or the focused pane's position.
func (m model) splitInfoLine(g splitlayout.Geom) string {
	if flash := m.renderFlash(m.currentView); flash != "" {
		return flash
	}
	if m.focus == focusDetail && m.currentReview != nil {
		// Exactly the condition renderDetailPane renders the review body
		// under: anything looser describes content that is not on screen
		// (a status card for a queued/running job, or the loading/error
		// card while a stale attempt's review is being refetched).
		if m.selectedReviewLoaded() {
			start, end, total := m.reviewPaneScrollInfo(g.DetailInnerW, g.DetailInnerH)
			if total > end-start {
				return statusStyle.Render(fmt.Sprintf("[%d-%d of %d lines]", start+1, end, total))
			}
		}
		return ""
	}
	rows := m.visibleQueueRows()
	idx := visibleSelectedRowIndex(rows, m.selectedJobID)
	if idx >= 0 {
		return statusStyle.Render(fmt.Sprintf("%d/%d jobs", idx+1, len(rows)))
	}
	return ""
}

// handleSplitMouse handles mouse events while the split layout is active:
// click focuses/selects by x-coordinate (list side selects a row and keeps
// list focus; detail side focuses the detail pane), wheel scrolls whichever
// pane the cursor is over regardless of current focus. A list-side selection
// change (click or wheel) schedules the debounced detail follow so the
// detail pane catches up, mirroring the keyboard nav wrapper in
// handleKeyMsg -- but only when the selection actually moved: a click on
// the already-selected row, or a wheel at a boundary where the move
// clamps in place, must not reset reviewScroll via scheduleDetailFollow.
// List-side wheel routes through the shared queueNavUp/queueNavDown
// helpers (handlers.go), so it prefetches near the end of loaded data and
// resumes pagination at the bottom boundary exactly like keyboard
// navigation; the nav cmd is batched with the detail-follow cmd.
func (m model) handleSplitMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	mouse := msg.Mouse()
	footerRows := m.splitFooterRows()
	g := m.splitGeometry(m.width, m.height, len(convertAndReflowHelpRows(footerRows, m.width)))

	if m.splitDragging {
		switch msg.(type) {
		case tea.MouseMotionMsg:
			if mouse.Button != tea.MouseLeft {
				return m, nil
			}
			return m.resizeSplitTo(mouse.X), nil
		case tea.MouseReleaseMsg:
			return m.finishSplitDrag()
		default:
			return m, nil
		}
	}

	switch msg.(type) {
	case tea.MouseWheelMsg:
		if mouse.X < g.ListOuterW {
			prevSelected := m.selectedJobID
			var navCmd tea.Cmd
			switch mouse.Button {
			case tea.MouseWheelUp:
				m, navCmd = m.queueNavUp()
			case tea.MouseWheelDown:
				m, navCmd = m.queueNavDown()
			default:
				return m, nil
			}
			mm, followCmd := m.followSelectionChange(prevSelected)
			return mm, tea.Batch(navCmd, followCmd)
		}
		var delta int
		switch mouse.Button {
		case tea.MouseWheelUp:
			delta = -3
		case tea.MouseWheelDown:
			delta = 3
		default:
			return m, nil
		}
		m.reviewScroll += delta
		if m.reviewScroll < 0 {
			m.reviewScroll = 0
		}
		if m.mdCache != nil && m.reviewScroll > m.mdCache.lastReviewMaxScroll {
			m.reviewScroll = m.mdCache.lastReviewMaxScroll
		}
		return m, nil
	case tea.MouseClickMsg:
		if mouse.Button != tea.MouseLeft {
			return m, nil
		}
		if splitDividerHit(mouse.X, mouse.Y, g) {
			return m.startSplitDrag(mouse.X, g), nil
		}
		if mouse.X < g.ListOuterW {
			rows := m.visibleQueueRows()
			idx := m.splitListRowAt(rows, mouse.Y, g)
			if idx < 0 || idx >= len(rows) {
				return m, nil
			}
			prevSelected := m.selectedJobID
			m = m.moveSelectionToJobID(rows[idx].job.ID)
			m.focus = focusList
			m.currentView = viewQueue
			return m.followSelectionChange(prevSelected)
		}
		if m.selectedReviewLoaded() {
			// Same reasoning as handleTabKey's split branch: this click
			// enters viewReview from a review the follow-fetch already
			// loaded, not a fresh dispatch, so stamp the origin explicitly
			// rather than leave a stale reviewFromView in place. The
			// selectedReviewLoaded guard (rather than a bare
			// currentReview != nil check) additionally rules out a stale
			// review left over from a previously selected job -- see
			// handleTabKey's identical guard for the full rationale.
			m.reviewFromView = viewQueue
			m.focus = focusDetail
			m.currentView = viewReview
		}
		return m, nil
	default:
		return m, nil
	}
}

// splitDividerHit reports whether (x, y) is on the vertical border between
// the two panes. The body starts one row below the full-width title and is
// g.BodyH tall, so clicks on the title, info line, or footer never start a
// drag.
func splitDividerHit(x, y int, g splitlayout.Geom) bool {
	if y < 1 || y > g.BodyH {
		return false
	}
	return x >= g.ListOuterW-2 && x <= g.ListOuterW
}

func (m model) startSplitDrag(x int, g splitlayout.Geom) model {
	m.splitDragging = true
	m.splitDragStartX = x
	m.splitDragStartWidth = g.ListOuterW
	m.splitDragPrevWidth = m.splitListWidth
	m.splitDragTouched = false
	return m
}

func (m model) resizeSplitTo(x int) model {
	width := m.splitDragStartWidth + (x - m.splitDragStartX)
	width = clampSplitListWidth(width, m.width)
	if width == m.splitDragStartWidth {
		// Returning to the starting divider position restores the previous
		// override (possibly automatic) and saves nothing on release.
		m.splitListWidth = m.splitDragPrevWidth
		return m
	}
	m.splitListWidth = width
	m.splitDragTouched = true
	return m
}

func (m model) finishSplitDrag() (tea.Model, tea.Cmd) {
	m.splitDragging = false
	touched := m.splitDragTouched
	m.splitDragTouched = false
	if !touched {
		return m, nil
	}
	saveWidth := m.splitListWidth != m.splitDragPrevWidth
	// Reuse the resize path even when the drag ends back at its starting
	// position: a job that started mid-drag may have built its live log
	// formatter from the temporary width, and the list may need a refill.
	res, resizeCmd := m.handleWindowSizeMsg(tea.WindowSizeMsg{
		Width:  m.width,
		Height: m.height,
	})
	m = res.(model)
	var saveCmd tea.Cmd
	if saveWidth {
		saveCmd = m.saveSplitListWidth()
	}
	return m, tea.Batch(resizeCmd, saveCmd)
}

func (m model) saveSplitListWidth() tea.Cmd {
	width := m.splitListWidth
	return func() tea.Msg {
		// Refuse a file that does not load, so editing cannot replace a bad value.
		if _, err := config.LoadGlobal(); err != nil {
			return configSaveErrMsg{err: fmt.Errorf("load config: %w", err)}
		}
		if err := config.EditGlobal(func(doc map[string]any) {
			setSetting(configTable(doc, "tui"), "split_list_width", width)
		}); err != nil {
			return configSaveErrMsg{err: fmt.Errorf("save config: %w", err)}
		}
		return nil
	}
}

// queuePaneRowCapacity returns the number of queue data rows the split list
// pane can currently display. Mirrors renderQueuePaneBody's row BUDGET
// exactly: `max(innerH-2, 1)`, passed to renderQueueTable unconditionally --
// even in compact mode, where the 2-line header/separator isn't actually
// drawn on screen but the freed rows are padded with blank lines rather
// than repurposed for more data rows (see renderQueuePaneBody). There is
// deliberately no compact-mode special case here: that would overestimate
// capacity by 2 relative to what's actually rendered, one root cause behind
// the pagination-refill bug this helper was introduced to fix. Contrast
// with splitListRowAt's OWN (unrelated) compact adjustment below, which is
// about the on-screen y-offset of the header that IS or ISN'T drawn, not
// about the row budget.
func (m model) queuePaneRowCapacity() int {
	footerRows := m.splitFooterRows()
	g := m.splitGeometry(m.width, m.height, len(convertAndReflowHelpRows(footerRows, m.width)))
	return max(g.ListInnerH-2, 1)
}

// splitListRowAt maps a screen row y to the index of the visible queue row
// drawn there (into rows, the caller's m.visibleQueueRows()), or -1 when y
// misses the data rows. Mirrors handleQueueMouseClick's window math
// (handlers_queue.go) with split pane offsets: title band (1) + pane top
// border (1) + the table header/separator lines renderQueueTable actually
// draws on screen before the data rows (2 normally, 0 in compact mode --
// see renderQueueTable's compact stripping). This tableHeaderLines is
// distinct from queuePaneRowCapacity's row budget (which stays innerH-2
// regardless of compact mode, matching what renderQueuePaneBody actually
// passes to renderQueueTable) -- it's purely about where the data rows
// start on screen.
func (m model) splitListRowAt(rows []queueRow, y int, g splitlayout.Geom) int {
	if len(rows) == 0 {
		return -1
	}
	tableHeaderLines := 2
	if m.queueCompact() {
		tableHeaderLines = 0
	}
	visibleRows := m.queuePaneRowCapacity()
	start, end := queueWindowStart(len(rows), visibleSelectedRowIndex(rows, m.selectedJobID), visibleRows)

	offset := 1 + 1 + tableHeaderLines // title + pane border + table header/separator
	row := y - offset
	if row < 0 || row >= visibleRows {
		return -1
	}
	idx := start + row
	if idx < start || idx >= end {
		return -1
	}
	return idx
}
