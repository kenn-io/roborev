// Package reviewplan holds the review settings that a job carries from the time it is planned until
// a worker or the CI poller uses them.
package reviewplan

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/internal/config"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

type CiRepoConfigSource = config.RepoConfigSource

func LogExcerpt(excerpt string) string {
	preview := strings.ReplaceAll(excerpt, "\n", " ")
	preview = strings.ReplaceAll(preview, "\r", "")
	return textcut.PrefixRunes(preview, 200)
}

// LoadCIRepoConfigContext is loadCIRepoConfig for a review job, whose context
// remembers the default branch's configuration.
func LoadCIRepoConfigContext(ctx context.Context, repoPath string) (CiRepoConfigSource, error) {
	onDefault := config.LoadDefaultBranchConfig(ctx, repoPath)
	if err := ctx.Err(); err != nil && onDefault.Ref == "" {
		return CiRepoConfigSource{}, err // a canceled lookup does not mean there is no default branch
	}
	if onDefault.Err != nil || onDefault.Config != nil {
		return CiRepoConfigSource{Config: onDefault.Config, Raw: onDefault.Raw, Ref: onDefault.FilesRef()}, onDefault.Err
	}
	// No default branch (no origin, bare repo, etc.), or it has no
	// configuration: fall back to the filesystem.
	return config.LoadRepoConfigWithFallback(repoPath, "")
}

// ToReviewResults converts storage batch results to the
// review package's ReviewResult type.
func ToReviewResults(
	brs []storage.BatchReviewResult,
) []reviewpkg.ReviewResult {
	rrs := make([]reviewpkg.ReviewResult, len(brs))
	for i, br := range brs {
		rrs[i] = ToReviewResult(br)
	}
	return rrs
}

// ToReviewResult converts a single storage batch result.
func ToReviewResult(
	br storage.BatchReviewResult,
) reviewpkg.ReviewResult {
	var member struct {
		AllowFailure bool `json:"allow_failure"`
	}
	if br.PanelMemberConfigJSON != "" {
		_ = json.Unmarshal([]byte(br.PanelMemberConfigJSON), &member)
	}
	verdict := storage.VerdictUnknown
	if br.VerdictBool != nil {
		verdict = storage.VerdictFromPassed(*br.VerdictBool != 0)
	}
	result := reviewpkg.ReviewResult{
		Agent:            br.Agent,
		ReviewType:       br.ReviewType,
		Output:           br.Output,
		Verdict:          verdict,
		StructuredOutput: append(jsontext.Value(nil), br.StructuredOutput...),
		Status:           br.Status,
		Error:            br.Error,
		Skipped:          br.Status == string(storage.JobStatusSkipped),
		SkipReason:       br.SkipReason,
		AllowFailure:     member.AllowFailure,
	}
	result.MinSeverity = br.MinSeverity
	if len(br.StructuredOutput) != 0 {
		if structured, err := reviewpkg.DecodeStructuredReview(br.StructuredOutput); err == nil {
			result.Structured = &structured
		}
	}
	return result
}
