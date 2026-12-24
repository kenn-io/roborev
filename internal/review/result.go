// Package review provides daemon-free review orchestration: parallel
// batch execution, synthesis, and comment formatting.
package review

import (
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// ReviewResult holds the outcome of a single review in a batch.
// Decoupled from storage.BatchReviewResult for daemon-free use.
type ReviewResult struct {
	// RawOutput preserves the adapter response, including malformed or partial output.
	RawOutput  string
	Agent      string
	ReviewType string
	Output     string
	Status     string // ResultDone, ResultFailed, or ResultSkipped
	Error      string
	// UnreadFiles names the files in a part that was too large to read.
	UnreadFiles []string
	// Verdict is the canonical pass/fail result. The runner derives prose
	// verdicts once and takes custom-review verdicts from structured output.
	// The empty value is reserved for historical or manually assembled results.
	Verdict storage.Verdict
	// Structured retains schema output so later severity thresholds can be
	// applied without reparsing or asking a synthesis agent to infer findings
	// from rendered Markdown.
	Structured *StructuredReview
	// StructuredOutput is the unfiltered JSON returned by the agent. Queued
	// reviews persist it so a later panel threshold can use the same findings.
	StructuredOutput jsontext.Value
	// MinSeverity is the threshold already applied to Verdict (and, for
	// structured reviews, to the rendered Output). Findings are never dropped,
	// so a later consumer can re-derive the verdict under its own threshold.
	MinSeverity string

	// Skipped/SkipReason are populated for skipped (auto-design) rows so
	// synthesis can render them as a distinct short section instead of
	// crashing on missing Output.
	Skipped    bool
	SkipReason string

	// AllowFailure means this panel member is allowed to fail without making an
	// otherwise successful panel fail. It is set from the resolved member config
	// stored with the job, not from live config.
	AllowFailure bool
}

// Passed returns the canonical review verdict when one is available, falling
// back to Markdown parsing for prose reviews.
func (r ReviewResult) Passed() bool {
	if r.Verdict != storage.VerdictUnknown {
		return r.Verdict.Passed()
	}
	return storage.ParseVerdict(r.Output) == storage.VerdictPass
}

// ApplyMinSeverity re-derives the verdict under minSeverity, replacing the
// threshold the result was decided under. A panel or CI threshold therefore
// applies to the combined review exactly as configured, whether it is looser
// or stricter than the member's own. Findings are never dropped: structured
// reviews re-render every finding and pass when none reaches the threshold,
// and prose reviews re-parse their severity labels the same way. An empty
// minSeverity keeps the result's threshold. Failed and skipped results are
// returned unchanged.
func (r ReviewResult) ApplyMinSeverity(minSeverity string) ReviewResult {
	effective := strings.ToLower(strings.TrimSpace(minSeverity))
	if effective == "" {
		effective = r.MinSeverity
	}
	if r.Structured != nil {
		r.MinSeverity = effective
		r.Verdict = storage.VerdictUnknown
		if !r.Structured.UnableToReview() {
			r.Verdict = storage.VerdictFromPassed(r.Structured.Passed(effective))
		}
		r.Output = r.Structured.Markdown(effective)
		return r
	}
	if effective == r.MinSeverity || !IsSubstantiveOutput(r) {
		return r
	}
	r.MinSeverity = effective
	r.Verdict = storage.ParseVerdictAtSeverity(r.Output, effective)
	return r
}

// ResolveSynthesisMinSeverity selects the policy for a combined result. An
// explicit CI threshold wins. Otherwise use the least restrictive successful
// member threshold, so synthesis cannot hide findings actionable to a member.
// Failed and skipped members do not contribute a review policy.
func ResolveSynthesisMinSeverity(results []ReviewResult, explicit string) string {
	if explicit = strings.ToLower(strings.TrimSpace(explicit)); explicit != "" {
		return explicit
	}
	effective := ""
	found := false
	for _, result := range results {
		if !IsSubstantiveOutput(result) {
			continue
		}
		candidate := strings.ToLower(strings.TrimSpace(result.MinSeverity))
		if !found || max(config.SeverityRank(candidate), 1) < max(config.SeverityRank(effective), 1) {
			effective = candidate
			found = true
		}
	}
	return effective
}

// Result status values for ReviewResult.Status.
const (
	ResultDone    = "done"
	ResultFailed  = "failed"
	ResultSkipped = "skipped"
)

// HasSubstantiveOutput reports whether any completed review produced
// agent-authored output. Failed and skipped results never qualify, even when
// they carry diagnostic text, and neither does the placeholder returned by
// adapters when an agent completes without output.
func HasSubstantiveOutput(results []ReviewResult) bool {
	return slices.ContainsFunc(results, IsSubstantiveOutput)
}

// IsSubstantiveOutput reports whether one completed review produced
// agent-authored output.
func IsSubstantiveOutput(result ReviewResult) bool {
	if result.Status != ResultDone {
		return false
	}
	if result.Structured != nil {
		return !result.Structured.UnableToReview()
	}
	return storage.ClassifyOutput(result.Output) == storage.OutputReviewed
}

// CommentMarker identifies roborev comments on GitHub.
const CommentMarker = "<!-- roborev-pr-comment -->"

// MaxCommentLen is the maximum length for a GitHub PR comment.
// GitHub's hard limit is ~65536; we leave headroom.
const MaxCommentLen = 60000

// CommentTruncSuffix is appended to a forge comment body when it had to
// be cut to fit MaxCommentLen.
const CommentTruncSuffix = "\n\n...(truncated — comment exceeded size limit)"

// TruncateComment caps a forge comment body at MaxCommentLen, replacing
// the overflow with CommentTruncSuffix and keeping the cut UTF-8 safe.
func TruncateComment(body string) string {
	return TruncateCommentTo(body, nil, MaxCommentLen, CommentTruncSuffix)
}

// TruncateCommentTo fits a comment within limit bytes, dropping a folded
// section if the cut falls inside it. The suffix is included in the limit.
func TruncateCommentTo(body string, fold *CommentFold, limit int, suffix string) string {
	if len(body) <= limit {
		return body
	}
	budget := max(limit-len(suffix), 0)
	if fold != nil && budget > fold.Start {
		return truncateFold(body, fold, limit, suffix)
	}
	return TrimPartialRune(body[:budget]) + suffix
}

func truncateFold(body string, fold *CommentFold, limit int, suffix string) string {
	notice := "\n\nFold omitted."
	if fold.FullReviewReference != "" {
		notice += " Full review: `" + fold.FullReviewReference + "`"
	}
	if limit < len(notice)+len(suffix) {
		return TrimPartialRune(body[:min(fold.Start, max(limit-len(suffix), 0))]) + suffix
	}
	budget := max(limit-len(suffix)-len(notice), 0)
	return TrimPartialRune(body[:min(fold.Start, budget)]) + notice + suffix
}

// TrimPartialRune removes a trailing incomplete UTF-8 sequence that
// may result from slicing a string at an arbitrary byte offset. Only
// the last rune is inspected — pre-existing invalid bytes elsewhere
// in the string are left untouched.
func TrimPartialRune(s string) string {
	if len(s) == 0 {
		return s
	}
	r, size := utf8.DecodeLastRuneInString(s)
	if r == utf8.RuneError && size == 1 {
		// Walk back past continuation bytes of the broken
		// sequence (at most 3 bytes for a 4-byte rune).
		i := len(s) - 1
		for i > 0 && !utf8.RuneStart(s[i]) {
			i--
		}
		// i now points at a rune-start byte. If it decodes to a
		// valid rune, the trailing bytes are orphan continuation
		// bytes — trim only those, keeping the valid rune.
		if r2, sz := utf8.DecodeRuneInString(s[i:]); r2 != utf8.RuneError || sz > 1 {
			return s[:i+sz]
		}
		// The rune-start byte itself is part of the broken
		// sequence (e.g., a multi-byte lead with too few
		// continuation bytes). Trim from i.
		return s[:i]
	}
	return s
}

// QuotaErrorPrefix is prepended to error messages when a review
// fails due to agent quota exhaustion rather than a real error.
// Matches the prefix set by internal/daemon/workerpool/worker.go.
const QuotaErrorPrefix = "quota: "

// OutageErrorPrefix is prepended to error messages when a review failed due to
// a transient provider outage (429 / stream-disconnect / 5xx), so the batch
// layer can treat it as retryable rather than a genuine failure.
const OutageErrorPrefix = "outage: "

// OutageError prepends OutageErrorPrefix unless already present.
func OutageError(msg string) string {
	if strings.HasPrefix(msg, OutageErrorPrefix) {
		return msg
	}
	return OutageErrorPrefix + msg
}

// UnavailableErrorPrefix is prepended when an agent fails before producing
// valid protocol output and no existing quota, session, or transient category
// applies.
const UnavailableErrorPrefix = "unavailable: "

// UnavailableError prepends UnavailableErrorPrefix unless already present.
func UnavailableError(msg string) string {
	if strings.HasPrefix(msg, UnavailableErrorPrefix) {
		return msg
	}
	return UnavailableErrorPrefix + msg
}

// TooLargeErrorPrefix is the stored job error code for a review whose agent
// could not read its whole prompt. Retrying the same prompt with the same
// agent fails the same way, so such a review is never retried as-is.
const TooLargeErrorPrefix = "too-large: "

// PromptTooLargeMessage renders the stored job error for an agent that
// returned unable_to_review for a prompt delivered as a file because it was
// larger than the inline threshold. size is the prompt length in bytes.
func PromptTooLargeMessage(size int, err *UnableToReviewError) string {
	return fmt.Sprintf("%sthe %s review prompt was too large for agent %s to read in full: %s",
		TooLargeErrorPrefix, formatPromptSize(size), err.Agent, err.Summary)
}

func formatPromptSize(n int) string {
	const mb = 1 << 20
	if n >= mb {
		return fmt.Sprintf("%.1f MB", float64(n)/mb)
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}

// IsTooLargeFailure reports whether a review failed because its agent could
// not read the whole prompt.
func IsTooLargeFailure(r ReviewResult) bool {
	return r.Status == ResultFailed && strings.HasPrefix(r.Error, TooLargeErrorPrefix)
}

// NoVerdictErrorPrefix is the stored job error code for an agent that ran to
// completion without producing a review (empty output, or an unreadable
// diff). It sits beside QuotaErrorPrefix, OutageErrorPrefix, and the others
// so consumers can separate "never reviewed" from genuine agent failures.
const NoVerdictErrorPrefix = "no-verdict: "

// noVerdictOutputLimit caps the agent output preserved in the job error so a
// runaway response cannot bloat the row.
const noVerdictOutputLimit = 4000

// NoVerdictError reports that an agent ran to completion but its output is
// not a review. Kind says why and Output holds the agent's response so the
// reason can be inspected after the job fails.
type NoVerdictError struct {
	Kind   storage.OutputKind
	Output string
}

func (e *NoVerdictError) Error() string {
	return "review produced no recognizable verdict (" + e.Kind.String() + ")"
}

// NoVerdict is the one boundary check for fresh agent output. It returns a
// NoVerdictError when the output is not a review, and nil otherwise. Every
// path that runs an agent for a verdict (review, compact, synthesis) calls
// it so the job fails with the same code and the same preserved output.
func NoVerdict(output string) *NoVerdictError {
	kind := storage.ClassifyOutput(output)
	if kind == storage.OutputReviewed {
		return nil
	}
	return &NoVerdictError{Kind: kind, Output: output}
}

// NoVerdictMessage renders the stored job error for a NoVerdictError: the
// prefix, the reason, and the agent output that lacked a verdict.
func NoVerdictMessage(err *NoVerdictError) string {
	output := strings.TrimSpace(err.Output)
	if len(output) > noVerdictOutputLimit {
		output = output[:noVerdictOutputLimit] + "\n[truncated]"
	}
	if output == "" {
		return NoVerdictErrorPrefix + err.Error()
	}
	return NoVerdictErrorPrefix + err.Error() + "\n\n" + output
}

// IsNoVerdictFailure reports whether a review failed because its output had
// no recognizable verdict.
func IsNoVerdictFailure(r ReviewResult) bool {
	return r.Status == ResultFailed &&
		strings.HasPrefix(r.Error, NoVerdictErrorPrefix)
}

// TimeoutErrorPrefix is prepended to error messages when a batch job
// is canceled because the batch exceeded its timeout and results were
// posted with the available reviews.
const TimeoutErrorPrefix = "timeout: "

type UnreadCoverage struct {
	Warning, Files string
}

// UnreadNotice identifies parts that exceeded a reviewer's context.
func UnreadNotice(results []ReviewResult) UnreadCoverage {
	var files []string
	var notice UnreadCoverage
	for _, r := range results {
		if IsTooLargeFailure(r) {
			notice.Warning = "**Not fully reviewed:** part of this change was too large for a reviewer to read.\n\n"
			files = append(files, r.UnreadFiles...)
		}
	}
	if len(files) == 0 {
		return notice
	}
	slices.Sort(files)
	files = slices.Compact(files)
	for i, name := range files {
		files[i] = "`" + name + "`"
	}
	notice.Files = "\n**Files too large for a reviewer to read:** " + strings.Join(files, ", ") + "\n"
	return notice
}
