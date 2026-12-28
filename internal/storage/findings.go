package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// FindingCounts records every finding in a review, including findings below
// the review's minimum severity threshold.
type FindingCounts struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

// ReviewFindingCounts counts severities in stored structured review output.
// Missing, invalid, or unable-to-review output has no counts.
func ReviewFindingCounts(structuredOutput *string) *FindingCounts {
	if structuredOutput == nil || *structuredOutput == "" {
		return nil
	}
	document, err := structuredreview.Decode(jsontext.Value(*structuredOutput))
	if err != nil || document.Legacy != nil || document.UnableToReview() {
		return nil
	}
	counts := &FindingCounts{}
	for _, finding := range document.Findings {
		switch strings.ToLower(finding.Severity) {
		case "critical":
			counts.Critical++
		case "high":
			counts.High++
		case "medium":
			counts.Medium++
		case "low":
			counts.Low++
		}
	}
	return counts
}

// HasFindingCountsOutput reports whether a job can have review finding data.
func (j ReviewJob) HasFindingCountsOutput() bool {
	if !j.HasViewableOutput() || j.Error != "" {
		return false
	}
	return j.IsReadableReview()
}

func applyJobFindingCounts(job *ReviewJob, structuredOutput sql.NullString) {
	if !job.HasFindingCountsOutput() {
		return
	}
	var structured *string
	if structuredOutput.Valid && structuredOutput.String != "" {
		structured = &structuredOutput.String
	}
	job.FindingCounts = ReviewFindingCounts(structured)
}

// FindingCountsFromStructured derives severity counts from the stored
// structured review document when the job projection did not carry them.
func FindingCountsFromStructured(structured StructuredOutput) *FindingCounts {
	if len(structured) == 0 {
		return nil
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return nil
	}
	text := string(raw)
	return ReviewFindingCounts(&text)
}

// IncompletePanelOutput removes the clean footer and older stored clean summaries.
func IncompletePanelOutput(output string) string {
	return strings.Replace(trimCleanFooter(output), "## Summary\n\nNo issues found.\n\n**Reviewers:**", "## Summary\n\n**Reviewers:**", 1)
}

// trimCleanFooter removes the footer below a summary. A summary that is only
// that sentence has no footer, and removing it would leave an empty section.
func trimCleanFooter(output string) string {
	if strings.HasSuffix(output, "## Summary\n\nNo issues found.\n") {
		return output
	}
	return strings.TrimSuffix(output, "\nNo issues found.\n")
}

// IncompletePanel reports a failed synthesis with no findings to fix.
func (j ReviewJob) IncompletePanel() bool {
	return j.IsSynthesisJob() && j.Verdict != nil && *j.Verdict == "F" && j.FindingCounts != nil && *j.FindingCounts == (FindingCounts{})
}

// IncompletePanel uses the full review because its embedded job may lack counts.
func (r Review) IncompletePanel() bool {
	if r.Job == nil || !r.Job.IsSynthesisJob() || r.Verdict() != VerdictFail {
		return false
	}
	counts := FindingCountsFromStructured(r.StructuredOutput)
	return counts != nil && *counts == (FindingCounts{})
}
