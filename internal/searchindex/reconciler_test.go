package searchindex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"

	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
)

type reconcilerStore struct {
	mu      sync.Mutex
	sources []storage.SearchReviewSource
	calls   []feedCall
	err     error
}

type feedCall struct {
	after int64
	limit int
}

func (s *reconcilerStore) ListSearchDocuments(_ context.Context, after int64, limit int) ([]storage.SearchReviewSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, feedCall{after: after, limit: limit})
	if s.err != nil {
		return nil, s.err
	}
	result := make([]storage.SearchReviewSource, 0, limit)
	for _, source := range s.sources {
		if source.ReviewID > after {
			result = append(result, source)
			if len(result) == limit {
				break
			}
		}
	}
	return result, nil
}

func (s *reconcilerStore) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *reconcilerStore) GetSearchDocumentForJob(_ context.Context, jobID int64) (*storage.SearchReviewSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	for _, source := range s.sources {
		if source.JobID == jobID {
			return &source, nil
		}
	}
	return nil, nil
}

type reconcilerEmbedder struct {
	space     embedmodel.Descriptor
	batchSize int
	mu        sync.Mutex
	calls     [][]string
	embed     func(context.Context, []string) ([][]float32, error)
}

func TestEmbeddingsReportConfiguredBatchSize(t *testing.T) {
	client, err := NewEmbeddings(embedconfig.Embedder{
		BaseURL: "http://127.0.0.1:9", Model: "model", Dims: 2, BatchSize: 7,
	}, "", searchdoc.RecipeVersion)
	require.NoError(t, err)
	assert.Equal(t, 7, client.Batch().Items)

	defaulted, err := NewEmbeddings(embedconfig.Embedder{
		BaseURL: "http://127.0.0.1:9", Model: "model", Dims: 2,
	}, "", searchdoc.RecipeVersion)
	require.NoError(t, err)
	assert.Equal(t, embedconfig.DefaultBatchItems, defaulted.Batch().Items)
}

func (e *reconcilerEmbedder) EncodeFunc(role embedconfig.Role) vector.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		if role != embedconfig.RoleDocument {
			return nil, fmt.Errorf("unexpected role %q", role)
		}
		return e.embedDocuments(ctx, texts)
	}
}

func (e *reconcilerEmbedder) embedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls = append(e.calls, append([]string(nil), texts...))
	e.mu.Unlock()
	if e.embed != nil {
		return e.embed(ctx, texts)
	}
	result := make([][]float32, len(texts))
	for i := range result {
		result[i] = make([]float32, e.space.Model.Dimensions)
		result[i][0] = 1
	}
	return result, nil
}

func (e *reconcilerEmbedder) Space() embedmodel.Descriptor { return e.space }

func (e *reconcilerEmbedder) Batch() embedconfig.Batch {
	return embedconfig.Batch{Items: e.batchSize}
}

func (e *reconcilerEmbedder) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func TestSearchWaitsForReconcilerToOpenIndex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reviews.search.db")
		sources := makeSearchSources(2)
		sources[0].Output = "existing"
		sources[1].Output = "recent"
		docs := []searchdoc.Document{searchdoc.Render(sources[0]), searchdoc.Render(sources[1])}
		seed, err := Open(t.Context(), path)
		require.NoError(t, err)
		_, err = seed.RefreshMirrorPage(t.Context(), docs[:1], nil)
		require.NoError(t, err)
		require.NoError(t, seed.Close())

		index := New(path)
		t.Cleanup(func() { require.NoError(t, index.Close()) })
		r := NewReconciler(&reconcilerStore{sources: sources}, index, nil, ReconcilerConfig{})
		service := NewService(newServiceStore(docs...), index, nil, r)
		ctx := t.Context()
		var result SearchResult
		finished := make(chan error, 1)
		go func() {
			result, err = service.Search(ctx, SearchParams{Query: "existing"})
			finished <- err
		}()
		synctest.Wait()
		require.Empty(t, finished)
		startReconciler(t, r)
		require.NoError(t, <-finished)
		require.Len(t, result.Hits, 1)
		assert.Equal(t, sources[0].JobID, result.Hits[0].JobID)
		synctest.Wait()
		require.True(t, r.Health().MirrorComplete)
		result, err = service.Search(ctx, SearchParams{Query: "recent"})
		require.NoError(t, err)
		require.Len(t, result.Hits, 1)
		assert.Equal(t, sources[1].JobID, result.Hits[0].JobID)
	})
}

func TestSearchUnblocksWhenReconcilerStopsBeforeOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		index := New(filepath.Join(t.TempDir(), "reviews.search.db"))
		t.Cleanup(func() { require.NoError(t, index.Close()) })
		r := NewReconciler(&reconcilerStore{}, index, nil, ReconcilerConfig{})
		service := NewService(newServiceStore(), index, nil, r)
		request, stop := context.WithTimeout(t.Context(), time.Minute)
		defer stop()
		failed := make(chan error, 1)
		go func() {
			_, err := service.Search(request, SearchParams{Query: "needle"})
			failed <- err
		}()
		synctest.Wait()
		require.Empty(t, failed)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, r.Run(ctx), context.Canceled)
		var modeErr *ModeError
		require.ErrorAs(t, <-failed, &modeErr)
		assert.Equal(t, http.StatusServiceUnavailable, modeErr.Status)
		assert.NotContains(t, modeErr.Reason, "log")
		assert.NoFileExists(t, index.path)
	})
}

func TestReconcilerRetriesFailedIndexOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reviews.search.db")
		require.NoError(t, os.Mkdir(path, 0o700))
		index := New(path)
		t.Cleanup(func() { require.NoError(t, index.Close()) })
		r := NewReconciler(&reconcilerStore{}, index, nil, ReconcilerConfig{})
		service := NewService(newServiceStore(), index, nil, r)
		ctx := t.Context()
		failed := make(chan error, 1)
		go func() {
			_, err := service.Search(ctx, SearchParams{Query: "needle"})
			failed <- err
		}()
		synctest.Wait()
		require.Empty(t, failed)
		startReconciler(t, r)
		var modeErr *ModeError
		require.ErrorAs(t, <-failed, &modeErr)
		assert.Equal(t, http.StatusServiceUnavailable, modeErr.Status)
		synctest.Wait()
		assert.Equal(t, "mirror", r.Health().LastError)
		require.NoError(t, os.Remove(path))
		time.Sleep(defaultMinBackoff)
		synctest.Wait()
		_, err := service.Search(ctx, SearchParams{Query: "needle"})
		require.NoError(t, err)
		assert.Empty(t, r.Health().LastError)
	})
}

func TestReconcilerWakeCoalescesAndRunScansOnStartup(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{}
	r := NewReconciler(store, index, nil, ReconcilerConfig{SweepInterval: time.Hour})

	for range 100 {
		r.Wake()
	}
	assert.Len(t, r.wake, 1)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	require.Eventually(t, func() bool { return store.callCount() > 0 }, time.Second, time.Millisecond)
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestReconcilerMirrorPagesAreCappedAt500(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(700)}
	r := NewReconciler(store, index, nil, ReconcilerConfig{MirrorPageSize: 900})

	more, err := r.reconcileTurn(t.Context())
	require.NoError(t, err)
	assert.True(t, more)
	require.NotEmpty(t, store.calls)
	assert.Equal(t, 500, store.calls[0].limit)
	assert.Equal(t, int64(500), r.Health().Indexed)
	assert.False(t, r.Health().MirrorComplete)
	assert.Nil(t, r.Health().MirrorBacklog,
		"the remaining canonical row count is unknown during a bounded scan")

	_, err = r.reconcileTurn(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(700), r.Health().Indexed)
	assert.True(t, r.Health().MirrorComplete)
	require.NotNil(t, r.Health().MirrorBacklog)
	assert.Zero(t, *r.Health().MirrorBacklog)
}

func TestReconcilerDoesNotRescanHistoryBetweenFillTurns(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(8)}
	embedder := &reconcilerEmbedder{
		space: testSpace("model", 2), batchSize: 1,
	}
	embedder.embed = func(_ context.Context, texts []string) ([][]float32, error) {
		assert.GreaterOrEqual(t, store.callCount(), 1,
			"mirror work must run before the bounded vector turn")
		return [][]float32{{1, 0}}, nil
	}
	r := NewReconciler(store, index, embedder, ReconcilerConfig{MaxFillBatches: 9, MaxFillTime: time.Hour})

	more, err := r.reconcileTurn(t.Context())
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, 4, embedder.callCount(), "a turn must yield after four provider calls")
	assert.Equal(t, int64(4), r.Health().Embedded)
	assert.Equal(t, int64(4), r.Health().EmbeddingBacklog)
	assert.Empty(t, r.Health().ActiveGeneration)

	_, err = r.reconcileTurn(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, store.callCount(),
		"continuing vector backfill must not reread unchanged review history")
	assert.Equal(t, 8, embedder.callCount())
	assert.Equal(t, kitKey(t, embedder.space), r.Health().ActiveGeneration)
	assert.Equal(t, int64(0), r.Health().EmbeddingBacklog)
}

func TestReconcilerKeepsMatchingActiveGenerationAvailableDuringIncrementalFill(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(1)}
	embedder := &reconcilerEmbedder{
		space: testSpace("model", 2), batchSize: 1,
	}
	r := NewReconciler(store, index, embedder, ReconcilerConfig{})

	more, err := r.reconcileTurn(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	key := kitKey(t, embedder.space)
	assert.Equal(t, key, r.Health().ActiveGeneration)

	store.mu.Lock()
	store.sources = makeSearchSources(7)
	store.mu.Unlock()
	r.Wake()
	more, err = r.reconcileTurn(ctx)
	require.NoError(t, err)
	assert.True(t, more)
	health := r.Health()
	assert.Equal(t, "ready", health.VectorState)
	assert.Equal(t, key, health.ActiveGeneration)
	assert.Equal(t, int64(5), health.Embedded)
	assert.Equal(t, int64(2), health.EmbeddingBacklog)
	_, available, err := index.ServingGeneration(ctx, embedder.space)
	require.NoError(t, err)
	assert.True(t, available)

	embedder.space = testSpace("replacement", 2)
	replacement := kitKey(t, embedder.space)
	more, err = r.reconcileTurn(ctx)
	require.NoError(t, err)
	assert.True(t, more)
	health = r.Health()
	assert.Equal(t, "building", health.VectorState)
	assert.Equal(t, key, health.ActiveGeneration)
	assert.Equal(t, int64(3), health.EmbeddingBacklog)
	_, available, err = index.ServingGeneration(ctx, embedder.space)
	require.NoError(t, err)
	assert.False(t, available)
	assert.Equal(t, replacement, health.Generation)
}

func TestReconcilerBoundsActualProviderCallsForOversizedDocument(t *testing.T) {
	var providerCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer server.Close()
	client, err := NewEmbeddings(embedconfig.Embedder{
		BaseURL: server.URL, Model: "model", Dims: 2, BatchSize: 1,
	}, "", searchdoc.RecipeVersion)
	require.NoError(t, err)
	index := openGenerationTestIndex(t)
	sources := makeSearchSources(1)
	sources[0].Output = strings.Repeat("x", searchChunkRunes+6*(searchChunkRunes-searchChunkOverlap))
	wantProviderCalls := len(vector.Split(searchdoc.Render(sources[0]).Content,
		vector.SplitOptions{MaxRunes: searchChunkRunes, Overlap: searchChunkOverlap}))
	r := NewReconciler(&reconcilerStore{sources: sources}, index, client, ReconcilerConfig{})

	more, err := r.reconcileTurn(t.Context())
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, int64(wantProviderCalls), providerCalls.Load())
	assert.Equal(t, int64(0), r.Health().EmbeddingBacklog)
	assert.Equal(t, kitKey(t, client.Space()), r.Health().ActiveGeneration)
}

func TestReconcilerAttachesFillDeadlineToProviderContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		index := openGenerationTestIndex(t)
		store := &reconcilerStore{sources: makeSearchSources(1)}
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
		embedder.embed = func(ctx context.Context, _ []string) ([][]float32, error) {
			_, ok := ctx.Deadline()
			require.True(t, ok)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		r := NewReconciler(store, index, embedder, ReconcilerConfig{MaxFillTime: 20 * time.Millisecond})

		started := time.Now()
		more, err := r.reconcileTurn(t.Context())
		// Reaching the turn deadline ends the turn without failing it. The
		// turn saved nothing, so its document gets a solo turn next.
		require.NoError(t, err)
		assert.True(more)
		assert.Equal(20*time.Millisecond, time.Since(started))
		r.mu.Lock()
		defer r.mu.Unlock()
		assert.Equal(store.sources[0].ReviewUUID, r.soloDoc)
		assert.Zero(r.failures)
	})
}

// slowEmbedder answers every provider call after delay, or with the context
// error when the call's context ends first.
func slowEmbedder(delay time.Duration) func(context.Context, []string) ([][]float32, error) {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		return out, nil
	}
}

func startReconciler(t *testing.T, r *Reconciler) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestReconcilerEmbedsReviewThatNeedsMoreThanTheTurnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		index := openGenerationTestIndex(t)
		sources := makeSearchSources(20)
		// About 20 chunks: five provider calls of 5s each, beyond the 20s turn.
		sources[0].Output = strings.Repeat("large review body ", 2000)
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 4}
		embedder.embed = slowEmbedder(5 * time.Second)
		r := NewReconciler(&reconcilerStore{sources: sources}, index, embedder, ReconcilerConfig{
			MaxFillTime: 20 * time.Second, SweepInterval: 24 * time.Hour,
		})
		startReconciler(t, r)
		time.Sleep(10 * time.Minute)
		synctest.Wait()

		health := r.Health()
		assert.Equal(int64(20), health.Embedded)
		assert.Zero(health.EmbeddingBacklog)
		assert.Equal("ready", health.VectorState)
		assert.Empty(health.LastError)
		assert.NotEmpty(health.ActiveGeneration)
		// One wasted turn on the large review, then a solo turn finishes it.
		assert.Less(embedder.callCount(), 20)
	})
}

func TestReconcilerTurnDeadlineDoesNotCountAsFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		index := openGenerationTestIndex(t)
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
		// Two 10s documents fit in each 25s turn; the third is cut off.
		embedder.embed = slowEmbedder(10 * time.Second)
		r := NewReconciler(&reconcilerStore{sources: makeSearchSources(60)}, index, embedder, ReconcilerConfig{
			MaxFillTime: 25 * time.Second, SweepInterval: 24 * time.Hour,
		})
		startReconciler(t, r)
		time.Sleep(30 * time.Minute)
		synctest.Wait()

		health := r.Health()
		assert.Equal(int64(60), health.Embedded)
		assert.Equal("ready", health.VectorState)
		assert.Empty(health.LastError)
		r.mu.Lock()
		assert.Zero(r.failures)
		r.mu.Unlock()
	})
}

func TestReconcilerProviderRequestTimeoutIsAProviderFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		index := openGenerationTestIndex(t)
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
		embedder.embed = func(ctx context.Context, _ []string) ([][]float32, error) {
			// The request times out before the turn deadline, but the coverage
			// recount must wait for the sidecar's only connection until after it.
			time.Sleep(29 * time.Second)
			conn, err := index.db.Conn(ctx)
			if err != nil {
				return nil, err
			}
			time.AfterFunc(2*time.Second, func() { assert.NoError(t, conn.Close()) })
			return nil, fmt.Errorf("embedding request failed: %w", context.DeadlineExceeded)
		}
		r := NewReconciler(&reconcilerStore{sources: makeSearchSources(1)}, index, embedder, ReconcilerConfig{})
		_, err := r.reconcileTurn(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		r.recordError(err)
		assert.Equal(t, "provider", r.Health().LastError)
	})
}

type stalledPublisher struct{ *memorySharedVectors }

func (stalledPublisher) PublishSearchVectors(
	ctx context.Context, _ string, _ pgsync.SearchVectorKey, _ []pgsync.SearchVectorChunk,
) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestReconcilerActivatesWhenDeadlineExpiresPublishingLastReview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newSharingDaemon(t, makeSearchSources(1), stalledPublisher{newMemorySharedVectors()})
		more, err := d.reconciler.reconcileTurn(t.Context())
		require.NoError(t, err)
		assert.False(t, more)
		assert.Equal(t, "ready", d.reconciler.Health().VectorState)
		_, active, err := d.index.ActiveGeneration(t.Context())
		require.NoError(t, err)
		assert.True(t, active)
	})
}

func TestReconcilerSoloTurnKeepsInterruptedReviewAfterEarlierArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sources := makeSearchSources(2)
		sources[1].Output = strings.Repeat("large review body ", 2000)
		store := &reconcilerStore{sources: sources[1:]}
		index := openGenerationTestIndex(t)
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 4, embed: slowEmbedder(5 * time.Second)}
		r := NewReconciler(store, index, embedder, ReconcilerConfig{MaxFillTime: 20 * time.Second})
		_, err := r.reconcileTurn(t.Context())
		require.NoError(t, err)
		require.Zero(t, r.Health().Embedded)

		store.sources = sources
		r.WakeJob(sources[0].JobID)
		more, err := r.reconcileTurn(t.Context())
		require.NoError(t, err)
		assert.True(t, more)
		pending, err := index.PendingGeneration(t.Context(), r.Health().Generation, 2)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, sources[0].ReviewUUID, pending[0].Doc)

		more, err = r.reconcileTurn(t.Context())
		require.NoError(t, err)
		assert.False(t, more)
	})
}

func TestReconcilerHonorsRetryAfterAndUsesFixedDefinitiveErrors(t *testing.T) {
	r := NewReconciler(&reconcilerStore{}, nil, nil, ReconcilerConfig{
		MinBackoff: time.Second, MaxBackoff: 5 * time.Minute,
	})

	transient := &embedclient.APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 17 * time.Second}
	assert.Equal(t, 17*time.Second, r.backoffFor(transient))
	definitive := &embedclient.APIError{StatusCode: http.StatusUnauthorized}
	assert.Equal(t, 5*time.Minute, r.backoffFor(definitive))

	r.ObserveEmbeddingResult(definitive)
	r.recordError(definitive)
	health := r.Health()
	assert.Equal(t, "authentication", health.LastError)
	assert.Equal(t, http.StatusUnauthorized, health.LastErrorStatus)
	assert.NotContains(t, fmt.Sprintf("%+v", health), "endpoint")
}

func TestReconcilerWakeDoesNotBypassProviderBackoff(t *testing.T) {
	tests := []struct {
		name   string
		first  error
		config ReconcilerConfig
	}{
		{
			name:   "retry after",
			first:  &embedclient.APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 80 * time.Millisecond},
			config: ReconcilerConfig{MinBackoff: time.Millisecond, MaxBackoff: 100 * time.Millisecond},
		},
		{
			name:   "definitive",
			first:  &embedclient.APIError{StatusCode: http.StatusUnauthorized},
			config: ReconcilerConfig{MinBackoff: time.Millisecond, MaxBackoff: 80 * time.Millisecond},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				index := openGenerationTestIndex(t)
				store := &reconcilerStore{sources: makeSearchSources(1)}
				firstCall := make(chan struct{})
				var count atomic.Int64
				embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
				embedder.embed = func(_ context.Context, _ []string) ([][]float32, error) {
					if count.Add(1) == 1 {
						close(firstCall)
						return nil, tt.first
					}
					return [][]float32{{1, 0}}, nil
				}
				tt.config.SweepInterval = time.Hour
				r := NewReconciler(store, index, embedder, tt.config)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- r.Run(ctx) }()
				<-firstCall
				for range 10 {
					r.Wake()
				}
				time.Sleep(40 * time.Millisecond)
				synctest.Wait()
				assert.Equal(t, int64(1), count.Load())
				time.Sleep(40 * time.Millisecond)
				synctest.Wait()
				assert.Equal(t, int64(2), count.Load())
				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

func TestReconcilerRequestDeadlineRetriesUntilParentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		index := openGenerationTestIndex(t)
		store := &reconcilerStore{sources: makeSearchSources(1)}
		second := make(chan struct{})
		var calls atomic.Int64
		embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
		embedder.embed = func(_ context.Context, _ []string) ([][]float32, error) {
			if calls.Add(1) == 1 {
				return nil, fmt.Errorf("embedding request failed: %w", context.DeadlineExceeded)
			}
			close(second)
			return [][]float32{{1, 0}}, nil
		}
		r := NewReconciler(store, index, embedder, ReconcilerConfig{
			MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond, SweepInterval: time.Hour,
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		<-second
		assert.Equal(t, int64(2), calls.Load())
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestReconcilerRejectsEmbedderCardinalityMismatchWithoutPanic(t *testing.T) {
	for _, tt := range []struct {
		name    string
		vectors [][]float32
	}{
		{name: "short", vectors: nil},
		{name: "extra", vectors: [][]float32{{1, 0}, {0, 1}}},
		{name: "wrong dimensions", vectors: [][]float32{{1}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			index := openGenerationTestIndex(t)
			embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
			embedder.embed = func(_ context.Context, _ []string) ([][]float32, error) {
				return tt.vectors, nil
			}
			r := NewReconciler(&reconcilerStore{sources: makeSearchSources(1)}, index, embedder, ReconcilerConfig{})
			var reconcileErr error
			assert.NotPanics(t, func() {
				_, reconcileErr = r.reconcileTurn(t.Context())
			})
			require.Error(t, reconcileErr)
			r.recordError(reconcileErr)
			assert.Equal(t, "provider", r.Health().LastError)
		})
	}
}

func TestReconcilerSkipsOnlyTheDocumentWithRejectedInput(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(2)}
	embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 2}
	embedder.embed = func(_ context.Context, texts []string) ([][]float32, error) {
		for _, text := range texts {
			if strings.Contains(text, "review output 1") {
				return nil, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonInputTooLong}
			}
		}
		result := make([][]float32, len(texts))
		for i := range result {
			result[i] = []float32{1, 0}
		}
		return result, nil
	}
	r := NewReconciler(store, index, embedder, ReconcilerConfig{})

	_, err := r.reconcileTurn(t.Context())
	require.NoError(t, err)
	health := r.Health()
	assert.Equal(t, int64(1), health.Skipped)
	assert.Equal(t, int64(1), health.Embedded)
	assert.Equal(t, int64(0), health.EmbeddingBacklog)
	assert.Equal(t, kitKey(t, embedder.space), health.ActiveGeneration)
	assert.Equal(t, 1, generationVectorCount(t, index, kitKey(t, embedder.space)))
}

func TestReconcilerDoesNotSkipRequestWideOrAuthenticationFailures(t *testing.T) {
	for _, tt := range []struct {
		name    string
		failure *embedclient.APIError
	}{
		{name: "unclassified 400", failure: &embedclient.APIError{StatusCode: http.StatusBadRequest}},
		{name: "invalid request 400", failure: &embedclient.APIError{
			StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonInvalidRequest,
		}},
		{name: "unauthorized", failure: &embedclient.APIError{
			StatusCode: http.StatusUnauthorized, Reason: embedclient.ReasonCredentials,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			index := openGenerationTestIndex(t)
			store := &reconcilerStore{sources: makeSearchSources(1)}
			embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
			embedder.embed = func(_ context.Context, _ []string) ([][]float32, error) {
				return nil, tt.failure
			}
			r := NewReconciler(store, index, embedder, ReconcilerConfig{})

			_, err := r.reconcileTurn(t.Context())
			require.Error(t, err)
			assert.Equal(t, int64(0), r.Health().Skipped)
			assert.Equal(t, int64(1), r.Health().EmbeddingBacklog)
		})
	}
}

func TestReconcilerHealthIsImmutableAndReportsProgressRateETA(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(2)}
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
	r := NewReconciler(store, index, embedder, ReconcilerConfig{Now: func() time.Time { return now }, MaxFillBatches: 1})

	_, err := r.reconcileTurn(t.Context())
	require.NoError(t, err)
	first := r.Health()
	require.NotNil(t, first.MirrorBacklog)
	require.NotNil(t, first.LastSuccessAt)
	require.NotNil(t, first.LastProgressAt)
	require.NotNil(t, first.RatePerSecond)
	require.NotNil(t, first.ETASeconds)
	assert.Equal(t, int64(1), first.Embedded)
	assert.Equal(t, int64(1), first.EmbeddingBacklog)

	*first.LastSuccessAt = time.Time{}
	*first.RatePerSecond = 999
	*first.MirrorBacklog = 999
	second := r.Health()
	assert.Equal(t, now, *second.LastSuccessAt)
	assert.NotEqual(t, float64(999), *second.RatePerSecond)
	assert.Zero(t, *second.MirrorBacklog)
}

func TestReconcilerCancellationInterruptsProviderCall(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{sources: makeSearchSources(1)}
	started := make(chan struct{})
	embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
	embedder.embed = func(ctx context.Context, _ []string) ([][]float32, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r := NewReconciler(store, index, embedder, ReconcilerConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	<-started
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestReconcilerMirrorFailureLeavesFixedHealthCategory(t *testing.T) {
	index := openGenerationTestIndex(t)
	store := &reconcilerStore{err: errors.New("canonical output should not be retained")}
	r := NewReconciler(store, index, nil, ReconcilerConfig{})
	_, err := r.reconcileTurn(t.Context())
	require.Error(t, err)
	r.recordError(err)
	assert.Equal(t, "mirror", r.Health().LastError)
}

func TestReconcilerErrorsPreserveMatchingActiveGeneration(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	sources := makeSearchSources(1)
	doc := searchdoc.Render(sources[0])
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	embedder := &reconcilerEmbedder{space: testSpace("model", 2), batchSize: 1}
	key, err := index.ResolveGeneration(ctx, embedder.space)
	require.NoError(t, err)
	pending, err := index.PendingGeneration(ctx, key, 1)
	require.NoError(t, err)
	require.NoError(t, index.SaveGenerationVectors(ctx, key, pending[0],
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}))
	require.NoError(t, index.ActivateGeneration(ctx, key))

	r := NewReconciler(&reconcilerStore{err: errors.New("canonical read unavailable")}, index, embedder, ReconcilerConfig{})
	_, err = r.reconcileTurn(ctx)
	require.Error(t, err)
	r.recordError(err)
	health := r.Health()
	assert.Equal(t, "mirror", health.LastError)
	assert.Equal(t, key, health.ActiveGeneration)
	assert.Equal(t, "ready", health.VectorState)
}

func TestReconcilerErrorsPreserveDifferentActiveGenerationIdentity(t *testing.T) {
	ctx := t.Context()
	index := openGenerationTestIndex(t)
	sources := makeSearchSources(1)
	doc := searchdoc.Render(sources[0])
	_, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	activeModel := testSpace("active", 2)
	seedActiveGeneration(t, index, activeModel, map[string][]vector.ChunkVector{
		doc.DocKey: {{ChunkIndex: 0, Vector: vector.Vector{1, 0}}},
	})
	replacement := &reconcilerEmbedder{
		space: testSpace("replacement", 2), batchSize: 1,
	}
	r := NewReconciler(
		&reconcilerStore{err: errors.New("canonical read unavailable")},
		index,
		replacement,
		ReconcilerConfig{},
	)

	_, err = r.reconcileTurn(ctx)
	require.Error(t, err)
	r.recordError(err)
	health := r.Health()
	assert.Equal(t, "error", health.VectorState)
	assert.Equal(t, kitKey(t, replacement.space), health.Generation)
	assert.Equal(t, kitKey(t, activeModel), health.ActiveGeneration)
}

func makeSearchSources(count int) []storage.SearchReviewSource {
	result := make([]storage.SearchReviewSource, count)
	for i := range result {
		id := int64(i + 1)
		result[i] = storage.SearchReviewSource{
			ReviewID: id, JobID: 1000 + id, RepoID: 7,
			ReviewUUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", id),
			JobUUID:    fmt.Sprintf("10000000-0000-4000-8000-%012d", id),
			RepoName:   "example/repo", GitRef: "HEAD", ReviewType: "review",
			Output: fmt.Sprintf("review output %d", id),
		}
	}
	return result
}

func kitKey(t *testing.T, space embedmodel.Descriptor) string {
	t.Helper()
	generation, err := space.Generation()
	require.NoError(t, err)
	return generation.Fingerprint()
}

func TestReconcilerFillsGenerationStoredByEarlierReleaseInPlace(t *testing.T) {
	ctx := t.Context()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer server.Close()
	settings := embedconfig.Embedder{
		BaseURL: server.URL, Model: "model", Dims: 2, BatchSize: 1,
	}
	client, err := NewEmbeddings(settings, "", searchdoc.RecipeVersion)
	require.NoError(t, err)

	index := openGenerationTestIndex(t)
	sources := makeSearchSources(2)
	first := searchdoc.Render(sources[0])
	_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{first}, nil)
	require.NoError(t, err)
	legacy := vector.Generation{Model: settings.Model, Dimensions: settings.Dims, Params: map[string]string{
		"endpoint": server.URL, "input_type_mode": "none", "recipe": strconv.Itoa(searchdoc.RecipeVersion),
	}}
	key := legacy.Fingerprint()
	require.NoError(t, index.vectors.EnsureGeneration(ctx, key, legacy, sqlitevec.StateBuilding))
	pending, err := index.PendingGeneration(ctx, key, 1)
	require.NoError(t, err)
	require.NoError(t, index.SaveGenerationVectors(ctx, key, pending[0],
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}))
	require.NoError(t, index.ActivateGeneration(ctx, key))

	store := &reconcilerStore{sources: sources[:1]}
	r := NewReconciler(store, index, client, ReconcilerConfig{})
	more, err := r.reconcileTurn(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Zero(t, requests.Load(), "an already embedded corpus is not re-embedded")
	assert.Equal(t, key, r.Health().ActiveGeneration)
	assert.Equal(t, "ready", r.Health().VectorState)

	store.mu.Lock()
	store.sources = sources
	store.mu.Unlock()
	r.WakeJob(sources[1].JobID)
	more, err = r.reconcileTurn(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, int64(1), requests.Load(), "only the new review is embedded")
	counts, err := index.GenerationCounts(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, GenerationCounts{Embedded: 2}, counts)
	generations, err := index.vectors.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, generations, 1)
	assert.Equal(t, key, generations[0].Key)
}

func (s *reconcilerStore) SearchChangesHead(context.Context) (int64, error) { return 0, nil }
func (s *reconcilerStore) ListSearchChanges(context.Context, int) ([]int64, int64, error) {
	return nil, 0, nil
}
func (s *reconcilerStore) DeleteSearchChanges(context.Context, int64) error { return nil }
