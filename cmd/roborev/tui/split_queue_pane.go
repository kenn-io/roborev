package tui

import "go.kenn.io/kit/tui/splitlayout"

// splitStatusWidth is how far the Status column shrinks in the split view while
// the column order is the default, so one long skip reason can't squeeze every
// row's ref and verdict.
const splitStatusWidth = 16

// keepsVerdictColumns reports whether Status and P/F can't be dropped for
// width: the split list has to show which reviews failed, and a custom column
// order decides for itself what matters.
func (m model) keepsVerdictColumns() bool {
	return m.layout == splitlayout.Split && m.usesDefaultColumnOrder()
}

// queuePaneColumns returns the visible queue columns that fit paneW,
// dropping from the end of the user's configured column order (rightmost-
// configured drops first). colSel, colJobID, and colRef always survive, as do
// colStatus and colPF in the split view while the column order is the default.
// Expanded panel members also retain colReviewType to identify each reviewer.
// Estimation: fixed columns use their minimum widths; Ref, Branch, and Repo
// use caps of 22, 20, and 15 characters, and Status is capped in the split view
// while the column order is the default; spacing matches the renderer's.
// renderQueueTable performs the exact layout after this fit check.
func (m model) queuePaneColumns(paneW int, contentWidth map[int]int) []int {
	core := map[int]bool{colSel: true, colJobID: true, colRef: true}
	if m.keepsVerdictColumns() {
		core[colStatus], core[colPF] = true, true
	}
	for _, row := range m.visibleQueueRows() {
		if row.depth == 1 {
			core[colReviewType] = true
			break
		}
	}
	estimate := func(c int) int {
		w := contentWidth[c]
		switch c {
		case colSel:
			return 2
		case colJobID:
			return max(w, 5)
		case colStatus:
			if m.keepsVerdictColumns() {
				return min(w, splitStatusWidth)
			}
			return w
		case colRef:
			return min(max(w, 4), 22)
		case colBranch:
			return min(max(w, 4), 20)
		case colRepo:
			return min(max(w, 4), 15)
		case colReasoning:
			return min(max(w, 9), 16)
		case colReviewType:
			return min(max(w, 11), 20)
		default:
			return w
		}
	}
	tbl := columnTable{selCol: colSel, bordersOn: m.colBordersOn}
	fits := func(cols []int) bool {
		total := 0
		for i, c := range cols {
			total += estimate(c) + tbl.spacing(i, c)
		}
		return total <= paneW
	}

	cols := m.visibleColumns()
	// Drop candidates in reverse configured order until it fits.
	for i := len(m.columnOrder) - 1; i >= 0 && !fits(cols); i-- {
		drop := m.columnOrder[i]
		if core[drop] {
			continue
		}
		next := cols[:0:0]
		for _, c := range cols {
			if c != drop {
				next = append(next, c)
			}
		}
		cols = next
	}
	return cols
}

// renderQueuePaneBody renders the queue table body-only for the split list
// pane: exactly innerH clean lines (no escape codes), header + windowed
// rows, padded with blanks.
func (m model) renderQueuePaneBody(innerW, innerH int) []string {
	rows := m.visibleQueueRows()
	lines := make([]string, 0, innerH)
	if len(rows) == 0 {
		if m.showFirstReview() {
			lines = append(lines, firstReviewLines(innerW, innerH)...)
		} else {
			lines = append(lines, statusStyle.Render("No jobs"))
		}
	} else {
		hasAnyPanel := anyPanelRow(rows)
		treeColor := queueColorEnabled()
		cw := m.queueContentWidths(rows, m.visibleColumns(), hasAnyPanel, treeColor)
		cols := m.queuePaneColumns(innerW, cw)
		// Table header+separator occupy the top of the pane; the rest is rows.
		lines = append(lines, m.renderQueueTable(rows, innerW, max(innerH-2, 1), cols, cw)...)
	}
	for len(lines) < innerH {
		lines = append(lines, "")
	}
	return lines[:innerH]
}
