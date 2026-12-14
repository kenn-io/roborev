package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"uuid"

	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

const (
	findingKataReadBudget     = 2 * time.Second
	findingKataMaxConcurrency = 2
)

type findingKataReader func(context.Context, storage.FindingKataSource) (storage.FindingKataReview, error)

// findingKataProbe caches one schema discovery result across reporting periods
// within a single summary or insights invocation.
type findingKataProbe struct {
	probed bool
	reader findingKataReader
}

func (s *Server) findingStats(ctx context.Context, opts storage.SummaryOptions, group string) (*storage.FindingStats, error) {
	budgetCtx, cancel := context.WithTimeout(ctx, findingKataReadBudget)
	defer cancel()
	return s.findingStatsWithBudget(ctx, budgetCtx, &findingKataProbe{}, opts, group)
}

func (s *Server) findingStatsWithBudget(
	ctx, budgetCtx context.Context,
	probe *findingKataProbe,
	opts storage.SummaryOptions,
	group string,
) (*storage.FindingStats, error) {
	stats, err := s.db.GetFindingStats(ctx, opts, group)
	if err != nil {
		return nil, err
	}
	if err := s.enrichFindingStatsWithBudget(ctx, budgetCtx, probe, stats); err != nil {
		return nil, err
	}
	return stats, nil
}

func (s *Server) enrichFindingStats(ctx context.Context, stats *storage.FindingStats) error {
	budgetCtx, cancel := context.WithTimeout(ctx, findingKataReadBudget)
	defer cancel()
	return s.enrichFindingStatsWithBudget(ctx, budgetCtx, &findingKataProbe{}, stats)
}

func (s *Server) kataEnabled() bool {
	return s.configWatcher != nil && s.configWatcher.Config() != nil && s.configWatcher.Config().Integrations.Kata.Enabled
}

func (s *Server) enrichFindingStatsWithBudget(
	ctx, budgetCtx context.Context,
	probe *findingKataProbe,
	stats *storage.FindingStats,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if stats == nil || remoteScoped(ctx) || remoteBrowserPrincipal(ctx) {
		return nil
	}
	if s.findingKataReader == nil && !s.kataEnabled() {
		return nil
	}
	sources := stats.KataSources()
	if len(sources) == 0 {
		return nil
	}
	var localResults []storage.FindingKataReview
	var knownSources []storage.FindingKataSource
	var syncedSources []storage.FindingKataSource
	if s.findingKataReader != nil {
		knownSources = sources
	} else {
		for _, src := range sources {
			switch {
			case src.KataPolicy != "" || src.KataIssueUID != "":
				knownSources = append(knownSources, src)
			case src.Synced:
				syncedSources = append(syncedSources, src)
			default:
				localResults = append(localResults, storage.FindingKataReview{Source: src, Complete: true})
			}
		}
	}
	remoteSources := append(knownSources, syncedSources...)
	if len(remoteSources) == 0 {
		stats.ApplyKata(localResults)
		return nil
	}
	reader, err := s.resolveFindingKataReader(ctx, budgetCtx, probe)
	if err != nil {
		return err
	}
	if reader == nil {
		for _, src := range remoteSources {
			localResults = append(localResults, storage.FindingKataReview{Source: src, Unavailable: true})
		}
		stats.ApplyKata(localResults)
		return nil
	}
	remoteResults, err := readFindingKata(ctx, budgetCtx, remoteSources, reader)
	if err != nil {
		return err
	}
	stats.ApplyKata(append(localResults, remoteResults...))
	return nil
}

func (s *Server) resolveFindingKataReader(
	ctx, budgetCtx context.Context,
	probe *findingKataProbe,
) (findingKataReader, error) {
	if s.findingKataReader != nil {
		return s.findingKataReader, nil
	}
	if probe != nil && probe.probed {
		return probe.reader, nil
	}
	if probe != nil {
		probe.probed = true
	}
	apiClient, _, err := s.kataAPIClient("")
	if err != nil {
		return nil, nil
	}
	if budgetCtx.Err() != nil {
		return nil, ctx.Err()
	}
	if _, err := apiClient.EnsurePublicationSchema(budgetCtx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	reader := func(readCtx context.Context, source storage.FindingKataSource) (storage.FindingKataReview, error) {
		return s.readLiveFindingKata(readCtx, apiClient, source)
	}
	if probe != nil {
		probe.reader = reader
	}
	return reader, nil
}

func (s *Server) readLiveFindingKata(
	ctx context.Context,
	apiClient *kata.APIClient,
	source storage.FindingKataSource,
) (storage.FindingKataReview, error) {
	reviewID, err := uuid.Parse(source.ReviewUUID) //nolint:forbidigo // Storage finding review UUID string boundary.
	if err != nil {
		return storage.FindingKataReview{Source: source, Stale: true}, nil
	}
	lookup, err := s.findReviewIssue(ctx, apiClient, source.JobID, reviewID, false)
	if err != nil {
		if errors.Is(err, kata.ErrConflict) {
			return storage.FindingKataReview{Source: source, Stale: true}, nil
		}
		return storage.FindingKataReview{}, err
	}
	if lookup.deletedPin || lookup.shown == nil {
		return storage.FindingKataReview{Source: source, Complete: true}, nil
	}
	if raw, ok := lookup.shown.Issue.Metadata[kata.MetaReviewUUID].(string); ok && raw != "" && !strings.EqualFold(raw, source.ReviewUUID) {
		return storage.FindingKataReview{Source: source, Stale: true}, nil
	}
	comments := lookup.shown.Comments
	var authorRootEditedAfterCutoff *time.Time
	if !source.AsOf.IsZero() {
		comments = make([]gen.CommentOut, 0, len(lookup.shown.Comments))
		for _, c := range lookup.shown.Comments {
			if c.CreatedAt.After(source.AsOf) {
				continue
			}
			comments = append(comments, c)
			isTopLevel := c.ReplyToUID == nil || *c.ReplyToUID == ""
			sameAuthor := lookup.shown.Issue.Author == "" || c.Author == lookup.shown.Issue.Author
			if isTopLevel && sameAuthor && c.EditedAt != nil && c.EditedAt.After(source.AsOf) {
				if authorRootEditedAfterCutoff == nil || c.EditedAt.After(*authorRootEditedAfterCutoff) {
					t := *c.EditedAt
					authorRootEditedAfterCutoff = &t
				}
			}
		}
	}
	truncated := lookup.shown.CommentsTruncated != nil && *lookup.shown.CommentsTruncated
	analysis := kata.AnalyzeThread(reviewID, source.FindingCount, lookup.shown.Issue, comments, truncated)
	if analysis.Truncated {
		return storage.FindingKataReview{Source: source, Complete: false}, nil
	}
	if analysis.FindingCount != source.FindingCount {
		return storage.FindingKataReview{Source: source, Stale: true}, nil
	}

	findings := make([]storage.FindingKataFinding, 0, len(analysis.Roots))
	for _, root := range analysis.Roots {
		if root.State == "missing" {
			if authorRootEditedAfterCutoff != nil {
				findings = append(findings, storage.FindingKataFinding{
					Index:    root.Position,
					EditedAt: authorRootEditedAfterCutoff,
				})
			}
			continue
		}
		if root.State != "complete" {
			findings = append(findings, storage.FindingKataFinding{
				Index:    root.Position,
				EditedAt: authorRootEditedAfterCutoff,
			})
			continue
		}
		replies := make([]storage.FindingKataReply, 0, len(root.Replies))
		for _, rep := range root.Replies {
			decoded := kata.DecodeCommentBody(rep.Kind, rep.Body)
			replies = append(replies, storage.FindingKataReply{
				UID:           rep.UID,
				TargetUID:     rep.ReplyToUID,
				Author:        rep.Author,
				Teammate:      rep.Teammate,
				Kind:          rep.Kind,
				CreatedAt:     rep.CreatedAt,
				EditedAt:      rep.EditedAt,
				Reason:        decoded.Reason,
				ReasonState:   decoded.ReasonState,
				Evidence:      decoded.Evidence,
				EvidenceValid: decoded.EvidenceValid,
			})
		}
		var rootCreatedAt time.Time
		var rootEditedAt *time.Time
		if root.Comment != nil {
			rootCreatedAt = root.Comment.CreatedAt
			rootEditedAt = root.Comment.EditedAt
		}
		findings = append(findings, storage.FindingKataFinding{
			Index:        root.Position,
			RootUID:      root.UID,
			CreatedAt:    rootCreatedAt,
			EditedAt:     rootEditedAt,
			VersionValid: root.UID != "",
			Replies:      replies,
		})
	}
	return storage.FindingKataReview{Source: source, Complete: true, Findings: findings}, nil
}

// readFindingKata reads sources under the caller-provided shared budgetCtx with
// bounded concurrency. Workers honor cancellation and are joined before return.
func readFindingKata(ctx, budgetCtx context.Context, sources []storage.FindingKataSource, reader findingKataReader) ([]storage.FindingKataReview, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(sources))
	unique := make([]storage.FindingKataSource, 0, len(sources))
	for _, source := range sources {
		if !seen[source.ReviewUUID] {
			seen[source.ReviewUUID] = true
			unique = append(unique, source)
		}
	}
	results := make([]storage.FindingKataReview, len(unique))
	jobs := make(chan int, len(unique))
	for i, source := range unique {
		results[i] = storage.FindingKataReview{Source: source, Unavailable: true}
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(findingKataMaxConcurrency, len(unique)) {
		wg.Go(func() {
			for i := range jobs {
				if budgetCtx.Err() != nil {
					return
				}
				result, err := reader(budgetCtx, unique[i])
				if err == nil && budgetCtx.Err() == nil {
					if result.Source.ReviewUUID != unique[i].ReviewUUID {
						result.Source = unique[i]
						result.Stale = true
					}
					results[i] = result
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}
