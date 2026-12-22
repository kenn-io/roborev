package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

const maxInsightsReviews = 100

func (s *Server) buildInsightsPrompt(
	ctx context.Context, repoRoot, branch string, since time.Time, sharedHistory bool,
) (string, int, error) {
	asOf := time.Now()
	var history *storage.CheckoutHistory
	if sharedHistory {
		var err error
		history, err = s.reportHistory(ctx, repoRoot)
		if err != nil {
			return "", 0, err
		}
	}
	reviews, err := s.fetchInsightsReviews(repoRoot, branch, since, asOf, history)
	if err != nil {
		return "", 0, err
	}
	if len(reviews) == 0 {
		return "", 0, nil
	}

	kataBudgetCtx, cancelKataBudget := context.WithTimeout(ctx, findingKataReadBudget)
	defer cancelKataBudget()
	kataProbe := &findingKataProbe{}

	measured, err := s.findingStatsWithBudget(ctx, kataBudgetCtx, kataProbe, storage.SummaryOptions{
		RepoPath: repoRoot, History: history, Branch: branch, Since: since, AsOf: asOf,
	}, "severity")
	if err != nil {
		return "", 0, fmt.Errorf("finding outcomes: %w", err)
	}
	prior, err := s.fetchPriorInsightsWithBudget(ctx, kataBudgetCtx, kataProbe, repoRoot, branch, since, asOf, history)
	if err != nil {
		return "", 0, err
	}

	cfg := s.configWatcher.Config()
	maxPromptSize := config.ResolveMaxPromptSize(repoRoot, cfg)
	guidelines := prompt.LoadGuidelinesWithConfig(ctx, repoRoot, cfg)

	scope := prompt.InsightsScope{Branch: branch, Since: since.UTC(), AsOf: asOf.UTC()}
	promptText := prompt.BuildInsightsPrompt(prompt.InsightsData{
		Scope:         &scope,
		Measured:      measured,
		Prior:         prior,
		Reviews:       reviews,
		Guidelines:    guidelines,
		RepoName:      filepath.Base(repoRoot),
		Since:         since,
		MaxPromptSize: maxPromptSize,
	})
	return promptText, len(reviews), nil
}

func (s *Server) fetchInsightsReviews(
	repoRoot, branch string, since, asOf time.Time, history *storage.CheckoutHistory,
) ([]prompt.InsightsReview, error) {
	// Normalize to forward slashes to match how GetOrCreateRepo stores paths.
	repoFilter := filepath.ToSlash(repoRoot)

	listOpts := []storage.ListJobsOption{
		storage.WithoutPrompt(),
		storage.WithExcludePanelRole(storage.PanelRoleMember),
		storage.WithFailedReviewsInWindow(since, asOf),
	}
	if history != nil {
		repoFilter = ""
		listOpts = append(listOpts, storage.WithRepoIDs(history.RepoIDs), storage.WithHistoryCheckout(history.CheckoutID))
	}
	if branch != "" {
		listOpts = append(listOpts, storage.WithBranch(branch))
	}

	jobs, err := s.db.ListJobs(string(storage.JobStatusDone), repoFilter, maxInsightsReviews, 0, listOpts...)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	attachPanelSummaries(s.db, jobs)

	reviews := make([]prompt.InsightsReview, 0, min(len(jobs), maxInsightsReviews))
	for _, job := range jobs {
		// SQLite's window comparison has millisecond precision.
		if job.FinishedAt == nil || job.FinishedAt.Before(since) || job.FinishedAt.After(asOf) {
			continue
		}
		review, err := s.db.GetReviewByJobID(job.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("get review for job %d: %w", job.ID, err)
		}

		// Re-check the joined job so a rerun between ListJobs and this read
		// cannot reuse stale eligibility.
		entry, ok := currentInsightsReview(review, since, asOf)
		if !ok {
			continue
		}
		if review.Job.IsSynthesisJob() && job.PanelSummary != nil {
			entry.PanelMembers = job.PanelSummary.MembersTotal
		}
		responses, err := s.db.GetCommentsForJob(job.ID)
		if err != nil {
			return nil, fmt.Errorf("get comments for job %d: %w", job.ID, err)
		}
		entry.Responses = storage.PromptTrustedResponses(responses)
		reviews = append(reviews, entry)
	}

	return reviews, nil
}

// fetchPriorInsightsWithBudget walks completed insights runs for repoRoot
// newest-first and selects the newest matching run (by anchored prompt scope
// header, or branch column for legacy runs) that produced a guideline
// suggestion. If no matching run produced a suggestion, it falls back to the
// latest matching run.
func (s *Server) fetchPriorInsightsWithBudget(
	ctx, kataBudgetCtx context.Context,
	kataProbe *findingKataProbe,
	repoRoot, branch string, since, asOf time.Time, history *storage.CheckoutHistory,
) (*prompt.InsightsPrior, error) {
	repoPath := filepath.ToSlash(repoRoot)
	jobs, err := s.db.ListJobs(
		string(storage.JobStatusDone), repoPath, 0, 0,
		storage.WithoutPrompt(), storage.WithJobType(storage.JobTypeInsights),
	)
	if err != nil {
		return nil, fmt.Errorf("list prior insights: %w", err)
	}

	candidates := make([]storage.ReviewJob, 0, len(jobs))
	for _, j := range jobs {
		if j.FinishedAt != nil && j.FinishedAt.Before(asOf) {
			candidates = append(candidates, j)
		}
	}
	slices.SortFunc(candidates, func(a, b storage.ReviewJob) int {
		if c := b.FinishedAt.Compare(*a.FinishedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})

	type priorMatch struct {
		job        storage.ReviewJob
		scope      *prompt.InsightsScope
		suggestion string
	}
	var fallback *priorMatch
	var chosen *priorMatch
	for _, j := range candidates {
		full, err := s.db.GetJobByIDContext(ctx, j.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get prior insights job: %w", err)
		}
		if full.Status != storage.JobStatusDone || full.FinishedAt == nil || !full.FinishedAt.Equal(*j.FinishedAt) {
			continue
		}
		var scope *prompt.InsightsScope
		if decoded, ok := prompt.DecodeInsightsScope(full.Prompt); ok {
			if decoded.Branch != branch {
				continue
			}
			scope = &decoded
		} else if j.Branch != branch {
			// Legacy insights runs without a scope header match only by branch column
			// (empty branch matches empty only; "(none)" is ambiguous with a literal branch).
			continue
		}

		suggestion := ""
		review, err := s.db.GetReviewByJobID(j.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("get prior insights review: %w", err)
		}
		if err == nil && review.Job != nil && review.Job.Status == storage.JobStatusDone &&
			review.Job.FinishedAt != nil && review.Job.FinishedAt.Equal(*j.FinishedAt) {
			suggestion = prompt.RecoverInsightsSuggestion(review.Output)
		}

		match := priorMatch{job: j, scope: scope, suggestion: suggestion}
		if suggestion != "" {
			chosen = &match
			break
		}
		if fallback == nil {
			fallback = &match
		}
	}
	if chosen == nil {
		chosen = fallback
	}
	if chosen == nil {
		return nil, nil
	}

	prior := &prompt.InsightsPrior{
		JobID:       chosen.job.ID,
		CompletedAt: *chosen.job.FinishedAt,
		Suggestion:  chosen.suggestion,
	}
	if chosen.scope != nil {
		baseline, err := s.findingStatsWithBudget(ctx, kataBudgetCtx, kataProbe, storage.SummaryOptions{
			RepoPath: repoRoot, History: history, Branch: chosen.scope.Branch, Since: chosen.scope.Since, AsOf: chosen.scope.AsOf,
		}, "severity")
		if err != nil {
			return nil, fmt.Errorf("prior insights baseline: %w", err)
		}
		prior.BaselineSince = chosen.scope.Since
		prior.Baseline = baseline
		if !chosen.scope.AsOf.Before(since) && chosen.scope.AsOf.Before(asOf) {
			postSince := chosen.scope.AsOf.Add(time.Nanosecond)
			after, err := s.findingStatsWithBudget(ctx, kataBudgetCtx, kataProbe, storage.SummaryOptions{
				RepoPath: repoRoot, History: history, Branch: chosen.scope.Branch, Since: postSince, AsOf: asOf,
			}, "severity")
			if err != nil {
				return nil, fmt.Errorf("prior insights post-window: %w", err)
			}
			prior.PostPriorSince = postSince
			prior.PostPrior = after
		}
	}
	return prior, nil
}

func currentInsightsReview(review *storage.Review, since, asOf time.Time) (prompt.InsightsReview, bool) {
	j := review.Job
	verdict := review.Verdict()
	if j == nil || j.Status != storage.JobStatusDone || j.FinishedAt == nil ||
		j.FinishedAt.Before(since) || j.FinishedAt.After(asOf) ||
		j.Error != "" || review.Output == "" || verdict != storage.VerdictFail {
		return prompt.InsightsReview{}, false
	}
	entry := prompt.InsightsReviewFromJob(*j, review.Output, nil, review.Closed)
	entry.Verdict = string(verdict)
	if review.UUID != nil {
		entry.ReviewUUID = review.UUID.String()
	}
	return entry, true
}
