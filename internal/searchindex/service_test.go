package searchindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/vector"

	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/storage"
)

func TestServiceSearchModesAndCoverage(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "group", "literal needle", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	store := newServiceStore(doc)
	runtime := &serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}}
	service := NewService(store, index, nil, runtime)

	for _, mode := range []SearchMode{ModeHybrid, ModeSemantic} {
		_, err := service.Search(ctx, SearchParams{Query: "needle", Mode: mode, Limit: 10})
		var modeErr *ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(t, 400, modeErr.Status)
		assert.Equal(t, ReasonEmbeddingsUnconfigured, modeErr.Reason)
	}

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeAuto, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, ModeLexical, result.Mode)
	assert.False(t, result.Degraded)
	assert.Empty(t, result.DegradedReason)
	assert.False(t, result.Partial)
	assert.Equal(t, SearchCoverage{
		MirrorComplete: true, EmbeddingsConfigured: false, VectorState: VectorDisabled,
	}, result.Coverage)
	require.Len(t, result.Hits, 1)
	assert.Equal(t, []string{MatchLexical}, result.Hits[0].MatchedIn)
	assert.NotZero(t, result.Hits[0].Score)

	lexical, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, ModeLexical, lexical.Mode)
	assert.False(t, lexical.Degraded)
}

func TestServiceReportsUnavailableVectorLegAndAutoDegrades(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "group", "literal needle", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	embedder := &serviceEmbedder{space: testSpace("test", 2), query: vector.Vector{1, 0}}
	runtime := &serviceRuntime{health: HealthSnapshot{
		MirrorComplete: true, EmbeddingsConfigured: true, VectorState: "building", EmbeddingBacklog: 4,
	}}
	service := NewService(newServiceStore(doc), index, embedder, runtime)

	for _, mode := range []SearchMode{ModeHybrid, ModeSemantic} {
		_, err := service.Search(ctx, SearchParams{Query: "needle", Mode: mode, Limit: 10})
		var modeErr *ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(t, 503, modeErr.Status)
		assert.Equal(t, ReasonSemanticUnavailable, modeErr.Reason)
	}
	auto, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeAuto, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, ModeLexical, auto.Mode)
	assert.True(t, auto.Degraded)
	assert.Equal(t, ReasonSemanticUnavailable, auto.DegradedReason)
	assert.Equal(t, VectorBuilding, auto.Coverage.VectorState)
	assert.Equal(t, int64(4), auto.Coverage.EmbeddingBacklog)
}

func TestServiceCoverageMarksAnIncompleteMirrorPartial(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "group", "needle", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	backlog := int64(7)
	service := NewService(newServiceStore(doc), index, nil, &serviceRuntime{health: HealthSnapshot{
		MirrorComplete: false, MirrorBacklog: &backlog, VectorState: "unconfigured",
	}})

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical, Limit: 10})
	require.NoError(t, err)
	assert.True(t, result.Partial)
	assert.False(t, result.Coverage.MirrorComplete)
	require.NotNil(t, result.Coverage.MirrorBacklog)
	assert.Equal(t, backlog, *result.Coverage.MirrorBacklog)
}

func TestServiceSemanticUsesCosineFloorAndVersionedChunkExcerpt(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	longOutput := strings.Repeat("x", 2100) + " semantic-target \x1b[31mcolored\x1b[0m \x01end"
	matching := queryTestDocument(1, "match", longOutput, queryDocOptions{})
	belowFloor := queryTestDocument(2, "below", "unrelated", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{matching, belowFloor}, nil)
	require.NoError(t, err)
	model := testSpace("test", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		matching.DocKey: {
			{ChunkIndex: 0, Vector: vector.Vector{0, 1}},
			{ChunkIndex: 1, Vector: vector.Vector{1, 0}},
		},
		belowFloor.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0.29, 0.957026}}},
	})
	runtime := activeServiceRuntime(model)
	service := NewService(newServiceStore(matching, belowFloor), index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, runtime)

	result, err := service.Search(ctx, SearchParams{Query: "paraphrase", Mode: ModeSemantic, Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	hit := result.Hits[0]
	assert.Equal(t, matching.DocKey, hit.ReviewUUID)
	assert.Equal(t, []string{MatchSemantic}, hit.MatchedIn)
	assert.InDelta(t, 1, hit.Score, 0.0001)
	assert.Contains(t, hit.Excerpt, "semantic-target")
	assert.NotContains(t, hit.Excerpt, "\x1b")
	assert.NotContains(t, hit.Excerpt, "\x01")
	assert.LessOrEqual(t, utf8.RuneCountInString(hit.Excerpt), excerptRuneLimit)
}

func TestServiceLexicalExcerptIsPlainSanitizedAndRuneBounded(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	output := `if a < b && name != "x" needle` + " \x1b[31mcolored\x1b[0m \x02 " + strings.Repeat("tail ", 300)
	doc := queryTestDocument(1, "group", output, queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	service := NewService(newServiceStore(doc), index, nil,
		&serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}})

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical, Limit: 1})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	excerpt := result.Hits[0].Excerpt
	assert.Contains(t, excerpt, `if a < b && name != "x" needle`)
	assert.NotContains(t, excerpt, "\x1b")
	assert.NotContains(t, excerpt, "\x02")
	assert.LessOrEqual(t, utf8.RuneCountInString(excerpt), excerptRuneLimit)
}

func TestServiceLexicalExcerptKeepsTheReviewsSpelling(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "long",
		strings.Repeat("filler ", 200)+"Müller and café超时 end "+strings.Repeat("after ", 100), queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	model := testSpace("spelling", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		doc.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0, 1}}},
	})
	service := NewService(newServiceStore(doc), index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))

	for _, mode := range []SearchMode{ModeLexical, ModeHybrid} {
		for query, want := range map[string]string{"muller": "Müller", "cafe超时": "café超时"} {
			result, err := service.Search(ctx, SearchParams{Query: query, Mode: mode, Limit: 1})
			require.NoError(t, err)
			require.Len(t, result.Hits, 1, "%s %s", mode, query)
			excerpt := result.Hits[0].Excerpt
			assert.Contains(t, excerpt, want, "%s %s", mode, query)
			assert.Contains(t, excerpt, "… ", "%s %s", mode, query)
		}
	}
}

// Unspaced scripts are cut in SQL, which can end inside a two-part emoji.
func TestServiceUnspacedExcerptKeepsFlagsWhole(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "group", "検索x"+strings.Repeat("🇺🇸", excerptRuneLimit), queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	service := NewService(newServiceStore(doc), index, nil,
		&serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}})

	result, err := service.Search(ctx, SearchParams{Query: "検索", Mode: ModeLexical, Limit: 1})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	assert.True(t, strings.HasSuffix(result.Hits[0].Excerpt, "🇺🇸"), "excerpt: %q", result.Hits[0].Excerpt)
}

// Folding and control removal can shrink the SQL cut below the rune limit.
func TestServiceUnspacedExcerptKeepsFlagsWholeWhenTextShrinks(t *testing.T) {
	for name, padding := range map[string]string{
		"folded": "x" + strings.Repeat("ß", 100), "carriage returns": strings.Repeat("a\r\n", 51),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			index := openGenerationTestIndex(t)
			doc := queryTestDocument(1, "group", "検索x"+padding+strings.Repeat("🇺🇸", excerptRuneLimit),
				queryDocOptions{})
			_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
			require.NoError(t, err)
			service := NewService(newServiceStore(doc), index, nil,
				&serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}})

			result, err := service.Search(ctx, SearchParams{Query: "検索", Mode: ModeLexical, Limit: 1})
			require.NoError(t, err)
			require.Len(t, result.Hits, 1)
			excerpt := result.Hits[0].Excerpt
			assert.True(t, strings.HasSuffix(excerpt, "🇺🇸"), "excerpt: %q", excerpt)
		})
	}
}

// The index splits words at marks, so a snippet can end inside a character.
func TestServiceWordExcerptKeepsLettersAndTheirMarksWhole(t *testing.T) {
	for name, word := range map[string]string{"hindi": "क्ष", "thai": "น้ำ"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			index := openGenerationTestIndex(t)
			doc := queryTestDocument(1, "group", "needle "+strings.Repeat(word+" ", 100), queryDocOptions{})
			_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
			require.NoError(t, err)
			service := NewService(newServiceStore(doc), index, nil,
				&serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}})

			result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical, Limit: 1})
			require.NoError(t, err)
			require.Len(t, result.Hits, 1)
			excerpt, cut := strings.CutSuffix(result.Hits[0].Excerpt, " … ")
			assert.True(t, cut, "excerpt: %q", excerpt)
			assert.True(t, strings.HasSuffix(strings.TrimSpace(excerpt), word), "excerpt: %q", excerpt)
		})
	}
}

func TestSanitizePlainExcerptTruncatesByRune(t *testing.T) {
	want := strings.Repeat("界", excerptRuneLimit)
	assert.Equal(t, want, sanitizePlainExcerpt("\x1b[31m"+want+"tail"))
}

func TestServiceHybridGroupsPanelMembersBeforeFusionAndFiltersMembers(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	panel := "00000000-0000-4000-8000-000000009999"
	lexicalMember := queryTestDocument(1, panel, "retry-safe lexical winner", queryDocOptions{verdict: "pass"})
	semanticMember := queryTestDocument(2, panel, "wording independent match", queryDocOptions{verdict: "pass"})
	synthesis := queryTestDocument(3, panel, "retry-safe synthesis", queryDocOptions{verdict: "fail", closed: true})
	synthesis.Source.PanelRole = storage.PanelRoleSynthesis
	synthesis = searchdoc.Render(synthesis.Source)
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{lexicalMember, semanticMember, synthesis}, nil)
	require.NoError(t, err)
	model := testSpace("test", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		lexicalMember.DocKey:  {{ChunkIndex: 0, Vector: vector.Vector{0, 1}}},
		semanticMember.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
		synthesis.DocKey:      {{ChunkIndex: 0, Vector: vector.Vector{0, 1}}},
	})
	service := NewService(newServiceStore(lexicalMember, semanticMember, synthesis), index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))

	result, err := service.Search(ctx, SearchParams{
		Query: "retry-safe", Mode: ModeHybrid, Limit: 10, Verdict: "pass", State: StateOpen,
	})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	hit := result.Hits[0]
	assert.Equal(t, lexicalMember.Source.JobID, hit.JobID)
	assert.Equal(t, lexicalMember.Source.ReviewID, hit.ReviewID)
	assert.Equal(t, "pass", hit.Verdict)
	assert.False(t, hit.Closed)
	assert.Equal(t, []string{MatchLexical, MatchSemantic}, hit.MatchedIn)
	assert.InDelta(t, 2.0/61.0, hit.Score, 1e-12)
}

func TestServicePageDropsReviewsThatNoLongerMatchCanonically(t *testing.T) {
	ctx := t.Context()
	cutoff := time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)
	base := queryTestDocument(1, "group", "needle", queryDocOptions{
		repoID: 7, branch: "main", verdict: "pass", finished: cutoff.Add(time.Hour),
	})
	tests := map[string]func(*serviceStore){
		"missing canonical row": func(store *serviceStore) { delete(store.docs, base.DocKey) },
		"repository changed": func(store *serviceStore) {
			source := store.docs[base.DocKey]
			source.RepoID = 8
			store.docs[base.DocKey] = source
		},
		"branch changed": func(store *serviceStore) {
			source := store.docs[base.DocKey]
			source.Branch = "other"
			store.docs[base.DocKey] = source
		},
		"review closed": func(store *serviceStore) {
			source := store.docs[base.DocKey]
			source.Closed = true
			store.docs[base.DocKey] = source
		},
		"finished before since": func(store *serviceStore) {
			source := store.docs[base.DocKey]
			source.FinishedAt = cutoff.Add(-time.Hour)
			store.docs[base.DocKey] = source
		},
		"verdict changed": func(store *serviceStore) {
			source := store.docs[base.DocKey]
			source.Verdict = "fail"
			store.docs[base.DocKey] = source
		},
		"missing repository": func(store *serviceStore) {
			delete(store.repos, base.Source.RepoID)
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			index := openGenerationTestIndex(t)
			_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{base}, nil)
			require.NoError(t, err)
			store := newServiceStore(base)
			mutate(store)
			runtime := &serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}}
			service := NewService(store, index, nil, runtime)
			result, err := service.Search(ctx, SearchParams{
				Query: "needle", Mode: ModeLexical, Limit: 10, RepoIDs: []int64{7}, Branch: "main",
				Since: &cutoff, Verdict: "pass", State: StateOpen,
			})
			require.NoError(t, err)
			assert.Empty(t, result.Hits)
			assert.Equal(t, map[int64]struct{}{base.Source.JobID: {}}, runtime.wokenJobs)
			if name == "missing repository" {
				assert.Equal(t, 1, runtime.changeWakes)
			} else {
				assert.Zero(t, runtime.changeWakes)
			}
		})
	}
}

func TestServiceKeepsPanelAlternateWhenTopCandidateWasDeleted(t *testing.T) {
	ctx := t.Context()
	panel := "00000000-0000-4000-8000-000000009999"
	older := queryTestDocument(1, panel, "older panel member", queryDocOptions{})
	newer := queryTestDocument(2, panel, "newer panel member", queryDocOptions{})

	t.Run("lexical", func(t *testing.T) {
		index := openGenerationTestIndex(t)
		_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{older, newer}, nil)
		require.NoError(t, err)
		store := newServiceStore(older, newer)
		delete(store.docs, newer.DocKey)
		service := NewService(store, index, nil,
			&serviceRuntime{health: HealthSnapshot{MirrorComplete: true, VectorState: "unconfigured"}})

		result, err := service.Search(ctx, SearchParams{Query: "main", Mode: ModeLexical, Limit: 1})
		require.NoError(t, err)
		require.Len(t, result.Hits, 1)
		assert.Equal(t, older.Source.ReviewID, result.Hits[0].ReviewID)
	})

	t.Run("semantic", func(t *testing.T) {
		index := openGenerationTestIndex(t)
		_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{older, newer}, nil)
		require.NoError(t, err)
		model := testSpace("panel-alternate", 2)
		seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
			older.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0.8, 0.6}}},
			newer.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
		})
		store := newServiceStore(older, newer)
		delete(store.docs, newer.DocKey)
		service := NewService(store, index,
			&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))

		result, err := service.Search(ctx, SearchParams{
			Query: "matching meaning", Mode: ModeSemantic, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, result.Hits, 1)
		assert.Equal(t, older.Source.ReviewID, result.Hits[0].ReviewID)
	})
}

func TestServiceSemanticCandidateCeiling(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	const deepLimit = 5
	const count = deepLimit + 1
	docs := make([]searchdoc.Document, 0, count)
	for i := range count {
		docs = append(docs, queryTestDocument(int64(i+1), "one-panel", "candidate", queryDocOptions{}))
	}
	_, err := index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)
	model := testSpace("ceiling", 2)
	vectors := make(map[string][]vector.ChunkVector, len(docs))
	for _, doc := range docs {
		vectors[doc.DocKey] = []vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}
	}
	seedActiveGeneration(t, index, model, vectors)
	service := NewService(newServiceStore(docs...), index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))
	service.semanticDeepLimit = deepLimit

	t.Run("explicit mode errors", func(t *testing.T) {
		_, err := service.Search(t.Context(), SearchParams{Query: "unseen paraphrase", Mode: ModeSemantic, Limit: 2})
		var modeErr *ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(t, 503, modeErr.Status)
		assert.Equal(t, ReasonSemanticCeiling, modeErr.Reason)
	})

	t.Run("auto mode is bounded", func(t *testing.T) {
		assert := assert.New(t)
		auto, err := service.Search(t.Context(), SearchParams{Query: "unseen paraphrase", Mode: ModeAuto, Limit: 2})
		require.NoError(t, err)
		require.Len(t, auto.Hits, 1)
		assert.Equal(ModeHybrid, auto.Mode)
		assert.True(auto.Bounded)
		assert.Equal(ReasonSemanticCeiling, auto.BoundedReason)
		assert.True(auto.Degraded)
		assert.Equal(ReasonSemanticCeiling, auto.DegradedReason)
		assert.True(auto.Partial)
	})

	t.Run("full page is partial but not bounded", func(t *testing.T) {
		assert := assert.New(t)
		result, err := service.Search(t.Context(), SearchParams{
			Query: "unseen paraphrase", Mode: ModeAuto, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, result.Hits, 1)
		assert.False(result.Bounded)
		assert.Empty(result.BoundedReason)
		assert.True(result.Partial)
	})
}

func TestServiceSemanticRefillsAfterCanonicalDeletions(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	target := candidateTarget(1)
	stale := make([]searchdoc.Document, 0, target)
	all := make([]searchdoc.Document, 0, target+1)
	for i := range target {
		doc := queryTestDocument(int64(i+1), fmt.Sprintf("stale-%d", i), "stale candidate", queryDocOptions{})
		stale = append(stale, doc)
		all = append(all, doc)
	}
	fresh := queryTestDocument(int64(target+1), "fresh", "lower ranked fresh candidate", queryDocOptions{})
	all = append(all, fresh)
	_, err := index.RefreshMirrorPage(ctx, all, nil)
	require.NoError(t, err)
	model := testSpace("canonical-refill", 2)
	vectors := make(map[string][]vector.ChunkVector, len(all))
	for _, doc := range stale {
		vectors[doc.DocKey] = []vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}
	}
	vectors[fresh.DocKey] = []vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{0.8, 0.6}}}
	seedActiveGeneration(t, index, model, vectors)
	store := newServiceStore(all...)
	for _, doc := range stale {
		delete(store.docs, doc.DocKey)
	}
	runtime := activeServiceRuntime(model)
	service := NewService(store, index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, runtime)

	result, err := service.Search(ctx, SearchParams{
		Query: "semantic refill", Mode: ModeSemantic, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	assert.Equal(t, fresh.Source.ReviewID, result.Hits[0].ReviewID)
	wantJobs := make(map[int64]struct{}, len(stale))
	for _, doc := range stale {
		wantJobs[doc.Source.JobID] = struct{}{}
	}
	assert.Equal(t, wantJobs, runtime.wokenJobs, "deleted reviews still in the sidecar wake their reconciler jobs")
	assert.Zero(t, runtime.changeWakes)
}

func TestSemanticCeilingRequiresShortPageAndAboveFloorProbe(t *testing.T) {
	const aboveFloor = float32(semanticCosineFloor)
	const belowFloor = float32(semanticCosineFloor - 0.001)
	assert.False(t, semanticPageBounded(2, 2, semanticCeilingReached(aboveFloor, true)), "a full page is not bounded")
	assert.False(t, semanticPageBounded(1, 2, semanticCeilingReached(aboveFloor, false)), "an absent probe proves exhaustion")
	assert.False(t, semanticPageBounded(1, 2, semanticCeilingReached(belowFloor, true)), "a below-floor probe proves exhaustion")
	assert.True(t, semanticPageBounded(1, 2, semanticCeilingReached(aboveFloor, true)))
}

func TestServiceQueryEmbeddingHasIndependentThreeSecondTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		index := openGenerationTestIndex(t)
		doc := queryTestDocument(1, "group", "literal needle", queryDocOptions{})
		_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
		require.NoError(t, err)
		model := testSpace("timeout", 2)
		seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
			doc.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
		})
		embedder := &serviceEmbedder{space: model, embed: func(ctx context.Context) ([]float32, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		service := NewService(newServiceStore(doc), index, embedder, activeServiceRuntime(model))

		result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeAuto, Limit: 10})
		require.NoError(t, err)
		assert.Equal(t, ModeLexical, result.Mode)
		assert.True(t, result.Degraded)
		assert.Equal(t, ReasonSemanticUnavailable, result.DegradedReason)
	})
}

type serviceStore struct {
	mu      sync.Mutex
	docs    map[string]storage.SearchReviewSource
	repos   map[int64]*storage.Repo
	lookups int
}

func newServiceStore(docs ...searchdoc.Document) *serviceStore {
	store := &serviceStore{docs: make(map[string]storage.SearchReviewSource), repos: make(map[int64]*storage.Repo)}
	for _, doc := range docs {
		store.docs[doc.DocKey] = doc.Source
		store.repos[doc.Source.RepoID] = &storage.Repo{
			ID: doc.Source.RepoID, Name: doc.Source.RepoName,
			RootPath: fmt.Sprintf("/repos/%d", doc.Source.RepoID),
		}
	}
	return store
}

func (s *serviceStore) GetSearchReviews(_ context.Context, keys []string) (map[string]storage.SearchReviewSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	found := make(map[string]storage.SearchReviewSource, len(keys))
	for _, key := range keys {
		if doc, ok := s.docs[key]; ok {
			found[key] = doc
		}
	}
	return found, nil
}

func (s *serviceStore) GetRepoByID(id int64) (*storage.Repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, ok := s.repos[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	copy := *repo
	return &copy, nil
}

type serviceRuntime struct {
	mu          sync.Mutex
	health      HealthSnapshot
	wokenJobs   map[int64]struct{}
	changeWakes int
}

func (r *serviceRuntime) Health() HealthSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneHealth(r.health)
}

func (r *serviceRuntime) WakeJob(jobID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wokenJobs == nil {
		r.wokenJobs = map[int64]struct{}{}
	}
	r.wokenJobs[jobID] = struct{}{}
}

func (r *serviceRuntime) WakeChanges() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changeWakes++
}

type serviceEmbedder struct {
	space embedmodel.Descriptor
	query vector.Vector
	embed func(context.Context) ([]float32, error)
}

func (e *serviceEmbedder) EncodeFunc(role embedconfig.Role) vector.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		if role != embedconfig.RoleQuery {
			return nil, errors.New("service must request query embeddings")
		}
		return e.embedQuery(ctx, texts)
	}
}

func (e *serviceEmbedder) embedQuery(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) != 1 {
		return nil, fmt.Errorf("got %d query texts", len(texts))
	}
	if e.embed != nil {
		query, err := e.embed(ctx)
		if err != nil {
			return nil, err
		}
		return [][]float32{query}, nil
	}
	return [][]float32{e.query}, nil
}

func (e *serviceEmbedder) Space() embedmodel.Descriptor { return e.space }
func (e *serviceEmbedder) Batch() embedconfig.Batch     { return embedconfig.Batch{Items: 64} }

func activeServiceRuntime(model embedmodel.Descriptor) *serviceRuntime {
	generation, _ := model.Generation()
	return &serviceRuntime{health: HealthSnapshot{
		MirrorComplete: true, EmbeddingsConfigured: true, VectorState: "ready",
		Generation: generation.Fingerprint(), ActiveGeneration: generation.Fingerprint(),
	}}
}

func seedActiveGeneration(
	t *testing.T, index *Index, model embedmodel.Descriptor, vectors map[string][]vector.ChunkVector,
) {
	t.Helper()
	ctx := t.Context()
	key, err := index.ResolveGeneration(ctx, model)
	require.NoError(t, err)
	pending, err := index.PendingGeneration(ctx, key, len(vectors)+1)
	require.NoError(t, err)
	require.Len(t, pending, len(vectors))
	for _, item := range pending {
		chunkVectors, ok := vectors[item.Doc]
		require.True(t, ok, "missing vectors for %s", item.Doc)
		require.NoError(t, index.SaveGenerationVectors(ctx, key, item, chunkVectors))
	}
	require.NoError(t, index.ActivateGeneration(ctx, key))
}

// A semantic score belongs to the content it was computed from. Once the
// mirror moves to new content, the old vectors must not score it.
func TestSemanticLegIgnoresVectorsForReplacedContent(t *testing.T) {
	for _, reembed := range []bool{false, true} {
		t.Run(fmt.Sprintf("reembed=%t", reembed), func(t *testing.T) {
			ctx := t.Context()
			index := openGenerationTestIndex(t)
			original := queryTestDocument(1, "group", "original matching content", queryDocOptions{})
			_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{original}, nil)
			require.NoError(t, err)
			model := testSpace("test", 2)
			seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
				original.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
			})
			serving, ok, err := index.ServingGeneration(ctx, model)
			require.NoError(t, err)
			require.True(t, ok)
			before, err := flatten(index.SearchSemantic(ctx, serving.Key, vector.Vector{1, 0}, 50, SearchFilters{}))
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.InDelta(t, 1, before[0].Score, 0.0001)

			updated := queryTestDocument(1, "group", "replacement unrelated content", queryDocOptions{})
			require.NotEqual(t, original.ContentHash, updated.ContentHash)
			_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{updated}, nil)
			require.NoError(t, err)
			if reembed {
				pending, err := index.PendingGeneration(ctx, serving.Key, 1)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				require.NoError(t, index.SaveGenerationVectors(ctx, serving.Key, pending[0],
					[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{0, 1}}}))
			}

			after, err := flatten(index.SearchSemantic(ctx, serving.Key, vector.Vector{1, 0}, 50, SearchFilters{}))
			require.NoError(t, err)
			assert.Empty(t, after, "replacement content must not inherit the original vector's score")
		})
	}
}

func TestServiceHybridBreaksEqualFusedScoresByRecencyAndLoadsThePageOnce(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	older := queryTestDocument(1, "older-group", "lexical needle only", queryDocOptions{
		finished: time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC),
	})
	newer := queryTestDocument(2, "newer-group", "unrelated wording", queryDocOptions{
		finished: time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC),
	})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{older, newer}, nil)
	require.NoError(t, err)
	model := testSpace("ties", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		older.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0, 1}}},
		newer.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
	})
	store := newServiceStore(older, newer)
	service := NewService(store, index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeHybrid, Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Hits, 2)
	assert.Equal(t, newer.Source.ReviewID, result.Hits[0].ReviewID, "equal scores rank the newer review first")
	assert.Equal(t, []string{MatchSemantic}, result.Hits[0].MatchedIn)
	assert.Equal(t, older.Source.ReviewID, result.Hits[1].ReviewID)
	assert.Equal(t, []string{MatchLexical}, result.Hits[1].MatchedIn)
	assert.InDelta(t, result.Hits[0].Score, result.Hits[1].Score, 1e-15)
	assert.Contains(t, result.Hits[1].Excerpt, "lexical needle only")
	assert.Equal(t, 1, store.lookups, "one canonical query loads the whole page")
}

func TestServiceHybridWidensLexicalWithoutRepeatingSemanticQuery(t *testing.T) {
	index := openGenerationTestIndex(t)
	var docs []searchdoc.Document
	vectors := make(map[string][]vector.ChunkVector)
	for i := range 13 {
		group := "panel"
		if i == 0 {
			group = "older"
		}
		doc := queryTestDocument(int64(i+1), group, "needle", queryDocOptions{})
		docs = append(docs, doc)
		vectors[doc.DocKey] = []vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	model := testSpace("widening", 2)
	seedActiveGeneration(t, index, model, vectors)
	serving, ok, err := index.ServingGeneration(t.Context(), model)
	require.NoError(t, err)
	require.True(t, ok)
	var sequence int
	var name, path string
	require.NoError(t, index.db.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&sequence, &name, &path))
	connector := &cursorConnector{base: index.db.Driver(), path: path}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	service := NewService(nil, &Index{db: db, vectors: index.vectors}, nil, nil)
	_, _, err = service.fuse(t.Context(), "needle",
		semanticQuery{key: serving.Key, vector: vector.Vector{1, 0}}, SearchFilters{}, 2, 20)
	require.NoError(t, err)
	var lexicalQueries, semanticQueries int
	for _, query := range connector.queries {
		if strings.Contains(query, "WITH ident AS MATERIALIZED") {
			lexicalQueries++
		}
		if strings.Contains(query, "WITH chunks AS MATERIALIZED") {
			semanticQueries++
		}
	}
	assert.Equal(t, 2, lexicalQueries, "the panel fills the first lexical window")
	assert.Equal(t, 1, semanticQueries, "lexical widening leaves semantic inputs unchanged")
}

func TestServiceSinceFilterIsExactWithinOneSecondOnBothLegs(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	second := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	// RFC3339Nano stores these as "...12:00:00Z" and "...12:00:00.9Z"; as
	// text the later one sorts first.
	before := queryTestDocument(1, "before", "needle", queryDocOptions{finished: second})
	after := queryTestDocument(2, "after", "needle", queryDocOptions{finished: second.Add(900 * time.Millisecond)})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{before, after}, nil)
	require.NoError(t, err)
	model := testSpace("since", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		before.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
		after.DocKey:  {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
	})
	service := NewService(newServiceStore(before, after), index,
		&serviceEmbedder{space: model, query: vector.Vector{1, 0}}, activeServiceRuntime(model))
	since := second.Add(500 * time.Millisecond)

	filters := SearchFilters{Since: &since}
	lexicalMembers, err := flatten(index.SearchLexical(ctx, "needle", filters, 10))
	require.NoError(t, err)
	require.Len(t, lexicalMembers, 1, "the lexical leg filters in SQL")
	assert.Equal(t, after.DocKey, lexicalMembers[0].DocKey)
	serving, ok, err := index.ServingGeneration(ctx, model)
	require.NoError(t, err)
	require.True(t, ok)
	semanticMembers, err := flatten(index.SearchSemantic(ctx, serving.Key, vector.Vector{1, 0}, 10, filters))
	require.NoError(t, err)
	require.Len(t, semanticMembers, 1, "the semantic leg filters in SQL")
	assert.Equal(t, after.DocKey, semanticMembers[0].DocKey)

	for _, mode := range []SearchMode{ModeLexical, ModeSemantic, ModeHybrid} {
		t.Run(string(mode), func(t *testing.T) {
			result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: mode, Limit: 10, Since: &since})
			require.NoError(t, err)
			require.Len(t, result.Hits, 1)
			assert.Equal(t, after.Source.ReviewID, result.Hits[0].ReviewID)
		})
	}
}

func TestServiceCredentialRejectedReasonAndRecovery(t *testing.T) {
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "group", "literal needle", queryDocOptions{})
	_, err := index.RefreshMirrorPage(t.Context(), []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	model := testSpace("test", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{doc.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}})
	var failure error = &embedclient.APIError{StatusCode: 401}
	embedder := &serviceEmbedder{space: model, embed: func(context.Context) ([]float32, error) { return []float32{1, 0}, failure }}
	r := NewReconciler(&reconcilerStore{}, index, embedder, ReconcilerConfig{CredentialSource: "inline"})
	service := NewService(newServiceStore(doc), index, embedder, r)
	result, err := service.Search(t.Context(), SearchParams{Query: "needle", Mode: ModeAuto})
	require.NoError(t, err)
	assert.Equal(t, "embedding authentication rejected (401)", result.DegradedReason)
	assert.Equal(t, "rejected", r.Health().Credential)
	for _, mode := range []SearchMode{ModeSemantic, ModeHybrid} {
		_, err = service.Search(t.Context(), SearchParams{Query: "needle", Mode: mode})
		var modeErr *ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(t, 503, modeErr.Status)
		assert.Equal(t, "embedding authentication rejected (401)", modeErr.Reason)
	}
	failure = nil
	_, err = service.Search(t.Context(), SearchParams{Query: "needle", Mode: ModeSemantic})
	require.NoError(t, err)
	assert.Equal(t, "ok", r.Health().Credential)
	assert.Empty(t, r.Health().CredentialReason)
	assert.Empty(t, r.Health().LastError)
}

func TestServiceHybridDeletedReviewContributesNoEvidence(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	panel := "00000000-0000-4000-8000-000000009999"
	deleted := queryTestDocument(1, panel, "needle needle needle", queryDocOptions{})
	survivor := queryTestDocument(2, panel, "unrelated wording", queryDocOptions{})
	other := queryTestDocument(3, "other-group", "needle among other words here", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{deleted, survivor, other}, nil)
	require.NoError(t, err)
	model := testSpace("deleted-evidence", 2)
	seedActiveGeneration(t, index, model, map[string][]vector.ChunkVector{
		deleted.DocKey:  {{ChunkIndex: 0, Vector: vector.Vector{0, 1}}},
		survivor.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0.8, 0.6}}},
		other.DocKey:    {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
	})
	store := newServiceStore(deleted, survivor, other)
	delete(store.docs, deleted.DocKey)
	runtime := activeServiceRuntime(model)
	service := NewService(store, index, &serviceEmbedder{space: model, query: vector.Vector{1, 0}}, runtime)

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeHybrid, Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Hits, 2)
	// Before the deletion both groups scored 1/61 + 1/62. The panel's lexical
	// evidence came only from the deleted review, so it drops to 1/62.
	assert.Equal(t, other.Source.ReviewID, result.Hits[0].ReviewID)
	assert.Equal(t, []string{MatchLexical, MatchSemantic}, result.Hits[0].MatchedIn)
	assert.InDelta(t, 1.0/61.0+1.0/62.0, result.Hits[0].Score, 1e-12)
	assert.Equal(t, survivor.Source.ReviewID, result.Hits[1].ReviewID)
	assert.Equal(t, []string{MatchSemantic}, result.Hits[1].MatchedIn)
	assert.InDelta(t, 1.0/62.0, result.Hits[1].Score, 1e-12)
	for _, hit := range result.Hits {
		assert.NotEqual(t, deleted.Source.ReviewID, hit.ReviewID)
	}
	assert.Equal(t, map[int64]struct{}{deleted.Source.JobID: {}}, runtime.wokenJobs)
	assert.Zero(t, runtime.changeWakes)
}
