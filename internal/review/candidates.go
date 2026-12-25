package review

import (
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
)

// FilterFixCandidates returns the jobs whose findings fix can act on.
func FilterFixCandidates(jobs []storage.ReviewJob) []storage.ReviewJob {
	filtered := make([]storage.ReviewJob, 0, len(jobs))
	for _, job := range jobs {
		if !IsFixCandidate(job) {
			continue
		}
		filtered = append(filtered, job)
	}
	return filtered
}

// IsFixCandidate reports whether fix can act on the job's findings. CI reviews
// are left out except default-branch ones, whose commits the checkout can hold.
func IsFixCandidate(job storage.ReviewJob) bool {
	if (job.IsCIReview() && job.Source != storage.JobSourceCIBranch) || job.IsGoalReviewJob() {
		return false
	}
	verdict := ""
	if job.Verdict != nil {
		verdict = strings.TrimSpace(*job.Verdict)
	}
	if IsAnalyzeTaskJob(job) && verdict == "" {
		return true
	}
	if !strings.EqualFold(verdict, "F") {
		return false
	}
	return job.IsReviewJob() ||
		job.JobType == storage.JobTypeCompact ||
		job.IsSynthesisJob()
}

// IsAnalyzeTaskJob reports whether the job is a saved file analysis.
func IsAnalyzeTaskJob(job storage.ReviewJob) bool {
	if job.JobType != storage.JobTypeTask {
		return false
	}
	analysisType := analyze.GetType(strings.TrimSpace(job.GitRef))
	if analysisType == nil {
		return false
	}
	prefix := strings.TrimSpace(job.OutputPrefix)
	return strings.HasPrefix(prefix, fmt.Sprintf("## %s Analysis\n\n**Files:**\n", analysisType.Name))
}
