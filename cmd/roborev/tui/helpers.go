package tui

import (
	"regexp"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	gansi "charm.land/glamour/v2/ansi"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
	"github.com/rivo/uniseg"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
)

// Filter type constants used in filterStack and popFilter/pushFilter.
const (
	filterTypeRepo   = "repo"
	filterTypeBranch = "branch"
)

// branchNone is the sentinel value for jobs with no branch information.
const branchNone = "(none)"

// Some embedded terminals forward Enter as LF (ctrl+j) instead of CR.
// Only use this in non-text-entry flows where ctrl+j is not meaningful input.
func isSubmitKey(msg tea.KeyMsg) bool {
	key := msg.Key()
	switch key.Code {
	case tea.KeyEnter:
		return true
	}
	if key.Mod.Contains(tea.ModCtrl) && key.Code == 'j' {
		return true
	}
	return key.Text == "\r" || key.Text == "\n"
}

func keyRunes(msg tea.KeyMsg) []rune {
	key := msg.Key()
	if key.Text != "" {
		return []rune(key.Text)
	}
	if key.Code == tea.KeySpace {
		return []rune{' '}
	}
	if key.Mod != 0 {
		return nil
	}
	if key.Code >= 0 && key.Code <= unicode.MaxRune && unicode.IsPrint(key.Code) {
		return []rune{key.Code}
	}
	return nil
}

// setFlash sets a flash message with the given duration and view.
func (m *model) setFlash(msg string, d time.Duration, v viewKind) {
	m.flashMessage = msg
	m.flashExpiresAt = time.Now().Add(d)
	m.flashView = v
	m.flashWarning = false
	m.flashErrorKind = ""
}

func (m *model) setWarningFlash(msg string, d time.Duration, v viewKind) {
	m.flashMessage = msg
	m.flashExpiresAt = time.Now().Add(d)
	m.flashView = v
	m.flashWarning = true
	m.flashErrorKind = ""
}

// markFlashError records that the current flash shows a failed core action.
// reportVisibleErrors counts it once the flash is on screen.
func (m *model) markFlashError(kind string, jobID int64) {
	m.flashErrorKind = kind
	m.flashErrorJobID = jobID
}

// reportVisibleErrors counts failures whose flash or split pane error is on
// screen for the first time. A flash that expires or is replaced while another
// view is showing never counts.
func (m *model) reportVisibleErrors() tea.Cmd {
	var cmds []tea.Cmd
	if m.flashErrorKind != "" && m.flashOnScreen() {
		cmds = append(cmds, m.reportErrorShown(m.flashErrorKind, m.flashErrorJobID))
		m.flashErrorKind = ""
	}
	if m.paneErrorJobID != 0 {
		switch {
		case m.splitDetailErr == nil || m.selectedJobID != m.paneErrorJobID:
			m.paneErrorJobID = 0
		case m.reviewPaneErrorOnScreen():
			cmds = append(cmds, m.reportErrorShown(telemetry.EventReviewViewed, m.paneErrorJobID))
			m.paneErrorJobID = 0
		}
	}
	return tea.Batch(cmds...)
}

// flashOnScreen reports whether viewContent's renderer for the current view
// draws the flash. Keep it in step with the renderFlash call sites.
func (m model) flashOnScreen() bool {
	if m.renderFlash(m.currentView) == "" {
		return false
	}
	switch {
	case m.currentView == viewTasks:
		return !m.fixShowHelp
	case m.splitActive():
		return true
	case m.currentView == viewReview:
		return m.currentReview != nil
	case m.currentView == viewQueue:
		return true
	}
	return false
}

// reviewPaneErrorOnScreen mirrors renderDetailPane's done-job branch: the
// load error shows only while no review for the selected attempt is loaded.
func (m model) reviewPaneErrorOnScreen() bool {
	if m.splitDetailErr == nil || !m.splitActive() || m.selectedReviewLoaded() {
		return false
	}
	job, ok := m.selectedJob()
	return ok && job.Status == storage.JobStatusDone
}

// reportErrorShown counts a review-load failure once per job until the
// selection moves, the user opens the review again, or a review loads.
func (m *model) reportErrorShown(kind string, jobID int64) tea.Cmd {
	if kind == telemetry.EventReviewViewed {
		if m.reviewErrReportedJobID == jobID {
			return nil
		}
		m.reviewErrReportedJobID = jobID
	}
	return m.reportAction(telemetry.EventErrorShown, map[string]any{telemetry.PropertyKind: kind})
}

func (m model) renderFlash(view viewKind) string {
	if m.flashMessage == "" || !time.Now().Before(m.flashExpiresAt) || m.flashView != view {
		return ""
	}
	if m.flashWarning {
		return warningFlashStyle.Render(strings.Fields(m.flashMessage)...) // Render joins with spaces: one row
	}
	return flashStyle.Render(strings.Fields(m.flashMessage)...)
}

// selectedJob returns the currently selected job (a panel parent / standalone
// job in m.jobs, or a side-fetched panel member), resolved by selectedJobID.
// selectedJobID is the single selection identity; selectedIdx is a render hint
// only. Returns nil,false when nothing is selected or the id is not loaded.
func (m *model) selectedJob() (*storage.ReviewJob, bool) {
	if m.selectedJobID == 0 {
		return nil, false
	}
	for i := range m.jobs {
		if m.jobs[i].ID == m.selectedJobID {
			return &m.jobs[i], true
		}
	}
	for _, members := range m.panelMembers {
		for i := range members {
			if members[i].ID == m.selectedJobID {
				return &members[i], true
			}
		}
	}
	return nil, false
}

// selectedReviewLoaded reports whether m.currentReview is populated AND
// belongs to the currently selected job's CURRENT attempt. Split layout's
// list and detail panes advance independently: selecting a different (e.g.
// running or queued) job updates selectedJobID immediately, while the detail
// pane's review only catches up once the debounced follow-fetch lands (or
// never, if the newly selected job has no review at all). Entry points that
// hand review-scoped actions (close/comment/fix/scroll) to m.currentReview --
// entering detail focus via tab or a detail-pane click -- must use this
// instead of a bare `m.currentReview != nil` check, or those actions can
// land on the stale review's job instead of the one now highlighted.
//
// A JobID match alone can still name a PREVIOUS attempt's review: job IDs
// are reused across reruns, and an external rerun (another client) arrives
// as a plain jobs-refresh status change with no local handleRerunResultMsg
// to clear the loaded review. Mirror splitReconcileDetail's attempt-freshness
// signals: an observed queued/running window since the review was loaded
// (paneReviewSeenNonTerminal) means a fresh attempt exists that has not been
// accepted yet; a job currently in a non-terminal state definitionally
// outdates the loaded review (renderDetailPane shows a status card for it,
// not the review, so acting on the review would target invisible content);
// and for a done job the completion-timestamp comparison catches a rerun
// whose whole queued/running window fell between two jobs refreshes. A
// failed job needs no extra check here: splitReconcileDetail rebuilds its
// synthesized review synchronously on the same jobs refresh that observes
// the failure.
func (m *model) selectedReviewLoaded() bool {
	if m.currentReview == nil {
		return false
	}
	job, ok := m.selectedJob()
	if !ok {
		// An anchored review's job can be absent from m.jobs entirely:
		// hide-closed prunes a just-closed job from the refresh while
		// handleJobsMsg deliberately preserves the review-anchored
		// selection. There is no row to check freshness against, and the
		// loaded review is the only truth the TUI holds for the job the
		// user is reading -- treat it as loaded so the pane keeps
		// rendering it and review actions (unclose, comment) still work.
		// JobID != 0 excludes synthetic prompt-only reviews, which set
		// only the embedded Job.
		return m.currentReview.JobID != 0 && m.currentReview.JobID == m.selectedJobID
	}
	if m.currentReview.JobID != job.ID {
		return false
	}
	if m.paneReviewSeenNonTerminalJob == job.ID {
		return false
	}
	switch job.Status {
	case storage.JobStatusDone:
		return !reviewJobCompletionChanged(m.currentReview, job)
	case storage.JobStatusFailed:
		// Failed needs the completion-identity check too: a rerun whose
		// whole queued/running window fell between refreshes and then
		// FAILED leaves a loaded earlier attempt (its done review, or an
		// identically-worded earlier failure) matching on JobID with the
		// observation signal never set. The failure synthesis embeds the
		// row's FinishedAt at build time, so the comparison works for
		// synthesized reviews exactly as for fetched ones.
		return !reviewJobCompletionChanged(m.currentReview, job)
	default:
		return false
	}
}

// selectedIsMember reports whether selectedJobID names a side-fetched panel
// member (present in panelMembers, absent from m.jobs). Used to keep a member
// selected across a parents-only refresh, since the member is not in m.jobs.
func (m *model) selectedIsMember() bool {
	if m.selectedJobID == 0 {
		return false
	}
	for i := range m.jobs {
		if m.jobs[i].ID == m.selectedJobID {
			return false
		}
	}
	for _, members := range m.panelMembers {
		for i := range members {
			if members[i].ID == m.selectedJobID {
				return true
			}
		}
	}
	return false
}

// selectJobByID restores selection to a specific job if it is still loaded.
func (m *model) selectJobByID(jobID int64) bool {
	for i := range m.jobs {
		if m.jobs[i].ID == jobID {
			m.selectedIdx = i
			m.selectedJobID = jobID
			return true
		}
	}
	return false
}

// mutateJob finds a job by ID and applies the mutation function.
// Returns true if the job was found and mutated.
func (m *model) mutateJob(id int64, fn func(*storage.ReviewJob)) bool {
	for i := range m.jobs {
		if m.jobs[i].ID == id {
			fn(&m.jobs[i])
			return true
		}
	}
	return false
}

// applyStatsDelta adjusts jobStats for a closed state change.
// closed=true means marking as closed (+Closed, -Open).
func (m *model) applyStatsDelta(closed bool) {
	if closed {
		m.jobStats.Closed++
		m.jobStats.Open--
	} else {
		m.jobStats.Closed--
		m.jobStats.Open++
	}
}

// setJobClosed updates the closed state for a job by ID.
// Handles nil pointer by allocating if necessary.
func (m *model) setJobClosed(jobID int64, state bool) {
	m.mutateJob(jobID, func(job *storage.ReviewJob) {
		if job.Closed == nil {
			job.Closed = new(bool)
		}
		*job.Closed = state
	})
}

// setJobStatus updates the status for a job by ID.
func (m *model) setJobStatus(jobID int64, status storage.JobStatus) {
	m.mutateJob(jobID, func(job *storage.ReviewJob) {
		job.Status = status
	})
}

// setJobFinishedAt updates the FinishedAt for a job by ID.
func (m *model) setJobFinishedAt(jobID int64, finishedAt *time.Time) {
	m.mutateJob(jobID, func(job *storage.ReviewJob) {
		job.FinishedAt = finishedAt
	})
}

// setJobStartedAt updates the StartedAt for a job by ID.
func (m *model) setJobStartedAt(jobID int64, startedAt *time.Time) {
	m.mutateJob(jobID, func(job *storage.ReviewJob) {
		job.StartedAt = startedAt
	})
}

// setJobError updates the Error for a job by ID.
func (m *model) setJobError(jobID int64, errMsg string) {
	m.mutateJob(jobID, func(job *storage.ReviewJob) {
		job.Error = errMsg
	})
}

// wrapText wraps text to the specified width, preserving existing line breaks
// and breaking at word boundaries when possible. Uses runewidth for correct
// display width calculation with Unicode and wide characters.
func wrapText(text string, width int) []string {
	if width <= 0 {
		width = 100
	}

	var result []string
	for line := range strings.SplitSeq(text, "\n") {
		lineWidth := runewidth.StringWidth(line)
		if lineWidth <= width {
			result = append(result, line)
			continue
		}

		// Wrap long lines using display width
		for runewidth.StringWidth(line) > width {
			runes := []rune(line)
			breakPoint := 0
			currentWidth := 0
			firstGlyph := 0

			// Walk glyphs up to the width limit. A glyph is what a terminal
			// draws as one character and may be several runes: a flag, an
			// emoji carrying a skin tone, a family joined by zero-width
			// joiners. The loop above asks StringWidth, which counts a family
			// as the two columns it occupies; adding its runes up gives eight,
			// and a break between them tears the glyph apart.
			rest := line
			state := -1
			for len(rest) > 0 {
				var cluster string
				cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
				n := len([]rune(cluster))
				if firstGlyph == 0 {
					firstGlyph = n
				}
				gw := runewidth.StringWidth(cluster)
				if currentWidth+gw > width {
					break
				}
				currentWidth += gw
				breakPoint += n
			}

			// Ensure forward progress: if the first glyph is wider than width,
			// take at least one glyph to avoid an infinite loop.
			if breakPoint == 0 {
				breakPoint = firstGlyph
			}

			// Try to find a space to break at (look back from breakPoint)
			bestBreak := breakPoint
			scanWidth := 0
			for i := breakPoint - 1; i >= 0; i-- {
				if runes[i] == ' ' {
					bestBreak = i
					break
				}
				scanWidth += runewidth.RuneWidth(runes[i])
				if scanWidth > width/2 {
					break // Don't look back too far
				}
			}

			result = append(result, string(runes[:bestBreak]))
			line = strings.TrimLeft(string(runes[bestBreak:]), " ")
		}
		if len(line) > 0 {
			result = append(result, line)
		}
	}

	return result
}

// wrapLine wraps a single line (no embedded newlines) to the given
// display width, breaking at word boundaries when possible. Returns
// at least one element even for empty input.
func wrapLine(line string, width int) []string {
	if width <= 0 {
		width = 100
	}
	if runewidth.StringWidth(line) <= width {
		return []string{line}
	}
	var result []string
	for runewidth.StringWidth(line) > width {
		runes := []rune(line)
		breakPoint := 0
		currentWidth := 0
		for i, r := range runes {
			rw := runewidth.RuneWidth(r)
			if currentWidth+rw > width {
				break
			}
			currentWidth += rw
			breakPoint = i + 1
		}
		if breakPoint == 0 {
			breakPoint = 1
		}
		bestBreak := breakPoint
		scanWidth := 0
		for i := breakPoint - 1; i >= 0; i-- {
			if runes[i] == ' ' {
				bestBreak = i
				break
			}
			scanWidth += runewidth.RuneWidth(runes[i])
			if scanWidth > width/2 {
				break
			}
		}
		// Guarantee forward progress: if the backward scan landed
		// at index 0 (e.g. space at position 0, very narrow width),
		// fall back to breakPoint which is always >= 1.
		if bestBreak == 0 {
			bestBreak = breakPoint
		}
		result = append(result, string(runes[:bestBreak]))
		// Skip the break-point space only when it is a true
		// word separator (non-space on both sides). This preserves
		// whitespace-only lines and indentation runs verbatim.
		isWordSep := bestBreak < len(runes) &&
			runes[bestBreak] == ' ' &&
			bestBreak > 0 && runes[bestBreak-1] != ' ' &&
			bestBreak+1 < len(runes) && runes[bestBreak+1] != ' '
		if isWordSep {
			line = string(runes[bestBreak+1:])
		} else {
			line = string(runes[bestBreak:])
		}
	}
	if len(line) > 0 {
		result = append(result, line)
	}
	if len(result) == 0 {
		return []string{""}
	}
	return result
}

// markdownCache caches glamour-rendered lines for review and prompt views.
// Stored as a pointer in model so that View() (value receiver) can update
// the cache and have it persist across bubbletea's model copies.
//
// glamourStyle is cached to avoid terminal queries during rendering. A
// BackgroundColorMsg updates it and invalidates rendered lines.
type markdownCache struct {
	glamourStyle gansi.StyleConfig // custom style derived from dark/light
	colorProfile termenv.Profile   // color profile for glamour rendering (Ascii when NO_COLOR)
	tabWidth     int               // tab expansion width (default 2)

	reviewLines  []string
	reviewID     int64
	reviewWidth  int
	reviewText   string // raw input text used to produce reviewLines
	reviewStyled bool

	promptLines []string
	promptID    int64
	promptWidth int
	promptText  string // raw input text used to produce promptLines

	releaseNotesLines []string
	releaseNotesWidth int
	releaseNotesText  string // raw markdown used to produce releaseNotesLines

	// Max scroll positions computed during the last render.
	// Stored here (in the shared pointer) so key handlers can clamp
	// scroll values even though View() uses a value receiver.
	lastReviewMaxScroll    int
	lastPromptMaxScroll    int
	lastReviewVisibleLines int
	lastPromptVisibleLines int
}

// newMarkdownCache creates an initial palette without reading stdin. Bubble Tea
// detects the terminal background after its input loop starts.
func newMarkdownCache(tabWidth int) *markdownCache {
	style := streamfmt.InitialGlamourStyle()
	profile := streamfmt.ResolveColorProfile()
	if tabWidth <= 0 {
		tabWidth = 2
	} else if tabWidth > 16 {
		tabWidth = 16
	}
	return &markdownCache{glamourStyle: style, colorProfile: profile, tabWidth: tabWidth}
}

// truncateLongLines normalizes tabs and truncates lines inside fenced code
// blocks that exceed maxWidth, so glamour won't word-wrap them. Prose lines
// outside code blocks are left intact for glamour to word-wrap naturally.
//
// Fence detection follows CommonMark rules: 0-3 spaces of indentation
// followed by 3+ backticks or 3+ tildes. A closing fence must use the
// same character and be at least as long as the opening fence.
func truncateLongLines(text string, maxWidth int, tabWidth int) string {
	if maxWidth <= 0 {
		return text
	}
	if tabWidth <= 0 {
		tabWidth = 2
	} else if tabWidth > 16 {
		tabWidth = 16
	}
	// Expand tabs to spaces. runewidth counts tabs as width 0 but
	// terminals expand them to up to 8 columns, causing width mismatch.
	text = strings.ReplaceAll(text, "\t", strings.Repeat(" ", tabWidth))
	lines := strings.Split(text, "\n")
	var fenceChar byte // '`' or '~' for the opening fence
	var fenceLen int   // length of the opening fence run
	for i, line := range lines {
		if fenceLen == 0 {
			// Not inside a code block — check for opening fence.
			if ch, n, _ := parseFence(line); n > 0 {
				fenceChar = ch
				fenceLen = n
			}
			continue
		}
		// Inside a code block — check for closing fence.
		// Closing fences must have whitespace-only trailing content.
		if ch, n, wsOnly := parseFence(line); n >= fenceLen && ch == fenceChar && wsOnly {
			fenceLen = 0
			continue
		}
		if runewidth.StringWidth(line) > maxWidth {
			lines[i] = runewidth.Truncate(line, maxWidth, "")
		}
	}
	return strings.Join(lines, "\n")
}

// parseFence checks if line is a CommonMark fenced code block delimiter.
// Returns the fence character ('`' or '~'), the run length, and whether
// trailing content is whitespace-only (required for closing fences).
// Returns (0, 0, false) if the line is not a valid fence.
// Allows 0-3 leading spaces.
func parseFence(line string) (byte, int, bool) {
	// Strip up to 3 leading spaces.
	indent := 0
	for indent < 3 && indent < len(line) && line[indent] == ' ' {
		indent++
	}
	rest := line[indent:]
	if len(rest) < 3 {
		return 0, 0, false
	}
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(rest) && rest[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	trailing := rest[n:]
	wsOnly := strings.TrimSpace(trailing) == ""
	// Backtick fences can't have backticks in the info string.
	if ch == '`' && strings.ContainsRune(trailing, '`') {
		return 0, 0, false
	}
	return ch, n, wsOnly
}

// nonCSIEscRe matches non-CSI escape sequences: OSC, DCS, and bare ESC.
var nonCSIEscRe = regexp.MustCompile(
	// OSC: ESC ] ... (terminated by BEL or ST)
	`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?` +
		`|` +
		// DCS: ESC P ... ST
		`\x1bP[^\x1b]*(?:\x1b\\)?` +
		`|` +
		// Bare ESC followed by single char (e.g. ESC c for RIS)
		`\x1b[^[\]P]`,
)

// csiRe matches all well-formed CSI sequences per ECMA-48:
// ESC [ <parameter bytes 0x30-0x3F>* <intermediate bytes 0x20-0x2F>* <final byte 0x40-0x7E>
var csiRe = regexp.MustCompile(`\x1b\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]`)

// sgrRe matches SGR (Select Graphic Rendition) sequences specifically:
// ESC [ <digits and semicolons only> m
var sgrRe = regexp.MustCompile(`^\x1b\[[0-9;]*m$`)

// sanitizeEscapes strips non-SGR terminal escape sequences and dangerous C0
// control characters from a line, preventing untrusted content from injecting
// OSC/CSI/DCS control codes or spoofing output via \r/\b overwrites.
// SGR sequences (colors/styles), tabs, and newlines are preserved.
func sanitizeEscapes(line string) string {
	line = nonCSIEscRe.ReplaceAllString(line, "")
	line = csiRe.ReplaceAllStringFunc(line, func(seq string) string {
		if sgrRe.MatchString(seq) {
			return seq
		}
		return ""
	})
	// Strip C0 control characters (0x00-0x1F) except tab (0x09), newline
	// (0x0A), and ESC (0x1B, already handled above). Characters like \r
	// and \b can overwrite displayed content, enabling output spoofing.
	var b strings.Builder
	for _, r := range line {
		if r < 0x20 && r != '\t' && r != '\n' && r != 0x1b {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sanitizeLines applies sanitizeEscapes to every line in the slice.
func sanitizeLines(lines []string) []string {
	for i, line := range lines {
		lines[i] = sanitizeEscapes(line)
	}
	return lines
}

// trailingPadRe matches trailing whitespace and ANSI SGR sequences.
// Glamour pads code block lines with spaces (using background color) to fill
// the wrap width. Stripping this padding prevents overflow on narrow terminals.
var trailingPadRe = regexp.MustCompile(`(\s|\x1b\[[0-9;]*m)+$`)

// allSGRRe matches any ANSI SGR escape sequence.
var allSGRRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// stripTrailingPadding removes trailing whitespace and ANSI SGR codes from a
// glamour output line, then appends a reset to ensure clean color state.
// When noColor is true, all SGR sequences are stripped to prevent open
// attributes (bold, underline) from bleeding across lines.
func stripTrailingPadding(line string, noColor bool) string {
	line = trailingPadRe.ReplaceAllString(line, "")
	if noColor {
		return allSGRRe.ReplaceAllString(line, "")
	}
	return line + "\x1b[0m"
}

// Match whole tags so Markdown inside attributes stays literal.
type literalTagParser struct{ parser.InlineParser }

func (p literalTagParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	tag, ok := p.InlineParser.Parse(parent, block, pc).(*ast.RawHTML)
	if !ok {
		return nil
	}
	return literalTagText(parent, tag.Segments, block.Source())
}

// Keep Glamour from decoding entities and Markdown escapes across each split.
func literalTagText(parent ast.Node, segments *text.Segments, source []byte) ast.Node {
	var part text.Segment
	for i := range segments.Len() {
		part = segments.At(i)
		for j := part.Start; j < part.Stop; j++ {
			if source[j] == '&' || source[j] == '\\' {
				parent.AppendChild(parent, ast.NewTextSegment(part.WithStop(j+1)))
				part.Start = j + 1
			}
		}
		if i < segments.Len()-1 {
			parent.AppendChild(parent, ast.NewTextSegment(part))
		}
	}
	return ast.NewTextSegment(part)
}

type reviewAutoLinkParser struct{ parser.InlineParser }

var namespacePrefix = regexp.MustCompile(`^<[A-Za-z][A-Za-z0-9+.-]*(?:::[^/:<>\x00-\x20]*)+>`)

func (p reviewAutoLinkParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	line, _ := block.PeekLine()
	if namespacePrefix.Match(line) {
		return nil // C++ namespaces such as <std::string>.
	}
	return p.InlineParser.Parse(parent, block, pc)
}

// Leave a line that starts with a tag such as <p> to the paragraph parser, so
// its Markdown still renders. Only <pre>, <script>, <style>, and <textarea> hold raw text.
type rawTextBlockParser struct{ parser.BlockParser }

func (p rawTextBlockParser) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.Position()
	node, state := p.BlockParser.Open(parent, reader, pc)
	if block, ok := node.(*ast.HTMLBlock); ok && block.HTMLBlockType == ast.HTMLBlockType1 {
		return node, state
	}
	reader.SetPosition(line, segment)
	return nil, parser.NoChildren
}

type literalHTMLBlocks struct{}

func (literalHTMLBlocks) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	preserveHTMLBlocks(doc)
}

func preserveHTMLBlocks(parent ast.Node) {
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		block, ok := child.(*ast.HTMLBlock)
		if !ok {
			preserveHTMLBlocks(child)
			continue
		}
		code := ast.NewCodeBlock()
		code.SetLines(block.Lines())
		if block.HasClosure() {
			code.Lines().Append(block.ClosureLine)
		}
		parent.ReplaceChild(parent, block, code)
		child = code
	}
}

// renderMarkdownLines renders markdown text using glamour and splits into lines.
// wrapWidth controls glamour's word-wrap column (capped for readability).
// maxWidth controls line truncation (actual terminal width).
// colorProfile controls post-render color stripping.
// Falls back to wrapText if glamour rendering fails.
func renderMarkdownLines(text string, wrapWidth, maxWidth int, glamourStyle gansi.StyleConfig, tabWidth int, colorProfile termenv.Profile) []string {
	// Truncate long lines before glamour so they don't get word-wrapped.
	// Use maxWidth (terminal width) so content fills the available space.
	text = truncateLongLines(text, maxWidth, tabWidth)
	inlines := parser.DefaultInlineParsers()
	for i, p := range inlines {
		switch p.Value {
		case parser.NewRawHTMLParser():
			inlines[i].Value = literalTagParser{parser.NewRawHTMLParser()}
		case parser.NewAutoLinkParser():
			inlines[i].Value = reviewAutoLinkParser{parser.NewAutoLinkParser()}
		}
	}
	blocks := parser.DefaultBlockParsers()
	for i, p := range blocks {
		if p.Value == parser.NewHTMLBlockParser() {
			blocks[i].Value = rawTextBlockParser{parser.NewHTMLBlockParser()}
		}
	}
	p := parser.NewParser(
		parser.WithBlockParsers(blocks...),
		parser.WithASTTransformers(util.Prioritized(literalHTMLBlocks{}, 100)),
		parser.WithInlineParsers(inlines...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
		parser.WithAutoHeadingID(),
	)
	ansi := gansi.NewRenderer(gansi.Options{Styles: glamourStyle, WordWrap: wrapWidth, PreserveNewLines: true})
	md := goldmark.New(
		goldmark.WithParser(p),
		goldmark.WithExtensions(extension.GFM, extension.DefinitionList),
		goldmark.WithRenderer(renderer.NewRenderer(renderer.WithNodeRenderers(util.Prioritized(ansi, 100)))),
	)
	var out strings.Builder
	if err := md.Convert([]byte(text), &out); err != nil {
		return sanitizeLines(wrapText(text, wrapWidth))
	}
	noColor := colorProfile == termenv.Ascii
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	for i, line := range lines {
		line = stripTrailingPadding(line, noColor)
		line = sanitizeEscapes(line)
		// Truncate output lines that still exceed maxWidth (glamour can add
		// indentation for block quotes, lists, etc. beyond the wrap width).
		if xansi.StringWidth(line) > maxWidth {
			line = xansi.Truncate(line, maxWidth, "")
		}
		lines[i] = line
	}
	return lines
}

// getReviewLines returns glamour-rendered lines for a review, using the cache
// when the inputs (review ID, width, text) haven't changed.
// wrapWidth is the glamour word-wrap column; maxWidth is the truncation limit.
func (c *markdownCache) getReviewLines(text string, wrapWidth, maxWidth int, reviewID int64) []string {
	if c.reviewID == reviewID && c.reviewWidth == maxWidth && c.reviewText == text {
		return c.reviewLines
	}
	c.reviewLines = renderMarkdownLines(text, wrapWidth, maxWidth, c.glamourStyle, c.tabWidth, c.colorProfile)
	c.reviewStyled = false
	c.reviewID = reviewID
	c.reviewWidth = maxWidth
	c.reviewText = text
	return c.reviewLines
}

// getPromptLines returns glamour-rendered lines for a prompt, using the cache
// when the inputs (review ID, width, text) haven't changed.
// wrapWidth is the glamour word-wrap column; maxWidth is the truncation limit.
func (c *markdownCache) getPromptLines(text string, wrapWidth, maxWidth int, reviewID int64) []string {
	if c.promptID == reviewID && c.promptWidth == maxWidth && c.promptText == text {
		return c.promptLines
	}
	c.promptLines = renderMarkdownLines(text, wrapWidth, maxWidth, c.glamourStyle, c.tabWidth, c.colorProfile)
	c.promptID = reviewID
	c.promptWidth = maxWidth
	c.promptText = text
	return c.promptLines
}
