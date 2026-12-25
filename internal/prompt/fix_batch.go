package prompt

import (
	"fmt"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// FixBatchEntry holds a fetched job and its review for batch processing.
type FixBatchEntry struct {
	JobID          int64
	Job            *storage.ReviewJob
	Review         *storage.Review
	Comments       []storage.Response
	KataDiscussion string
}

const (
	batchPromptHeader               = "# Batch Fix Request\n\nThe following reviews found issues that need to be fixed.\nAddress all findings across all reviews in a single pass.\n\n"
	batchPromptHeaderWithGuidelines = "# Batch Fix Request\n\nThe following reviews found issues that need to be evaluated and addressed.\n" + autofix.GuidelinesEvaluationInstruction + "\n\n"
	batchPromptFooter               = "## Instructions\n\nPlease apply fixes for all the findings above.\nFocus on the highest priority items first.\nAfter making changes, verify the code compiles/passes linting,\nrun relevant tests, and create a git commit summarizing all changes.\n"
	batchPromptFooterWithGuidelines = "## Instructions\n\nApply fixes for findings that warrant a change and record intentionally skipped findings.\nFor each job ID, state whether it was fixed or skipped and explain why.\nFocus on the highest priority items first.\nAfter making changes, verify the code compiles/passes linting,\nrun relevant tests, and create a git commit summarizing all changes.\n"
)

func buildBatchPromptHeader(fixGuidelines string) string {
	header := batchPromptHeaderWithGuidelines
	if strings.TrimSpace(fixGuidelines) == "" {
		header = batchPromptHeader
	}
	return header + autofix.RestorationHistoryGuidance + "\n\n"
}

func batchPromptOverhead(metadata config.FixCommitMetadata, fixGuidelines string) int {
	return len(buildBatchPromptHeader(fixGuidelines)) + len(buildBatchPromptFooter(metadata, fixGuidelines))
}

func buildBatchPromptFooter(metadata config.FixCommitMetadata, fixGuidelines string) string {
	footer := batchPromptFooter
	if strings.TrimSpace(fixGuidelines) != "" {
		footer = batchPromptFooterWithGuidelines
	}
	return autofix.AppendGuidelines(footer+config.NoChangesInstruction+autofix.FormatCommitMetadataInstructions(metadata), fixGuidelines)
}

// batchEntrySize returns the size of a single entry in the batch prompt.
// The index parameter is the 1-based position in the batch.
func batchEntrySize(index int, e FixBatchEntry) int {
	toolAttempts, userComments, plans := SplitResponses(e.Comments)
	size := len(fmt.Sprintf("## Review %d (Job %d — %s)\n\n%s\n\n", index, e.JobID, gitrepo.ShortSHA(e.Job.GitRef), e.Review.Output))
	size += len(autofix.FormatReviewedRef(ReviewedRefForFix(e.Job)))
	size += len(FormatPlans(plans))
	size += len(FormatToolAttempts(toolAttempts))
	size += len(FormatUserComments(userComments))
	return size
}

// FixBatchOptions configures how SplitFixBatches groups entries.
// Both caps are upper bounds; MaxCount = 0 means "no count cap".
type FixBatchOptions struct {
	MaxSize       int    // total prompt bytes per batch, including overhead
	MaxCount      int    // entries per batch (0 = unbounded)
	MinSeverity   string // forwarded to overhead calculation
	Metadata      config.FixCommitMetadata
	FixGuidelines string
}

// SplitFixBatches groups entries into batches respecting opts.
// Greedy packing: a batch terminates when adding the next entry would
// exceed MaxSize, OR when MaxCount > 0 and the batch already has
// MaxCount entries. A single oversized entry still gets its own batch.
func SplitFixBatches(
	entries []FixBatchEntry, opts FixBatchOptions,
) [][]FixBatchEntry {
	severityInstruction := config.SeverityInstruction(opts.MinSeverity)
	overhead := batchPromptOverhead(opts.Metadata, opts.FixGuidelines) + len(severityInstruction)
	if strings.TrimSpace(opts.FixGuidelines) != "" && severityInstruction != "" {
		overhead++
	}
	var batches [][]FixBatchEntry
	var current []FixBatchEntry
	currentSize := 0

	for _, e := range entries {
		entrySize := batchEntrySize(len(current)+1, e)

		countFull := opts.MaxCount > 0 && len(current) >= opts.MaxCount
		sizeFull := len(current) > 0 && currentSize+entrySize > opts.MaxSize
		if countFull || sizeFull {
			batches = append(batches, current)
			current = nil
			currentSize = 0
			entrySize = batchEntrySize(1, e)
		}

		current = append(current, e)
		if currentSize == 0 {
			currentSize = overhead
		}
		currentSize += entrySize
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches
}

func BuildBatchFixPrompt(
	entries []FixBatchEntry,
	minSeverity string,
	metadata config.FixCommitMetadata,
	fixGuidelines string,
) string {
	var sb strings.Builder
	sb.WriteString(buildBatchPromptHeader(fixGuidelines))
	if inst := config.SeverityInstruction(minSeverity); inst != "" {
		sb.WriteString(inst)
		sb.WriteString("\n")
	}

	for i, e := range entries {
		toolAttempts, userComments, plans := SplitResponses(e.Comments)
		fmt.Fprintf(&sb, "## Review %d (Job %d — %s)\n\n", i+1, e.JobID, gitrepo.ShortSHA(e.Job.GitRef))
		sb.WriteString(autofix.FormatReviewedRef(ReviewedRefForFix(e.Job)))
		sb.WriteString(e.Review.Output)
		sb.WriteString("\n\n")
		sb.WriteString(FormatPlans(plans))
		sb.WriteString(FormatToolAttempts(toolAttempts))
		sb.WriteString(FormatUserComments(userComments))
		sb.WriteString(FormatKataDiscussionSection(e.KataDiscussion))
	}

	sb.WriteString(buildBatchPromptFooter(metadata, fixGuidelines))
	return sb.String()
}

func ReviewedRefForFix(job *storage.ReviewJob) string {
	if job == nil || !job.IsReviewJob() || job.IsDirtyJob() {
		return ""
	}
	return strings.TrimSpace(job.GitRef)
}
