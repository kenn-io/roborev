package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// Verdict is the canonical pass/fail result of a completed review. The empty
// value means no verdict is available, for example when a review produced no
// output.
type Verdict string

const (
	VerdictUnknown Verdict = ""
	VerdictPass    Verdict = "P"
	VerdictFail    Verdict = "F"
)

// VerdictFromPassed converts a structured pass/fail result into a Verdict.
func VerdictFromPassed(passed bool) Verdict {
	if passed {
		return VerdictPass
	}
	return VerdictFail
}

// Passed reports whether the verdict is an explicit pass.
func (v Verdict) Passed() bool {
	return v == VerdictPass
}

// verdictToBool converts a ParseVerdict result ("P"/"F") to an integer
// for storage in the verdict_bool column (1=pass, 0=fail).
func verdictToBool(verdict Verdict) int {
	if verdict == VerdictPass {
		return 1
	}
	return 0
}

// verdictFromBoolOrParse returns the verdict string from a stored verdict_bool
// value. If the value is NULL (legacy row), falls back to ParseVerdict(output).
func verdictFromBoolOrParse(vb sql.NullInt64, output string) Verdict {
	if vb.Valid {
		if vb.Int64 == 1 {
			return VerdictPass
		}
		return VerdictFail
	}
	return ParseVerdict(output)
}

func applyReviewVerdict(review *Review, verdictBool sql.NullInt64) {
	if verdictBool.Valid {
		v := int(verdictBool.Int64)
		review.VerdictBool = &v
	}
}

// Verdict returns the stored pass/fail result. Missing verdicts remain unknown;
// review text is never parsed to recover a verdict.
func (r Review) Verdict() Verdict {
	if r.VerdictBool != nil {
		if *r.VerdictBool == 1 {
			return VerdictPass
		}
		return VerdictFail
	}
	return VerdictUnknown
}

// applyJobVerdict derives the job's verdict from the stored verdict_bool,
// falling back to parsing the review output. hasReview reports whether a
// non-empty review output exists; callers that skip hydrating the output for
// rows with a stored verdict pass the existence flag from SQL instead.
func applyJobVerdict(job *ReviewJob, verdictBool sql.NullInt64, output string, hasReview bool) {
	if !hasReview || job.Error != "" || job.IsTaskJob() || job.IsFixJob() || (RequiresReviewDocument(job.JobType) && !verdictBool.Valid) {
		return
	}
	verdict := verdictFromBoolOrParse(verdictBool, output)
	if verdict == VerdictUnknown {
		return
	}
	value := string(verdict)
	job.Verdict = &value
}

// OutputKind classifies agent output before any verdict is parsed from it.
// Only OutputReviewed carries a verdict; the other kinds mean no review
// happened, whatever the text says afterwards.
type OutputKind int

const (
	// OutputReviewed is ordinary review text; parse it for a verdict.
	OutputReviewed OutputKind = iota
	// OutputEmpty means the agent produced nothing: blank output, or the fixed
	// placeholder every adapter returns when the process printed nothing.
	OutputEmpty
	// OutputUnreadableInput means the agent said it could not read its diff.
	OutputUnreadableInput
)

func (k OutputKind) String() string {
	switch k {
	case OutputEmpty:
		return "empty output"
	case OutputUnreadableInput:
		return "unreadable input"
	default:
		return "reviewed"
	}
}

// NoReviewOutputPlaceholder is the text agent adapters return when the agent
// process printed nothing at all.
const NoReviewOutputPlaceholder = "No review output generated"

// unreadableInputPhrases are deterministic signals that the agent never saw
// the diff it was asked to review. They win over any pass phrase that
// follows, such as a reflexive "No issues found."
var unreadableInputPhrases = []string{
	"unable to read the diff",
	"unable to access the diff",
	"cannot read the diff",
	"can't read the diff",
	"could not read the diff",
	"couldn't read the diff",
	"failed to read the diff",
	"no diff was provided",
	"ignored by configured ignore patterns",
}

// ClassifyOutput is the single place that decides whether agent output is a
// review at all. Every path that turns output into a verdict, whether fresh
// from an agent or already stored, asks this function.
func ClassifyOutput(output string) OutputKind {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" || trimmed == NoReviewOutputPlaceholder {
		return OutputEmpty
	}
	// A severity-labelled finding is a real review even if the agent also
	// says part of the input was unreadable.
	if HighestSeverityLabel(trimmed) != "" {
		return OutputReviewed
	}
	lower := strings.ReplaceAll(strings.ToLower(trimmed), "\u2019", "'")
	for _, phrase := range unreadableInputPhrases {
		if strings.Contains(lower, phrase) {
			return OutputUnreadableInput
		}
	}
	return OutputReviewed
}

// IsFreeFormJobType reports whether a job's output is free-form prose that
// never carries a verdict (task, insights, and fix jobs).
func IsFreeFormJobType(jobType string) bool {
	return jobType == JobTypeFix || jobType == JobTypeTask || jobType == JobTypeInsights
}

// VerdictBoolFromOutput returns the verdict_bool column value for review
// output: 1 or 0 for a parsed verdict, nil (SQL NULL) when the output carries
// no verdict.
func VerdictBoolFromOutput(output string) any {
	verdict := ParseVerdict(output)
	if verdict == VerdictUnknown {
		return nil
	}
	return verdictToBool(verdict)
}

// ParseVerdict extracts P (pass) or F (fail) from review output. Changes to its
// result require a migration to refresh the stored job sort keys. Output that
// ClassifyOutput does not consider a review returns VerdictUnknown so the
// caller can treat the job as never reviewed instead of clean or failed.
// It intentionally uses a small set of deterministic signals:
// clear severity/findings markers mean fail, and clear pass phrases mean pass.
// Anything else defaults to fail so prose findings without labels are kept.
// We do not try to interpret narrative caveats after "No issues found." because
// that quickly turns into a brittle natural-language parser. If agent output is
// too chatty or mixes process narration with findings, that should be fixed in
// the review prompt rather than by adding more verdict heuristics here.
func ParseVerdict(output string) Verdict {
	return ParseVerdictAtSeverity(output, "")
}

// ParseVerdictAtSeverity is ParseVerdict with a minimum severity. Labeled
// findings at or above minSeverity fail the review. When every labeled
// finding is below the threshold the review passes: the findings stay in the
// output as information, they just do not count against it. Output without
// severity labels falls back to the agent's own pass/fail statement. Empty,
// "low", and unknown thresholds count every labeled finding.
func ParseVerdictAtSeverity(output, minSeverity string) Verdict {
	if ClassifyOutput(output) != OutputReviewed {
		return VerdictUnknown
	}

	// Severity labels indicate actual findings. They appear as
	// "- Medium —", "* Low:", "Critical -", etc.
	if highest := HighestSeverityLabel(output); highest != "" {
		threshold := max(config.SeverityRank(minSeverity), config.SeverityRank("low"))
		if config.SeverityRank(highest) >= threshold {
			return VerdictFail
		}
		return VerdictPass
	}

	// Marker signals pass ONLY when it stands alone. A loose
	// substring check would let prose findings without severity
	// labels (e.g. "the auth module leaks tokens") flip to pass
	// just because the agent echoed the marker in narration.
	if config.IsMarkerOnlyOutput(output) {
		return VerdictPass
	}

	for line := range strings.SplitSeq(output, "\n") {
		normalized := normalizeVerdictLine(line)
		// Historical reviews sometimes include a stale "Verdict: Fail" header
		// before a later "No issues found." summary. Preserve the existing rule
		// that a later clear pass phrase wins over contradictory narration.
		if isExplicitVerdictValue(normalized, "pass") {
			return VerdictPass
		}
		if isNoFindingVerdictLine(normalized) {
			return VerdictPass
		}
		if hasPassPrefix(normalized) {
			return VerdictPass
		}
	}
	return VerdictFail
}

func normalizeVerdictLine(line string) string {
	normalized := strings.TrimSpace(strings.ToLower(line))
	// Normalize curly apostrophes to straight apostrophes (LLMs sometimes use these)
	normalized = strings.ReplaceAll(normalized, "\u2018", "'") // left single quote
	normalized = strings.ReplaceAll(normalized, "\u2019", "'") // right single quote
	normalized = strings.TrimSpace(config.StripTimestampPrefix(normalized))
	normalized = stripMarkdown(normalized)
	normalized = stripListMarker(normalized)
	return stripFieldLabel(normalized)
}

func hasPassPrefix(line string) bool {
	passPrefixes := []string{
		"code review passed:",
		"no issues",
		"no findings",
		"i didn't find any issues",
		"i did not find any issues",
		"i found no issues",
	}
	for _, prefix := range passPrefixes {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func isNoFindingVerdictLine(line string) bool {
	line = strings.TrimRight(line, ".!?")
	line = strings.Join(strings.Fields(line), " ")
	switch line {
	case "all previous findings have been addressed",
		"all findings have been resolved",
		"no verified findings remain",
		"no findings remain",
		"no remaining findings",
		"0 findings",
		"0 findings remain",
		"0 verified findings",
		"0 verified findings remain",
		"zero findings",
		"zero findings remain",
		"zero verified findings",
		"zero verified findings remain":
		return true
	default:
		return false
	}
}

func isExplicitVerdictValue(line, value string) bool {
	return line == value
}

// stampedHeading matches an ATX heading marker once a timestamp is removed.
var stampedHeading = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]|$)`)

// StampedHeadingLevel returns the ATX heading level of a line that begins
// with a timestamp, or zero. Markdown parsers read "[stamp] ### Title" as a
// paragraph, so callers recover the section boundary from the stripped text.
func StampedHeadingLevel(line string) int {
	stripped := config.StripTimestampPrefix(line)
	if stripped == line {
		return 0
	}
	if m := stampedHeading.FindStringSubmatch(stripped); m != nil {
		return len(m[1])
	}
	return 0
}

// stripMarkdown removes common markdown formatting from a line
func stripMarkdown(s string) string {
	// Strip leading markdown headers (##, ###, etc.)
	for strings.HasPrefix(s, "#") {
		s = strings.TrimPrefix(s, "#")
	}
	s = strings.TrimSpace(s)

	// Strip bold/italic markers (**, __, *, _)
	// Handle ** and __ first (bold), then * and _ (italic)
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	// Don't strip single * or _ as they might be intentional (e.g., bullet points handled separately)

	return strings.TrimSpace(s)
}

// stripListMarker removes leading bullet/number markers from a line
func stripListMarker(s string) string {
	// Handle: "- ", "* ", "1. ", "99) ", "100. ", etc.
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return s
	}
	// Check for bullet markers
	if s[0] == '-' || s[0] == '*' {
		return strings.TrimSpace(s[1:])
	}
	// Check for numbered lists - scan all leading digits
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			continue
		}
		if i > 0 && (s[i] == '.' || s[i] == ')' || s[i] == ':') {
			return strings.TrimSpace(s[i+1:])
		}
		break
	}
	return s
}

// stripFieldLabel removes a known leading field label from structured review output.
// Handles "Review Findings: No issues found." and similar patterns.
func stripFieldLabel(s string) string {
	labels := []string{
		"review findings",
		"findings",
		"review result",
		"result",
		"verdict",
		"review",
	}
	for _, label := range labels {
		if strings.HasPrefix(s, label) {
			rest := s[len(label):]
			if len(rest) > 0 && rest[0] == ':' {
				return strings.TrimSpace(rest[1:])
			}
		}
	}
	return s
}

// HighestSeverityLabel returns the highest severity label found in prose
// review output, or "" when the output has no severity-labeled findings.
// Matches patterns like "- Medium —", "* Low:", "Critical — issue", etc.
// Checks lines that start with bullets/numbers OR directly with severity words.
// Requires separators to be followed by space to avoid "High-level overview".
// Skips lines that appear to be part of a severity legend/rubric.
func HighestSeverityLabel(output string) string {
	lines := strings.Split(output, "\n")
	highest := ""
	for _, label := range ProseSeverityLabels(lines) {
		if !label.Legend && config.SeverityRank(label.Severity) > config.SeverityRank(highest) {
			highest = label.Severity
		}
	}
	return highest
}

// ProseLabel identifies a severity and whether its line belongs to a rubric.
type ProseLabel struct {
	Severity string
	Legend   bool
}

// ProseSeverityLabels reads rubric context once, in document order. Rubrics
// contain contiguous label entries and indented descriptions. A new paragraph,
// heading, or review section ends the rubric, regardless of its length or title.
// Blank space between a rubric header and its first entry is allowed.
func ProseSeverityLabels(lines []string) []ProseLabel {
	labels := make([]ProseLabel, len(lines))
	legend, entries := false, false
	for i, line := range lines {
		line = config.StripTimestampPrefix(line)
		trimmed := strings.TrimSpace(line)
		severity := proseSeverityLabel(line)
		switch {
		case severity == "" && isLegendHeader(line):
			legend, entries = true, false
		case trimmed == "":
			if entries {
				legend = false
			}
		case strings.HasPrefix(trimmed, "#"), ProseSection(line) != "":
			legend = false
		case severity != "":
			entries = true
		case line == strings.TrimLeft(line, " \t"):
			legend = false
		}
		labels[i] = ProseLabel{Severity: severity, Legend: legend}
	}
	return labels
}

func proseSeverityLabel(line string) string {
	trimmed := strings.TrimSpace(strings.ToLower(line))
	if len(trimmed) == 0 {
		return ""
	}
	severities := []string{"critical", "high", "medium", "low"}
	first := trimmed[0]
	hasBullet := first == '-' || first == '*' || (first >= '0' && first <= '9') ||
		strings.HasPrefix(trimmed, "•")
	checkText := trimmed
	if hasBullet {
		checkText = strings.TrimSpace(strings.TrimLeft(trimmed, "-*•0123456789.) "))
	}
	checkText = stripMarkdown(checkText)

	// Structured prose headings contain only a numbered severity label.
	if first == '#' {
		heading := stripListMarker(checkText)
		if slices.Contains(severities, heading) {
			return heading
		}
	}
	for _, sev := range severities {
		if !strings.HasPrefix(checkText, sev) {
			continue
		}
		rest := strings.TrimSpace(checkText[len(sev):])
		if len(rest) == 0 {
			continue
		}
		// A hyphen requires a following space to exclude "High-level".
		if strings.HasPrefix(rest, "—") || strings.HasPrefix(rest, "–") ||
			rest[0] == ':' || rest[0] == '|' || strings.HasPrefix(rest, "- ") {
			return sev
		}
	}
	if strings.HasPrefix(checkText, "severity") {
		rest := strings.TrimSpace(checkText[len("severity"):])
		hasSep := len(rest) > 0 && (rest[0] == ':' || rest[0] == '|' ||
			strings.HasPrefix(rest, "—") || strings.HasPrefix(rest, "–") || strings.HasPrefix(rest, "- "))
		if hasSep {
			rest = strings.TrimSpace(strings.TrimLeft(rest, ":-–—| "))
			for _, sev := range severities {
				if strings.HasPrefix(rest, sev) {
					return sev
				}
			}
		}
	}
	return ""
}

// ProseSection identifies explicit review section boundaries. The return
// value is "summary", "findings", "separator", or empty for ordinary prose.
// Verdict parsing and comment preparation use the same boundaries.
func ProseSection(line string) string {
	line = strings.TrimSpace(config.StripTimestampPrefix(strings.ToLower(strings.TrimSpace(line))))
	if line == "---" || line == "***" || line == "___" {
		return "separator"
	}
	line = stripListMarker(stripMarkdown(line))
	if line == "summary" || strings.HasPrefix(line, "summary:") {
		return "summary"
	}
	switch line {
	case "findings", "findings:", "review findings", "review findings:":
		return "findings"
	default:
		return ""
	}
}

// isLegendHeader recognizes the rubric introduction, not its entries.
func isLegendHeader(line string) bool {
	line = stripMarkdown(stripListMarker(strings.ToLower(strings.TrimSpace(line))))
	if !strings.HasSuffix(line, ":") && !strings.HasSuffix(line, "：") {
		return false
	}
	for _, indicator := range []string{"severity", "level", "legend", "priority", "rubric", "rating", "scale"} {
		if strings.Contains(line, indicator) {
			return true
		}
	}
	return false
}

// BackfillVerdictBool fills missing verdicts from JSON documents and clears
// obsolete verdicts on empty or free-form results. All-failed panel syntheses
// retain their explicit blocking outcome even though no review was produced.
// Returns the number of rows updated.
func (db *DB) BackfillVerdictBool() (int, error) {
	// Clear obsolete verdicts in the same bounded work units as the JSON
	// backfill. Each update commits before the next batch begins.
	clearedCount := int64(0)
	for _, query := range []string{
		`UPDATE reviews SET verdict_bool = NULL WHERE id IN (
 SELECT id FROM reviews WHERE verdict_bool IS NOT NULL AND output = '' AND structured_output IS NULL ORDER BY id LIMIT ?)`,
		`UPDATE reviews SET verdict_bool = NULL WHERE id IN (
 SELECT r.id FROM reviews r JOIN review_jobs j ON j.id = r.job_id
 WHERE r.verdict_bool IS NOT NULL AND j.job_type IN ('task', 'insights') ORDER BY r.id LIMIT ?)`,
	} {
		for {
			result, err := db.Exec(query, LegacyReviewBatchSize)
			if err != nil {
				return int(clearedCount), err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return int(clearedCount), err
			}
			clearedCount += count
			if count == 0 {
				break
			}
		}
	}

	var after int64
	total := int(clearedCount)
	for {
		next, scanned, updated, err := db.backfillVerdictBatch(after)
		if err != nil {
			return total, err
		}
		total += updated
		if scanned == 0 {
			return total, nil
		}
		after = next
	}
}

func (db *DB) backfillVerdictBatch(after int64) (int64, int, int, error) {
	scanned := 0
	rows, err := db.Query(`
		SELECT rv.id, rv.structured_output, COALESCE(j.min_severity, '')
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE rv.structured_output IS NOT NULL AND ((rv.verdict_bool IS NULL AND json_extract(rv.structured_output, '$.verdict') IS NOT 'unable_to_review') OR (rv.verdict_bool IS NOT NULL AND j.job_type != 'synthesis' AND json_extract(rv.structured_output, '$.verdict') = 'unable_to_review'))
		  AND j.job_type NOT IN (?, ?)
 AND rv.id > ? ORDER BY rv.id LIMIT ?
	`, JobTypeTask, JobTypeInsights, after, LegacyReviewBatchSize)
	if err != nil {
		return after, scanned, 0, err
	}
	defer rows.Close()

	type pending struct {
		id      int64
		verdict any
	}
	var updates []pending
	for rows.Next() {
		var id int64
		var output, threshold string
		if err := rows.Scan(&id, &output, &threshold); err != nil {
			return after, scanned, 0, err
		}
		after = id
		scanned++
		doc, err := structuredreview.Decode(jsontext.Value(output))
		if err != nil {
			return after, scanned, 0, err
		}
		if doc.Legacy != nil {
			continue
		}
		if doc.UnableToReview() {
			updates = append(updates, pending{id: id})
			continue
		}
		verdict := VerdictFromPassed(doc.Passed(threshold))
		updates = append(updates, pending{
			id:      id,
			verdict: verdictToBool(verdict),
		})
	}
	if err := rows.Err(); err != nil {
		return after, scanned, 0, err
	}

	if err := rows.Close(); err != nil {
		return after, scanned, 0, err
	}
	if len(updates) == 0 {
		return after, scanned, 0, nil
	}

	tx, err := db.Begin()
	if err != nil {
		return after, scanned, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`UPDATE reviews SET verdict_bool = ? WHERE id = ?`)
	if err != nil {
		return after, scanned, 0, err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.Exec(u.verdict, u.id); err != nil {
			return after, scanned, 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return after, scanned, 0, err
	}
	return after, scanned, len(updates), nil
}
