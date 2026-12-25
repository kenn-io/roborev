package searchindex

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
	"go.kenn.io/kit/vector"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/storage"
)

func TestLiteralQueryQuotesSegmentsAndCountsSearchableWords(t *testing.T) {
	tests := map[string]struct {
		match string
		words int
	}{
		"foo/bar.go:42":     {`"foo/bar.go:42"`, 1},
		"retry-safe":        {`"retry-safe"`, 1},
		`say "hello"`:       {`"say" """hello"""`, 2},
		"OR NEAR NOT":       {`"OR" "NEAR" "NOT"`, 3},
		"foo ---":           {`"foo" "---"`, 1},
		"  alpha\t beta\n ": {`"alpha" "beta"`, 2},
		"--- / ::: ":        {"", 0},
		"\t\n ":             {"", 0},
	}
	for input, want := range tests {
		t.Run(fmt.Sprintf("%q", input), func(t *testing.T) {
			match, words := splitQuery(input)
			assert.Equal(t, want.match, match)
			assert.Empty(t, words)
			assert.Equal(t, want.words, LiteralWordCount(input))
		})
	}
	for input, want := range map[string]struct {
		match string
		words []string
	}{
		"界/面.go:42 retry-safe": {"", []string{"界/面.go:42", "retry-safe"}},
		"超时，重试":                {"", []string{"超时", "重试"}},
	} {
		match, words := splitQuery(input)
		assert.Equal(t, want.match, match)
		assert.Equal(t, want.words, words)
		assert.Equal(t, 2, LiteralWordCount(input))
	}
}

func TestCandidateTargetHasFloorMultiplierAndCeiling(t *testing.T) {
	assert.Equal(t, 50, candidateTarget(1))
	assert.Equal(t, 60, candidateTarget(20))
	assert.Equal(t, 200, candidateTarget(100))
	assert.Equal(t, 200, candidateTarget(1000))
}

func TestSearchLexicalTreatsPathsHyphensQuotesAndKeywordsLiterally(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	docs := []searchdoc.Document{
		queryTestDocument(1, "panel-path", "Finding: high foo/bar.go:42\nProblem: retry-safe parser failed", queryDocOptions{}),
		queryTestDocument(2, "panel-quote", `Problem: say "hello" before returning`, queryDocOptions{}),
		queryTestDocument(3, "panel-keyword", "Problem: OR NEAR NOT are ordinary words", queryDocOptions{}),
	}
	_, err := index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)

	for query, wantDoc := range map[string]string{
		"foo/bar.go:42": docs[0].DocKey,
		"retry-safe":    docs[0].DocKey,
		`"hello"`:       docs[1].DocKey,
		"OR NEAR NOT":   docs[2].DocKey,
	} {
		t.Run(query, func(t *testing.T) {
			hits, err := flatten(index.SearchLexical(ctx, query, SearchFilters{}, 20))
			require.NoError(t, err)
			require.NotEmpty(t, hits)
			assert.Equal(t, wantDoc, hits[0].DocKey)
		})
	}

	for _, query := range []string{"", " \t\n ", "--- / :::"} {
		hits, err := flatten(index.SearchLexical(ctx, query, SearchFilters{}, 20))
		require.NoError(t, err)
		assert.Empty(t, hits)
	}
}

func TestSearchRangeSHAPrefixes(t *testing.T) {
	index := openGenerationTestIndex(t)
	source := queryTestDocument(1, "range", "ordinary review", queryDocOptions{}).Source
	source.CommitSHA = ""
	source.GitRef = strings.Repeat("a", 40) + ".." + strings.Repeat("b", 40)
	_, err := index.RefreshMirrorPage(t.Context(), []searchdoc.Document{searchdoc.Render(source)}, nil)
	require.NoError(t, err)
	for _, prefix := range []string{"aaaaaaa", "BBBBBBBBBB"} {
		hits, err := flatten(index.SearchLexical(t.Context(), prefix, SearchFilters{}, 10))
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Contains(t, hits[0].MatchedIn(), MatchIdentifier)
	}
}

func TestSearchLexicalRanksIdentifiersAndSHAPrefixesBeforeBM25(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	shaA := "abcdef0123456789abcdef0123456789abcdef01"
	shaB := "abcdef0999999999999999999999999999999999"
	docs := []searchdoc.Document{
		queryTestDocument(1, "group-bm25", strings.Repeat("abcdef0123456789abcdef0123456789abcdef01 ", 8), queryDocOptions{
			commitSHA: "1111111111111111111111111111111111111111",
			finished:  time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC),
		}),
		queryTestDocument(2, "group-a", "ordinary review prose", queryDocOptions{
			commitSHA: shaA,
			finished:  time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC),
		}),
		queryTestDocument(3, "group-b", "ordinary review prose", queryDocOptions{
			commitSHA: shaB,
			finished:  time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC),
		}),
	}
	_, err := index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)

	full, err := flatten(index.SearchLexical(ctx, shaA, SearchFilters{}, 10))
	require.NoError(t, err)
	require.NotEmpty(t, full)
	assert.Equal(t, docs[1].DocKey, full[0].DocKey)
	assert.Contains(t, full[0].MatchedIn(), MatchIdentifier)

	unique, err := flatten(index.SearchLexical(ctx, "abcdef01", SearchFilters{}, 10))
	require.NoError(t, err)
	require.Len(t, unique, 1)
	assert.Equal(t, docs[1].DocKey, unique[0].DocKey)

	ambiguous, err := flatten(index.SearchLexical(ctx, "abcdef0", SearchFilters{}, 10))
	require.NoError(t, err)
	require.Len(t, ambiguous, 2)
	assert.Equal(t, []string{docs[2].DocKey, docs[1].DocKey}, []string{ambiguous[0].DocKey, ambiguous[1].DocKey})
	assert.ElementsMatch(t, []string{MatchIdentifier}, ambiguous[0].MatchedIn())

	// The exact repo name must rank ahead of a full window of stronger prose matches.
	for i := range 30 {
		docs = append(docs, queryTestDocument(int64(i+10), fmt.Sprintf("prose-%d", i), strings.Repeat("project ", 8), queryDocOptions{}))
	}
	exactRepo := queryTestDocument(100, "exact-repo", "project "+strings.Repeat("filler ", 100), queryDocOptions{repoName: "project"})
	docs = append(docs, exactRepo)
	_, err = index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)
	repoHits, err := flatten(index.SearchLexical(ctx, "project", SearchFilters{}, 1))
	require.NoError(t, err)
	require.Len(t, repoHits, 1)
	assert.Equal(t, exactRepo.DocKey, repoHits[0].DocKey)
	assert.ElementsMatch(t, []string{MatchIdentifier, MatchLexical}, repoHits[0].MatchedIn())
	assert.InDelta(t, 1.0, repoHits[0].Score, 1e-15)
	assert.Equal(t, exactRepo.Content, repoHits[0].Excerpt)
}

func TestSearchLexicalAppliesEveryMirrorFilterBeforeLimit(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	cutoff := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	docs := make([]searchdoc.Document, 0, 61)
	for i := range 60 {
		docs = append(docs, queryTestDocument(int64(i+1), fmt.Sprintf("excluded-%d", i), "needle needle needle", queryDocOptions{
			repoID:   99,
			branch:   "other",
			verdict:  "fail",
			closed:   true,
			finished: cutoff.Add(-time.Hour),
		}))
	}
	wanted := queryTestDocument(100, "wanted", "needle", queryDocOptions{
		repoID:   7,
		branch:   "feature/search",
		verdict:  "pass",
		finished: cutoff.Add(time.Hour),
	})
	docs = append(docs, wanted)
	_, err := index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)

	hits, err := flatten(index.SearchLexical(ctx, "needle", SearchFilters{
		RepoIDs: []int64{7}, Branch: "feature/search", Since: &cutoff, Verdict: "pass", State: StateOpen,
	}, 1))
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, wanted.DocKey, hits[0].DocKey)
}

func TestSemanticProbeReportsTheRawNeighborBeyondTheDeepCeiling(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "probe-group", "semantic chunks", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	model := testSpace("probe", 2)
	key, err := index.ResolveGeneration(ctx, model)
	require.NoError(t, err)
	pending, err := index.PendingGeneration(ctx, key, 1)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	vectors := make([]vector.ChunkVector, 1002)
	for i := range vectors {
		vectors[i] = vector.ChunkVector{ChunkIndex: i, Vector: vector.Vector{1, 0}}
	}
	require.NoError(t, index.SaveGenerationVectors(ctx, key, pending[0], vectors))
	require.NoError(t, index.ActivateGeneration(ctx, key))

	probeScore, hasProbe, err := index.SemanticProbe(ctx, key, vector.Vector{1, 0}, semanticDeepLimit)
	require.NoError(t, err)
	require.True(t, hasProbe)
	assert.InDelta(t, 1, probeScore, 0.0001)
	candidates, err := flatten(index.SearchSemantic(ctx, key, vector.Vector{1, 0}, semanticDeepLimit, SearchFilters{}))
	require.NoError(t, err)
	require.Len(t, candidates, 1, "chunks roll up to their document")
	assert.Equal(t, doc.DocKey, candidates[0].DocKey)

	_, hasProbe, err = index.SemanticProbe(ctx, key, vector.Vector{1, 0}, len(vectors))
	require.NoError(t, err)
	assert.False(t, hasProbe, "no raw neighbor exists beyond the stored chunks")
}

func TestSemanticProbeObservesRawCeilingBeforeFreshnessJoin(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	stale := queryTestDocument(1, "stale", "stale raw chunks", queryDocOptions{})
	fresh := queryTestDocument(2, "fresh", "fresh result beyond ceiling", queryDocOptions{})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{stale, fresh}, nil)
	require.NoError(t, err)
	model := testSpace("raw-probe", 2)
	key, err := index.ResolveGeneration(ctx, model)
	require.NoError(t, err)
	pending, err := index.PendingGeneration(ctx, key, 2)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	for _, item := range pending {
		if item.Doc == stale.DocKey {
			vectors := make([]vector.ChunkVector, semanticDeepLimit+1)
			for i := range vectors {
				vectors[i] = vector.ChunkVector{ChunkIndex: i, Vector: vector.Vector{1, 0}}
			}
			require.NoError(t, index.SaveGenerationVectors(ctx, key, item, vectors))
			continue
		}
		require.Equal(t, fresh.DocKey, item.Doc)
		require.NoError(t, index.SaveGenerationVectors(ctx, key, item,
			[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{0.8, 0.6}}}))
	}
	require.NoError(t, index.ActivateGeneration(ctx, key))

	stale.Source.Output = "changed after embedding"
	stale = searchdoc.Render(stale.Source)
	_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{stale}, nil)
	require.NoError(t, err)
	beyond, err := flatten(index.SearchSemantic(ctx, key, vector.Vector{1, 0}, semanticDeepLimit+2, SearchFilters{}))
	require.NoError(t, err)
	require.Len(t, beyond, 1, "the fresh above-floor hit exists just beyond the stale raw window")
	assert.Equal(t, fresh.DocKey, beyond[0].DocKey)
	assert.GreaterOrEqual(t, beyond[0].Score, semanticCosineFloor)

	hits, err := flatten(index.SearchSemantic(ctx, key, vector.Vector{1, 0}, semanticDeepLimit, SearchFilters{}))
	require.NoError(t, err)
	assert.Empty(t, hits, "stale raw hits must not become candidates")
	probeScore, hasProbe, err := index.SemanticProbe(ctx, key, vector.Vector{1, 0}, semanticDeepLimit)
	require.NoError(t, err)
	require.True(t, hasProbe, "freshness joins must not erase the raw hit at the ceiling probe")
	assert.GreaterOrEqual(t, float64(probeScore), semanticCosineFloor)
}

type queryDocOptions struct {
	repoID    int64
	repoName  string
	branch    string
	commitSHA string
	verdict   string
	closed    bool
	finished  time.Time
	jobID     int64
}

func queryTestDocument(id int64, group, output string, options queryDocOptions) searchdoc.Document {
	if options.repoID == 0 {
		options.repoID = 7
	}
	if options.repoName == "" {
		options.repoName = "example/repo"
	}
	if options.branch == "" {
		options.branch = "main"
	}
	if options.commitSHA == "" {
		options.commitSHA = fmt.Sprintf("%040x", id)
	}
	if options.verdict == "" {
		options.verdict = "pass"
	}
	if options.finished.IsZero() {
		options.finished = time.Date(2026, 9, 15, 12, 0, 0, int(id), time.UTC)
	}
	if options.jobID == 0 {
		options.jobID = 100 + id
	}
	return searchdoc.Render(storage.SearchReviewSource{
		ReviewID: id, JobID: options.jobID, RepoID: options.repoID,
		ReviewUUID:   fmt.Sprintf("00000000-0000-4000-8000-%012d", id),
		JobUUID:      fmt.Sprintf("10000000-0000-4000-8000-%012d", id),
		PanelRunUUID: group,
		RepoName:     options.repoName, Branch: options.branch,
		GitRef: options.commitSHA, CommitSHA: options.commitSHA,
		ReviewType: "commit", PanelRole: "member", Agent: "test",
		Verdict: options.verdict, Closed: options.closed, FinishedAt: options.finished,
		Output: output,
	})
}

func TestSemanticCandidatesApplyFiltersAfterTheCandidateWindow(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	nearest := queryTestDocument(1, "closed-group", "closed nearest", queryDocOptions{closed: true})
	open := queryTestDocument(2, "open-group", "open next", queryDocOptions{})
	otherRepo := queryTestDocument(3, "other-group", "other repo", queryDocOptions{repoID: 9})
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{nearest, open, otherRepo}, nil)
	require.NoError(t, err)
	space := testSpace("filters", 2)
	seedActiveGeneration(t, index, space, map[string][]vector.ChunkVector{
		nearest.DocKey:   {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
		open.DocKey:      {{ChunkIndex: 0, Vector: vector.Vector{0.9, 0.1}}},
		otherRepo.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{0.8, 0.2}}},
	})
	serving, ok, err := index.ServingGeneration(ctx, space)
	require.NoError(t, err)
	require.True(t, ok)

	candidates, err := flatten(index.SearchSemantic(ctx, serving.Key, vector.Vector{1, 0}, 3,
		SearchFilters{RepoIDs: []int64{7}, State: StateOpen}))
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, open.DocKey, candidates[0].DocKey)

	windowed, err := flatten(index.SearchSemantic(ctx, serving.Key, vector.Vector{1, 0}, 1,
		SearchFilters{RepoIDs: []int64{7}, State: StateOpen}))
	require.NoError(t, err)
	assert.Empty(t, windowed, "filters run after the raw candidate window, not before it")
}

// flatten lists a leg's members in rank order: groups best first, members best
// first within each group.
func flatten(groups []legGroup, err error) ([]legMember, error) {
	var members []legMember
	for _, group := range groups {
		members = append(members, group.Members...)
	}
	return members, err
}

func TestSearchLexicalReadsNoMirrorRowOutsideItsMatches(t *testing.T) {
	index := openGenerationTestIndex(t)
	statement := index.lexicalLeg("zzqxv", SearchFilters{}, 3, 12)
	rows, err := index.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement.SQL, statement.Args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		assert.NotRegexp(t, `\bSCAN (d|review_mirror)\b`, detail)
	}
	require.NoError(t, rows.Err())
}

func TestSearchLexicalReturnsEveryGroupMemberPastTheWindow(t *testing.T) {
	index := openGenerationTestIndex(t)
	docs := []searchdoc.Document{
		queryTestDocument(1, "panel", strings.Repeat("needle ", 8), queryDocOptions{}),
		queryTestDocument(2, "panel", "weak needle "+strings.Repeat("filler words ", 80), queryDocOptions{}),
	}
	for i := range 30 {
		docs = append(docs, queryTestDocument(int64(i+3), fmt.Sprintf("other-%d", i), "needle ordinary text", queryDocOptions{}))
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	groups, err := index.SearchLexical(t.Context(), "needle", SearchFilters{}, 1)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Members, 2)
	assert.Equal(t, docs[0].DocKey, groups[0].Members[0].DocKey)
	assert.Equal(t, docs[1].DocKey, groups[0].Members[1].DocKey)
	assert.Contains(t, groups[0].Members[1].Excerpt, "weak needle filler")
}

func TestSearchLexicalWidensWhenOnePanelFillsTheWindow(t *testing.T) {
	index := openGenerationTestIndex(t)
	var docs []searchdoc.Document
	for range 12 {
		docs = append(docs, queryTestDocument(int64(len(docs)+1), "panel-0", "needle needle needle", queryDocOptions{}))
	}
	lone := queryTestDocument(int64(len(docs)+1), "lone", "needle "+strings.Repeat("filler ", 30), queryDocOptions{})
	docs = append(docs, lone)
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	groups, err := index.SearchLexical(t.Context(), "needle", SearchFilters{}, 2)
	require.NoError(t, err)
	require.Len(t, groups, 2)
	require.Len(t, groups[0].Members, 12)
	assert.Equal(t, lone.DocKey, groups[1].Members[0].DocKey)
}

func TestSearchLexicalBreaksEqualScoresByRecencyPastTheWindow(t *testing.T) {
	index := openGenerationTestIndex(t)
	docs := make([]searchdoc.Document, 20)
	base := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	for i := range docs {
		// Later keys are newer, so a doc_key window would choose the wrong groups.
		docs[i] = queryTestDocument(int64(i+1), fmt.Sprintf("group-%d", i), "needle same text", queryDocOptions{finished: base.Add(time.Duration(i) * time.Hour)})
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	hits, err := flatten(index.SearchLexical(t.Context(), "needle", SearchFilters{}, 3))
	require.NoError(t, err)
	require.Len(t, hits, 3)
	assert.Equal(t, []string{docs[19].DocKey, docs[18].DocKey, docs[17].DocKey}, []string{hits[0].DocKey, hits[1].DocKey, hits[2].DocKey})
}

func TestSearchLexicalBoundsIdentifiersAndKeepsMembersPastTheWindow(t *testing.T) {
	index := openGenerationTestIndex(t)
	older := queryTestDocument(1, "older", "brief review", queryDocOptions{})
	docs := []searchdoc.Document{older}
	for i := range 12 {
		docs = append(docs, queryTestDocument(int64(i+2), "panel", strings.Repeat("filler ", 80), queryDocOptions{}))
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("groups=%d", limit), func(t *testing.T) {
			groups, err := index.SearchLexical(t.Context(), "main", SearchFilters{}, limit)
			require.NoError(t, err)
			require.Len(t, groups, limit)
			require.Len(t, groups[0].Members, 12)
			for i, member := range groups[0].Members {
				assert.Equal(t, docs[12-i].DocKey, member.DocKey)
				assert.True(t, member.Identifier)
				assert.InDelta(t, 1.0, member.Score, 1e-15)
				assert.Equal(t, docs[12-i].Content, member.Excerpt)
			}
			if limit == 2 {
				require.Len(t, groups[1].Members, 1)
				assert.Equal(t, older.DocKey, groups[1].Members[0].DocKey)
			}
		})
	}
}

func TestSearchLexicalReturnsProseAfterIdentifierGroupsWhenLimitAllows(t *testing.T) {
	index := openGenerationTestIndex(t)
	docs := []searchdoc.Document{
		queryTestDocument(1, "older", "older review", queryDocOptions{}),
		queryTestDocument(2, "panel", "identifier review", queryDocOptions{}),
		queryTestDocument(3, "panel", "main in prose", queryDocOptions{branch: "feature"}),
		queryTestDocument(4, "newer", "newer review", queryDocOptions{}),
		queryTestDocument(5, "prose", strings.Repeat("main ", 30), queryDocOptions{branch: "feature"}),
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)

	groups, err := index.SearchLexical(t.Context(), "main", SearchFilters{}, 4)
	require.NoError(t, err)
	require.Len(t, groups, 4)
	assert.Equal(t, []string{"newer", "panel", "older", "prose"}, []string{groups[0].Key, groups[1].Key, groups[2].Key, groups[3].Key})
	require.Len(t, groups[1].Members, 2)
	assert.Equal(t, docs[1].DocKey, groups[1].Members[0].DocKey)
	assert.True(t, groups[1].Members[0].Identifier)
	assert.Equal(t, docs[1].Content, groups[1].Members[0].Excerpt)
	assert.Equal(t, docs[2].DocKey, groups[1].Members[1].DocKey)
	assert.True(t, groups[1].Members[1].Lexical)
	assert.Contains(t, groups[1].Members[1].Excerpt, "main in prose")
}

func TestSearchLexicalUnspacedWords(t *testing.T) {
	index := openGenerationTestIndex(t)
	finished := func(hour int) time.Time { return time.Date(2026, 9, 15, hour, 0, 0, 0, time.UTC) }
	docs := []searchdoc.Document{
		queryTestDocument(1, "timeout", "retry 处理请求超时后重试", queryDocOptions{finished: finished(3)}),
		queryTestDocument(2, "name", "李小龙", queryDocOptions{finished: finished(2)}),
		queryTestDocument(3, "api", "重试前检查API超时", queryDocOptions{finished: finished(1)}),
		queryTestDocument(4, "branch", "retry", queryDocOptions{branch: "修复-login", finished: finished(6)}),
		queryTestDocument(5, "exact", "ordinary", queryDocOptions{branch: "修复", finished: finished(4)}),
		queryTestDocument(6, "text", "需要修复问题", queryDocOptions{finished: finished(5)}),
		queryTestDocument(7, "apart", "龙 龙", queryDocOptions{finished: finished(7)}),
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	for query, ids := range map[string][]int{
		"超时": {1, 3}, "小龙": {2}, "龙小": {}, "龙-龙": {},
		"retry 超时": {1}, "超时，重试": {1, 3}, "api超时": {3}, "API 超时": {3}, "修复": {5, 4, 6},
	} {
		t.Run(query, func(t *testing.T) {
			hits, err := flatten(index.SearchLexical(t.Context(), query, SearchFilters{}, 10))
			require.NoError(t, err)
			require.Len(t, hits, len(ids))
			for i, id := range ids {
				assert.Equal(t, docs[id-1].DocKey, hits[i].DocKey)
			}
			if query == "修复" {
				assert.True(t, hits[0].Identifier)
			}
		})
	}
}

func TestSearchLexicalUnspacedUnicodeAndLongQueries(t *testing.T) {
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "mixed", "retry MÜLLER東京 ａｐｉ超时 需要重试", queryDocOptions{})
	_, err := index.RefreshMirrorPage(t.Context(), []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	for _, query := range []string{"ＡＰＩ超时", "retry muller東京 重试", strings.Repeat("超 ", 1000)} {
		hits, err := flatten(index.SearchLexical(t.Context(), query, SearchFilters{}, 10))
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		assert.Equal(t, doc.DocKey, hits[0].DocKey)
	}
}

func TestSearchLexicalUnspacedWordsInRowsNotYetFolded(t *testing.T) {
	index := openGenerationTestIndex(t)
	doc := queryTestDocument(1, "old", strings.Repeat("a ", 100)+"Call GetUser for 李小龙", queryDocOptions{})
	_, err := index.RefreshMirrorPage(t.Context(), []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	// An index written by an earlier release holds the original capitals.
	_, err = index.db.ExecContext(t.Context(), `UPDATE review_fts SET (content, identifiers) =
		(SELECT content, identifiers FROM review_mirror WHERE review_mirror.rowid = review_fts.rowid)`)
	require.NoError(t, err)

	for _, query := range []string{"GetUser 小龙", "小龙 getuser"} {
		hits, err := flatten(index.SearchLexical(t.Context(), query, SearchFilters{}, 10))
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		assert.Contains(t, hits[0].Excerpt, "GetUser for 李小龙", query)
	}
}

func TestSearchLexicalUnspacedPanelPastWindow(t *testing.T) {
	index := openGenerationTestIndex(t)
	var docs []searchdoc.Document
	for i, group := range []string{"panel", "a", "b", "c", "panel", "closed"} {
		finished := time.Date(2026, 9, 15, i, 0, 0, 0, time.UTC)
		docs = append(docs, queryTestDocument(int64(6-i), group, "处理请求超时", queryDocOptions{closed: group == "closed", finished: finished}))
	}
	_, err := index.RefreshMirrorPage(t.Context(), docs, nil)
	require.NoError(t, err)
	hits, err := flatten(index.SearchLexical(t.Context(), "超时", SearchFilters{State: StateOpen}, 1))
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, docs[4].DocKey, hits[0].DocKey)
	assert.Equal(t, docs[0].DocKey, hits[1].DocKey)
}

func TestSearchLexicalMatchesLettersHoweverTyped(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	var docs []searchdoc.Document
	keys := map[string]string{}
	for _, example := range textmatchtest.Examples() {
		if _, ok := keys[example.Text]; ok {
			continue
		}
		id := int64(len(docs) + 1)
		doc := queryTestDocument(id, fmt.Sprintf("example-%d", id), example.Text, queryDocOptions{})
		docs = append(docs, doc)
		keys[example.Text] = doc.DocKey
	}
	_, err := index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)

	// Review search matches whole words in languages that put spaces between
	// words, so a letter inside one is not found.
	partOfWord := map[string]string{
		norm.NFC.String("s"): norm.NFC.String("Maß"),
		norm.NFC.String("й"): norm.NFC.String("Зайка"),
	}
	for _, example := range textmatchtest.Examples() {
		want := example.Match
		if text, ok := partOfWord[norm.NFC.String(example.Query)]; ok && text == norm.NFC.String(example.Text) {
			want = false
		}
		hits, err := flatten(index.SearchLexical(ctx, example.Query, SearchFilters{}, len(docs)))
		require.NoError(t, err)
		found := slices.ContainsFunc(hits, func(hit legMember) bool { return hit.DocKey == keys[example.Text] })
		assert.Equal(t, want, found, "query %+q in %+q", example.Query, example.Text)
	}
}
