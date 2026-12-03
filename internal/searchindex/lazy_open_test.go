package searchindex

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestReconcilerLazyOpenServes503UntilOpenCompletes(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "abc123", Agent: "test"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
		StructuredOutput: []byte(`{"schema_version":1,"summary":"needle review body","findings":[]}`),
		Verdict:          storage.VerdictPass,
	}))

	sidecarPath := PathFor(dbPath)
	openEntered := make(chan struct{})
	releaseOpen := make(chan struct{})
	var openCalls atomic.Int32

	reconciler := NewReconciler(db, nil, nil, ReconcilerConfig{
		OpenIndex: func(openCtx context.Context) (*Index, error) {
			if openCalls.Add(1) == 1 {
				close(openEntered)
			}
			select {
			case <-releaseOpen:
			case <-openCtx.Done():
				return nil, openCtx.Err()
			}
			return Open(openCtx, sidecarPath)
		},
		SweepInterval: time.Hour,
	})
	service := NewService(db, nil, nil, reconciler)

	assert.Zero(openCalls.Load(), "constructing reconciler must not open the sidecar synchronously")

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(runCtx) }()

	// Wait for the background goroutine to reach OpenIndex.
	openedStarted := false
	select {
	case <-openEntered:
		openedStarted = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, openedStarted, "reconciler did not start opening sidecar")

	_, err = service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical})
	var modeErr *ModeError
	require.ErrorAs(t, err, &modeErr)
	assert.Equal(http.StatusServiceUnavailable, modeErr.Status)
	assert.Equal(ReasonIndexInitializing, modeErr.Reason)

	close(releaseOpen)

	// Wall-clock wait: reconciler opens a real SQLite sidecar on disk.
	require.Eventually(t, func() bool {
		return reconciler.Health().MirrorComplete
	}, 5*time.Second, time.Millisecond)

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	assert.Equal(job.ID, result.Hits[0].JobID)

	opened := reconciler.Index()
	require.NotNil(t, opened)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	require.NoError(t, reconciler.CloseIndex(nil))
	assert.Nil(reconciler.Index())
	_, _, err = opened.ActiveGeneration(ctx)
	require.Error(t, err)
}

func TestReconcilerLazyOpenRetriesAfterFailure(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	sidecarPath := PathFor(dbPath)
	var attempts atomic.Int32
	failedOnce := make(chan struct{})
	allowSecond := make(chan struct{})

	reconciler := NewReconciler(db, nil, nil, ReconcilerConfig{
		OpenIndex: func(openCtx context.Context) (*Index, error) {
			if attempts.Add(1) == 1 {
				close(failedOnce)
				return nil, errors.New("sidecar temporarily unavailable")
			}
			select {
			case <-allowSecond:
			case <-openCtx.Done():
				return nil, openCtx.Err()
			}
			return Open(openCtx, sidecarPath)
		},
		MinBackoff:    time.Millisecond,
		MaxBackoff:    time.Millisecond,
		SweepInterval: time.Hour,
	})
	service := NewService(db, nil, nil, reconciler)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(runCtx) }()

	// Wait for the first open failure to be recorded.
	firstFailed := false
	select {
	case <-failedOnce:
		firstFailed = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, firstFailed, "reconciler did not attempt initial open")
	// Wall-clock wait: reconciler records open error in its background goroutine.
	require.Eventually(t, func() bool {
		return reconciler.Health().LastError != ""
	}, 5*time.Second, time.Millisecond)

	_, err = service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical})
	var modeErr *ModeError
	require.ErrorAs(t, err, &modeErr)
	assert.Equal(http.StatusServiceUnavailable, modeErr.Status)
	assert.Equal(ReasonIndexUnavailable, modeErr.Reason)

	close(allowSecond)
	// Wall-clock wait: retry opens a real SQLite sidecar on disk.
	require.Eventually(t, func() bool {
		return reconciler.Health().MirrorComplete
	}, 5*time.Second, time.Millisecond)

	result, err := service.Search(ctx, SearchParams{Query: "needle", Mode: ModeLexical})
	require.NoError(t, err)
	assert.Empty(result.Hits)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, reconciler.CloseIndex(nil))
}

func TestReconcilerLazyOpenLogsErrorsAndStopsOnCapabilityError(t *testing.T) {
	assert := assert.New(t)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	var logBuf lockedBuffer
	prevWriter := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevWriter) })

	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		reconciler := NewReconciler(db, nil, nil, ReconcilerConfig{
			OpenIndex: func(context.Context) (*Index, error) {
				if attempts.Add(1) == 1 {
					return nil, errors.New("transient sidecar open failure")
				}
				return nil, &CapabilityError{Module: "fts5", Err: errors.New("no such module: fts5")}
			},
			MinBackoff:    time.Second,
			MaxBackoff:    time.Second,
			SweepInterval: time.Hour,
		})
		service := NewService(db, nil, nil, reconciler)

		runCtx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(runCtx) }()

		synctest.Wait()
		assert.Equal(int32(1), attempts.Load())
		assert.Contains(logBuf.String(), "transient sidecar open failure")
		assert.Equal("mirror", reconciler.Health().LastError)

		// Advance virtual time past backoff to trigger the permanent capability error.
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(int32(2), attempts.Load())
		assert.Equal("capability", reconciler.Health().LastError)
		assert.Contains(logBuf.String(), "fts5")

		// Capability errors must stop retrying instead of looping forever.
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		assert.Equal(int32(2), attempts.Load())

		_, err := service.Search(runCtx, SearchParams{Query: "needle", Mode: ModeLexical})
		var modeErr *ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(http.StatusServiceUnavailable, modeErr.Status)
		assert.Equal(ReasonIndexUnavailable, modeErr.Reason)

		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}
