package review

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// ErrAllFailed is returned by Synthesize when every review job
// in the batch failed (excluding all-quota-skipped batches).
var ErrAllFailed = errors.New(
	"all review jobs failed")

// getAvailableWithConfig is a variable for dependency injection in tests.
// It preserves SynthesizeOpts.Agent's empty-means-auto-select contract while
// keeping explicit synthesis agents on strict preferred-or-backup resolution.
// Resolution uses only the trusted RepoConfig passed in, never the working tree.
var getAvailableWithConfig = func(repoCfg *config.RepoConfig, preferred string, cfg *config.Config, backups ...string) (agent.Agent, error) {
	if preferred == "" {
		return agent.GetAvailableWithConfigFromConfig(repoCfg, preferred, cfg, backups...)
	}
	return agent.GetPreferredOrBackupWithConfigFromConfig(repoCfg, preferred, cfg, backups...)
}

// SynthesizeOpts controls synthesis behavior.
type SynthesizeOpts struct {
	// Agent name for synthesis (empty = first available).
	Agent       string
	BackupAgent string
	// Model override for the synthesis agent.
	Model string
	// Reasoning override (empty preserves the agent default).
	Reasoning string
	// MinSeverity is the lowest severity that fails the combined review.
	// Findings below it are hidden in the comment but retained in review data.
	MinSeverity string
	ShowAll     bool
	// RepoPath is the working directory for the synthesis agent.
	RepoPath string
	// GitRef is the reviewed git ref, passed to the synthesis agent.
	GitRef string
	// HeadSHA is used for comment formatting headers.
	HeadSHA string
	// GlobalConfig allows runtime agent resolution to honor ACP naming/command overrides.
	GlobalConfig *config.Config
	// RepoConfig is the trusted repository configuration (loaded from the
	// trusted base ref in CI). Synthesis never reads .roborev.toml from RepoPath.
	RepoConfig *config.RepoConfig
	// RepoConfigRef is the trusted git ref that RepoConfig came from.
	RepoConfigRef string
}

// SynthesisResult separates complete review output from GitHub presentation.
type SynthesisResult struct {
	Output        string
	GitHubComment string
}

// Synthesize combines reviews and renders both complete output and the
// filtered GitHub comment. Callers choose the appropriate publication channel.
//
// Single successful result: returns it directly (no LLM call).
// All failed: returns failure comment.
// Multiple results with successes: runs synthesis agent, falls
// back to raw format on error.
func Synthesize(
	ctx context.Context,
	results []ReviewResult,
	opts SynthesizeOpts,
) (SynthesisResult, error) {
	results = slices.Clone(results)
	for i := range results {
		results[i] = results[i].ApplyMinSeverity(opts.MinSeverity)
	}
	opts.MinSeverity = ResolveSynthesisMinSeverity(results, opts.MinSeverity)
	commentConfig := CommentConfig{MinSeverity: opts.MinSeverity, ShowAll: opts.ShowAll}

	successCount := countResults(results, IsSubstantiveOutput)

	// All failed
	if successCount == 0 {
		comment := FormatAllFailedComment(
			results, opts.HeadSHA)
		nonActionable := countResults(results, func(r ReviewResult) bool {
			return r.Skipped || r.Status == ResultSkipped || IsQuotaFailure(r) ||
				IsTransientFailure(r) || (r.Status == ResultDone && !IsSubstantiveOutput(r))
		})
		if len(results) > 0 && nonActionable == len(results) {
			return SynthesisResult{Output: comment, GitHubComment: comment}, nil
		}
		return SynthesisResult{Output: comment, GitHubComment: comment}, ErrAllFailed
	}

	// Single result — return directly. Its verdict already honors
	// opts.MinSeverity, so there is nothing for a synthesis agent to add.
	if len(results) == 1 && successCount == 1 {
		return SynthesisResult{
			Output:        formatSingleResult(results[0], opts.HeadSHA, nil),
			GitHubComment: formatSingleResult(results[0], opts.HeadSHA, &commentConfig),
		}, nil
	}

	// Multiple results — synthesize with LLM
	comment, err := runSynthesis(ctx, results, opts, commentConfig)
	if err != nil && opts.BackupAgent != "" {
		log.Printf("ci review: synthesis failed: %v (trying %s)", err, opts.BackupAgent)
		opts.Agent, opts.Model = opts.BackupAgent, ""
		comment, err = runSynthesis(ctx, results, opts, commentConfig)
	}
	if err != nil {
		log.Printf(
			"ci review: synthesis failed: %v "+
				"(falling back to raw format)", err)
		return SynthesisResult{
			Output:        formatRawBatchOutput(results, opts.HeadSHA, nil),
			GitHubComment: FormatRawBatchComment(commentConfig, results, opts.HeadSHA),
		}, nil
	}
	return comment, nil
}

func formatSingleResult(
	r ReviewResult,
	headSHA string,
	commentConfig *CommentConfig,
) string {
	passed := r.Passed()
	if r.Verdict == storage.VerdictUnknown &&
		(r.Output == "" || r.Output == "No issues found.") {
		passed = true
	}
	var header string
	if passed {
		header = fmt.Sprintf(
			"## roborev: Review Passed (`%s`)\n\n",
			gitrepo.ShortSHA(headSHA))
	} else {
		header = fmt.Sprintf(
			"## roborev: Review Complete (`%s`)\n\n",
			gitrepo.ShortSHA(headSHA))
	}

	output := r.Output
	if commentConfig != nil {
		body, foldAt := FormatCommentWithFold(PrepareComment(*commentConfig, r))
		output = TruncateCommentTo(body, foldAt, MaxCommentLen-len(CommentMarker)-1-len(header), CommentTruncSuffix)
	}
	return header + output
}

func runSynthesis(
	ctx context.Context,
	results []ReviewResult,
	opts SynthesizeOpts,
	commentConfig CommentConfig,
) (SynthesisResult, error) {
	synthAgent, err := getAvailableWithConfig(opts.RepoConfig, opts.Agent, opts.GlobalConfig)
	if err != nil {
		return SynthesisResult{}, fmt.Errorf("get synthesis agent: %w", err)
	}

	if opts.Model != "" {
		synthAgent = synthAgent.WithModel(opts.Model)
	}

	if opts.Reasoning != "" {
		reasoning, err := config.NormalizeReasoning(opts.Reasoning)
		if err != nil {
			return SynthesisResult{}, fmt.Errorf("synthesis reasoning: %w", err)
		}
		synthAgent = synthAgent.WithReasoning(agent.ParseReasoningLevel(reasoning))
	}

	// results is the unfiltered input set, so failed custom voters count.
	// This path runs the agents x review_types matrix, which has no panel to
	// supply synthesis instructions.
	synthPrompt := BuildSynthesisPrompt(
		results, NeedsNeutralSynthesis(results), "")

	synthCtx, cancel := context.WithTimeout(
		ctx, 5*time.Minute)
	defer cancel()

	doc, _, err := RunSynthesisAgent(synthCtx, synthAgent, results, synthPrompt, opts.MinSeverity, nil, SynthesisHooks{
		ConfigRepoPath:   opts.RepoPath,
		GlobalConfig:     opts.GlobalConfig,
		RepoConfig:       opts.RepoConfig,
		RepoConfigRef:    opts.RepoConfigRef,
		RepoConfigSet:    true,
		IgnoreRepoConfig: opts.RepoConfig == nil,
		Checkout: func() (SynthesisCheckout, error) {
			return SynthesisCheckout{RepoPath: opts.RepoPath, GitRef: opts.GitRef}, nil
		},
	})
	if err != nil {
		return SynthesisResult{}, fmt.Errorf("synthesis review: %w", err)
	}

	failed, _ := RequiredMemberFailures(results)
	commentConfig.RequiredReviewerFailed = failed > 0
	comment := PrepareComment(commentConfig, ReviewResult{Structured: &doc})
	body, foldAt := FormatCommentWithFold(comment)
	if foldAt != nil {
		wrapperLen := len(FormatSynthesizedComment("", results, opts.HeadSHA))
		body = TruncateCommentTo(body, foldAt, MaxCommentLen-len(CommentMarker)-1-wrapperLen, CommentTruncSuffix)
	}
	output := doc.Markdown(opts.MinSeverity)
	if failed > 0 && !doc.UnableToReview() && doc.Passed(opts.MinSeverity) {
		switch summary := strings.TrimSpace(doc.Summary); {
		case len(doc.Findings) > 0:
			output = failedReviewerVerdict + "\n\n" + output
		case summary == "" || summary == "No issues found.":
			output = failedReviewerVerdict + "\n"
		default:
			output = failedReviewerVerdict + "\n\n## Summary\n\n" + summary + "\n"
		}
	}
	return SynthesisResult{
		Output:        FormatSynthesizedComment(output, results, opts.HeadSHA),
		GitHubComment: FormatSynthesizedComment(body, results, opts.HeadSHA),
	}, nil
}
