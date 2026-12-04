package searchindex

import (
	"cmp"
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"go.kenn.io/kit/vector"

	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/storage"
)

const (
	defaultMirrorPageSize = 500
	defaultMaxFillBatches = 4
	defaultMaxFillTime    = 30 * time.Second
	defaultSweepInterval  = 5 * time.Minute
	defaultMinBackoff     = time.Second
	defaultMaxBackoff     = 5 * time.Minute
	searchChunkRunes      = 2000
	searchChunkOverlap    = 200
)

type searchDocumentStore interface {
	SearchChangesHead(context.Context) (int64, error)
	ListSearchChanges(context.Context, int) ([]int64, int64, error)
	DeleteSearchChanges(context.Context, int64) error
	ListSearchDocuments(context.Context, int64, int) ([]storage.SearchReviewSource, error)
	GetSearchDocumentForJob(context.Context, int64) (*storage.SearchReviewSource, error)
}

// ReconcilerConfig bounds each background reconciliation turn.
type ReconcilerConfig struct {
	CredentialSource string
	CredentialReason string
	// OpenIndex opens the disposable sidecar lazily in the background Run loop
	// when NewReconciler is called with a nil Index.
	OpenIndex      func(context.Context) (*Index, error)
	MirrorPageSize int
	// MaxFillBatches is the maximum number of pending documents kit Fill may
	// start in one turn. Kit completes every started document, including
	// those that span multiple provider calls.
	MaxFillBatches int
	MaxFillTime    time.Duration
	SweepInterval  time.Duration
	MinBackoff     time.Duration
	MaxBackoff     time.Duration
	Now            func() time.Time
}

// Reconciler keeps the disposable search sidecar current with canonical data.
type Reconciler struct {
	store    searchDocumentStore
	index    *Index
	embedder Embedder
	config   ReconcilerConfig
	wake     chan struct{}

	mu                 sync.Mutex
	indexClosed        bool
	health             HealthSnapshot
	mirrorCursor       int64
	fillAfter          *string
	mirrorHead         int64
	mirrorSeen         map[string]struct{}
	mirrorRequested    bool
	changesRequested   bool
	pendingJobs        map[int64]struct{}
	nextSweep          time.Time
	generationStarted  time.Time
	generationBaseline int64
	failures           int
	shared             SharedVectors
	pendingPublish     map[string]struct{}
}

// NewReconciler constructs a bounded, wake-coalescing reconciler.
func NewReconciler(store searchDocumentStore, index *Index, embedder Embedder, config ReconcilerConfig) *Reconciler {
	config = normalizeReconcilerConfig(config)
	state := HealthSnapshot{
		EmbeddingsConfigured: embedder != nil || config.CredentialReason != "",
		CredentialSource:     config.CredentialSource,
		CredentialReason:     config.CredentialReason,
		VectorState:          "unconfigured",
		IndexPending:         index == nil && config.OpenIndex != nil,
	}
	if config.CredentialReason != "" {
		state.Credential = "missing"
		state.VectorState = "error"
	}
	if embedder != nil {
		state.Credential = "ok"
		state.VectorState = "building"
	}
	r := &Reconciler{
		store: store, index: index, embedder: embedder, config: config,
		wake: make(chan struct{}, 1), health: state,
		pendingJobs: make(map[int64]struct{}), mirrorRequested: true,
	}
	if embedder != nil {
		r.embedder = observedEmbedder{Embedder: embedder, observer: r}
	}
	return r
}

func normalizeReconcilerConfig(config ReconcilerConfig) ReconcilerConfig {
	if config.MirrorPageSize <= 0 || config.MirrorPageSize > defaultMirrorPageSize {
		config.MirrorPageSize = defaultMirrorPageSize
	}
	if config.MaxFillBatches <= 0 || config.MaxFillBatches > defaultMaxFillBatches {
		config.MaxFillBatches = defaultMaxFillBatches
	}
	if config.MaxFillTime <= 0 || config.MaxFillTime > defaultMaxFillTime {
		config.MaxFillTime = defaultMaxFillTime
	}
	if config.SweepInterval <= 0 {
		config.SweepInterval = defaultSweepInterval
	}
	if config.MinBackoff <= 0 {
		config.MinBackoff = defaultMinBackoff
	}
	if config.MaxBackoff <= 0 {
		config.MaxBackoff = defaultMaxBackoff
	}
	if config.MaxBackoff < config.MinBackoff {
		config.MaxBackoff = config.MinBackoff
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return config
}

// Wake requests a full reconciliation for changes without a single job target.
func (r *Reconciler) Wake() {
	r.mu.Lock()
	r.mirrorRequested = true
	r.mu.Unlock()
	r.signalWake()
}

// WakeChanges refreshes jobs recorded in the change log for writes without a
// job ID, such as a sync pull.
func (r *Reconciler) WakeChanges() {
	r.mu.Lock()
	r.changesRequested = true
	r.mu.Unlock()
	r.signalWake()
}

// WakeJob refreshes only this job. Repeated requests coalesce, while a request
// arriving during a refresh remains queued for the next turn.
func (r *Reconciler) WakeJob(jobID int64) {
	r.mu.Lock()
	r.pendingJobs[jobID] = struct{}{}
	r.mu.Unlock()
	r.signalWake()
}

func (r *Reconciler) signalWake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Index returns the active sidecar index, or nil while background opening is
// still pending or after CloseIndex has closed it.
func (r *Reconciler) Index() *Index {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.index
}

// CloseIndex marks the reconciler closed and closes its opened sidecar, if any.
// Callers must stop Run before calling CloseIndex.
func (r *Reconciler) CloseIndex() error {
	r.mu.Lock()
	r.indexClosed = true
	index := r.index
	r.index = nil
	r.mu.Unlock()
	if index == nil {
		return nil
	}
	return index.Close()
}

func (r *Reconciler) ensureIndex(ctx context.Context) (*Index, error) {
	r.mu.Lock()
	if r.index != nil {
		index := r.index
		r.mu.Unlock()
		return index, nil
	}
	if r.indexClosed {
		r.mu.Unlock()
		return nil, context.Canceled
	}
	opener := r.config.OpenIndex
	r.mu.Unlock()
	if opener == nil {
		return nil, errors.New("search sidecar is not configured")
	}
	index, err := opener(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.mu.Lock()
			r.health.IndexOpenFailed = true
			r.mu.Unlock()
			if _, permanent := errors.AsType[*CapabilityError](err); permanent {
				log.Printf("Warning: %v; search stays off until the daemon restarts", err)
			} else {
				log.Printf("Warning: %v; retrying", err)
			}
		}
		return nil, err
	}
	r.mu.Lock()
	if r.indexClosed || ctx.Err() != nil {
		r.mu.Unlock()
		_ = index.Close()
		return nil, cmp.Or(ctx.Err(), context.Canceled)
	}
	r.index = index
	r.health.IndexPending = false
	r.health.IndexOpenFailed = false
	r.mu.Unlock()
	if r.embedder != nil {
		r.notePlannedGeneration(ctx)
	}
	return index, nil
}

// Health returns an immutable sanitized snapshot.
func (r *Reconciler) Health() HealthSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneHealth(r.health)
}

// Run reconciles immediately on startup, then on wakes and safety sweeps.
func (r *Reconciler) Run(ctx context.Context) error {
	if r.embedder != nil {
		r.notePlannedGeneration(ctx)
	}
	for {
		more, err := r.reconcileTurn(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.recordError(err)
			if _, permanent := errors.AsType[*CapabilityError](err); permanent {
				// Missing SQLite runtime modules cannot be resolved by retrying.
				<-ctx.Done()
				return ctx.Err()
			}
			delay := r.backoffFor(err)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		r.mu.Lock()
		r.failures = 0
		r.mu.Unlock()
		if more {
			continue
		}
		r.mu.Lock()
		delay := r.nextSweep.Sub(r.config.Now())
		r.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-r.wake:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

func (r *Reconciler) reconcileTurn(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	index, err := r.ensureIndex(ctx)
	if err != nil {
		return false, err
	}
	mirrorMore, err := r.refreshMirror(ctx, index)
	if err != nil {
		return false, err
	}
	if mirrorMore || r.embedder == nil {
		return mirrorMore, nil
	}
	return r.fillGeneration(ctx, index)
}

func (r *Reconciler) refreshMirror(ctx context.Context, index *Index) (bool, error) {
	r.mu.Lock()
	fullScan := r.mirrorSeen != nil || r.mirrorRequested
	sweep := r.changesRequested || !r.config.Now().Before(r.nextSweep)
	if !fullScan && sweep {
		r.changesRequested = false
	}
	r.mu.Unlock()
	if fullScan {
		return r.scanMirrorPage(ctx, index)
	}
	if sweep {
		more, err := r.drainChanges(ctx, index)
		if err != nil {
			r.mu.Lock()
			r.changesRequested = true
			r.mu.Unlock()
		}
		return more, err
	}
	return r.refreshJobs(ctx, index)
}

func (r *Reconciler) scanMirrorPage(ctx context.Context, index *Index) (bool, error) {
	r.mu.Lock()
	if r.mirrorSeen == nil {
		head, err := r.store.SearchChangesHead(ctx)
		if err != nil {
			r.mu.Unlock()
			return false, err
		}
		r.mirrorHead = head
		r.mirrorSeen = make(map[string]struct{})
		r.mirrorRequested = false
	}
	cursor := r.mirrorCursor
	seen := r.mirrorSeen
	r.mu.Unlock()

	sources, err := r.store.ListSearchDocuments(ctx, cursor, r.config.MirrorPageSize)
	if err != nil {
		return false, err
	}
	docs := make([]searchdoc.Document, len(sources))
	for i, source := range sources {
		docs[i] = searchdoc.Render(source)
	}
	if _, err := index.RefreshMirrorPage(ctx, docs, seen); err != nil {
		return false, err
	}
	if len(sources) > 0 {
		cursor = sources[len(sources)-1].ReviewID
	}
	complete := len(sources) < r.config.MirrorPageSize
	if complete {
		if _, err := index.DeleteMissing(ctx, seen); err != nil {
			return false, err
		}
		if err := r.store.DeleteSearchChanges(ctx, r.mirrorHead); err != nil {
			return false, err
		}
	}
	indexed, err := index.mirrorCount(ctx)
	if err != nil {
		return false, err
	}
	now := r.config.Now()
	// Full scans revisit covered reviews, including vectors
	// whose earlier publication failed or preceded canonical sync.
	for _, source := range sources {
		if source.ReviewUUID != "" {
			r.queuePublish(source.ReviewUUID)
		}
	}
	r.mu.Lock()
	r.health.Indexed = indexed
	r.health.MirrorComplete = complete
	if complete {
		r.health.MirrorBacklog = new(int64)
		r.mirrorCursor = 0
		r.mirrorSeen = nil
		r.nextSweep = now.Add(r.config.SweepInterval)
	} else {
		r.health.MirrorBacklog = nil
		r.mirrorCursor = cursor
	}
	r.health.LastSuccessAt = new(now)
	clearNonAuthenticationError(&r.health)
	more := !complete || r.mirrorRequested || r.changesRequested || len(r.pendingJobs) > 0
	r.mu.Unlock()
	return more, nil
}

const mirrorKeysForJobSQL = `SELECT doc_key FROM review_mirror WHERE job_id = ?`

func (r *Reconciler) refreshJobs(ctx context.Context, index *Index) (more bool, err error) {
	r.mu.Lock()
	jobs := make(map[int64]struct{})
	for id := range r.pendingJobs {
		jobs[id] = struct{}{}
		delete(r.pendingJobs, id)
		if len(jobs) == r.config.MirrorPageSize {
			break
		}
	}
	r.mu.Unlock()
	if len(jobs) == 0 {
		return false, nil
	}
	defer func() {
		if err != nil {
			r.mu.Lock()
			for id := range jobs {
				r.pendingJobs[id] = struct{}{}
			}
			r.mu.Unlock()
		}
	}()
	for id := range jobs {
		if err := r.refreshJob(ctx, index, id, false); err != nil {
			return false, err
		}
	}
	indexed, err := index.mirrorCount(ctx)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	r.health.Indexed = indexed
	r.health.LastSuccessAt = new(r.config.Now())
	clearNonAuthenticationError(&r.health)
	more = r.mirrorRequested || r.changesRequested || len(r.pendingJobs) > 0
	r.mu.Unlock()
	return more, nil
}

func (r *Reconciler) fillGeneration(ctx context.Context, index *Index) (bool, error) {
	key, err := index.ResolveGeneration(ctx, r.embedder.Space())
	if err != nil {
		return false, err
	}
	var store vector.Store[string, string] = index.vectors
	var sharing *sharingStore
	if shared := r.sharedVectors(); shared != nil {
		space, err := sharedSpace(r.embedder.Space())
		if err != nil {
			return false, err
		}
		if err := r.publishPending(ctx, index, shared, space, key); err != nil {
			return false, err
		}
		sharing = newSharingStore(store, index, shared, space)
		store = sharing
	}
	counts, err := index.GenerationCounts(ctx, key)
	if err != nil {
		return false, err
	}
	activeInfo, hasActive, err := index.ActiveGeneration(ctx)
	if err != nil {
		return false, err
	}
	activeGeneration := ""
	if hasActive {
		activeGeneration = activeInfo.Key
	}
	r.beginGeneration(key, counts, activeGeneration)
	if counts.Backlog == 0 {
		if err := index.ActivateGeneration(ctx, key); err != nil {
			return false, err
		}
		r.updateGenerationHealth(key, counts, key)
		return false, nil
	}

	fillCtx, cancel := context.WithTimeout(ctx, r.config.MaxFillTime)
	defer cancel()
	r.mu.Lock()
	limiter := &turnLimitedStore{Store: store, remaining: r.config.MaxFillBatches, resume: r.fillAfter}
	r.mu.Unlock()
	_, err = index.Fill(
		fillCtx,
		limiter,
		key,
		encodeDocuments(r.embedder),
		r.embedder.Batch(),
		nil,
	)
	if err == nil {
		r.mu.Lock()
		// An exhausted scan wraps next turn; failed fills retry the same cursor.
		r.fillAfter = limiter.last
		if sharing != nil {
			r.fillAfter = sharing.scanned
		}
		r.mu.Unlock()
	}
	countsAfter, countErr := index.GenerationCounts(ctx, key)
	if countErr == nil {
		counts = countsAfter
		if counts.Backlog == 0 && err == nil {
			if activateErr := index.ActivateGeneration(ctx, key); activateErr != nil {
				return false, activateErr
			}
			activeGeneration = key
		}
		r.updateGenerationHealth(key, counts, activeGeneration)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return counts.Backlog > 0, err
		}
		return counts.Backlog > 0, providerFailure(err)
	}
	return counts.Backlog > 0, nil
}

type turnLimitedStore struct {
	vector.Store[string, string]
	remaining int
	resume    *string
	last      *string
}

func (s *turnLimitedStore) PendingForGeneration(ctx context.Context, gen string, after *string, limit int) ([]vector.Pending[string], error) {
	if s.remaining <= 0 {
		return nil, nil
	}
	if limit > s.remaining {
		limit = s.remaining
	}
	if after == nil {
		after = s.resume
	}
	s.resume = nil // Only the first scan resumes; kit may restart from the top.
	pending, err := s.Store.PendingForGeneration(ctx, gen, after, limit)
	if err != nil {
		return nil, err
	}
	if len(pending) > s.remaining {
		pending = pending[:s.remaining]
	}
	s.remaining -= len(pending)
	if len(pending) > 0 {
		s.last = new(pending[len(pending)-1].Doc)
	}
	return pending, nil
}

type embeddingProviderError struct{ cause error }

func (e *embeddingProviderError) Error() string { return "embedding provider request failed" }
func (e *embeddingProviderError) Unwrap() error { return e.cause }

func providerFailure(err error) error {
	if _, ok := errors.AsType[*embeddingProviderError](err); ok {
		return err
	}
	return &embeddingProviderError{cause: err}
}

func (r *Reconciler) beginGeneration(key string, counts GenerationCounts, activeGeneration string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.health.Generation != key || r.generationStarted.IsZero() {
		r.health.Generation = key
		r.generationStarted = r.config.Now()
		r.generationBaseline = counts.Embedded + counts.Skipped
	}
	setGenerationAvailability(&r.health, key, activeGeneration)
	r.health.Embedded = counts.Embedded
	r.health.Skipped = counts.Skipped
	r.health.EmbeddingBacklog = counts.Backlog
}

func (r *Reconciler) updateGenerationHealth(
	key string, counts GenerationCounts, activeGeneration string,
) {
	now := r.config.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	previousHandled := r.health.Embedded + r.health.Skipped
	handled := counts.Embedded + counts.Skipped
	r.health.Embedded = counts.Embedded
	r.health.Skipped = counts.Skipped
	r.health.EmbeddingBacklog = counts.Backlog
	r.health.Generation = key
	if handled > previousHandled {
		r.health.LastProgressAt = new(now)
	}
	r.health.LastSuccessAt = new(now)
	clearNonAuthenticationError(&r.health)
	elapsed := now.Sub(r.generationStarted).Seconds()
	if elapsed < 1 {
		elapsed = 1
	}
	rate := float64(max(handled-r.generationBaseline, 0)) / elapsed
	r.health.RatePerSecond = &rate
	if rate > 0 && counts.Backlog > 0 {
		eta := int64(math.Ceil(float64(counts.Backlog) / rate))
		r.health.ETASeconds = &eta
	} else {
		r.health.ETASeconds = nil
	}
	setGenerationAvailability(&r.health, key, activeGeneration)
}

func setGenerationAvailability(health *HealthSnapshot, key, activeGeneration string) {
	if activeGeneration == key {
		health.VectorState = "ready"
		health.ActiveGeneration = key
		return
	}
	health.VectorState = "building"
	health.ActiveGeneration = activeGeneration
}

// notePlannedGeneration reports the generation the next fill will target
// before the first fill turn runs, so health can show a pending replacement.
func (r *Reconciler) notePlannedGeneration(ctx context.Context) {
	index := r.Index()
	if index == nil {
		return
	}
	key, _, _, err := index.plannedGeneration(ctx, r.embedder.Space())
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.health.Generation == "" {
		r.health.Generation = key
	}
}

func (r *Reconciler) recordError(err error) {
	category, status := errorCategory(err)
	matchingActive := false
	activeGeneration := ""
	index := r.Index()
	if r.embedder != nil && index != nil {
		r.notePlannedGeneration(context.Background())
		active, hasActive, activeErr := index.ActiveGeneration(context.Background())
		if activeErr == nil && hasActive {
			activeGeneration = active.Key
			matchingActive, activeErr = r.embedder.Space().Matches(active.Fingerprint)
			matchingActive = matchingActive && activeErr == nil
		}
	}
	r.mu.Lock()
	r.failures++
	// Authentication state is written at the provider-call boundary. A delayed
	// reconciliation error must not override a newer successful query.
	if category != "authentication" && r.health.Credential != "rejected" {
		r.health.LastError = category
		r.health.LastErrorStatus = status
	}
	if r.embedder != nil {
		if matchingActive {
			r.health.VectorState = "ready"
			r.health.ActiveGeneration = activeGeneration
		} else {
			r.health.VectorState = "error"
			r.health.ActiveGeneration = activeGeneration
		}
	}
	r.mu.Unlock()
}

func errorCategory(err error) (string, int) {
	if apiErr, ok := embeddingAPIError(err); ok {
		switch apiErr.StatusCode {
		case http.StatusBadRequest:
			return "request", apiErr.StatusCode
		case http.StatusUnauthorized, http.StatusForbidden:
			return "authentication", apiErr.StatusCode
		case http.StatusNotFound:
			return "configuration", apiErr.StatusCode
		case http.StatusTooManyRequests:
			return "rate_limit", apiErr.StatusCode
		default:
			return "provider", apiErr.StatusCode
		}
	}
	if _, ok := errors.AsType[*CapabilityError](err); ok {
		return "capability", 0
	}
	if _, ok := errors.AsType[*embeddingProviderError](err); ok {
		return "provider", 0
	}
	return "mirror", 0
}

func (r *Reconciler) backoffFor(err error) time.Duration {
	if apiErr, ok := embeddingAPIError(err); ok {
		if apiErr.RetryAfter > 0 {
			return apiErr.RetryAfter
		}
		if embeddingDefinitive(apiErr) {
			return r.config.MaxBackoff
		}
	}
	r.mu.Lock()
	failures := max(r.failures, 1)
	r.mu.Unlock()
	delay := r.config.MinBackoff
	for i := 1; i < failures && delay < r.config.MaxBackoff; i++ {
		if delay > r.config.MaxBackoff/2 {
			return r.config.MaxBackoff
		}
		delay *= 2
	}
	return min(delay, r.config.MaxBackoff)
}

func (r *Reconciler) refreshJob(ctx context.Context, index *Index, id int64, publish bool) error {
	source, err := r.store.GetSearchDocumentForJob(ctx, id)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{})
	if source != nil {
		if _, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{searchdoc.Render(*source)}, seen); err != nil {
			return err
		}
	}
	// Remove a deleted review or an old document key after UUID assignment,
	// without treating the rest of the corpus as missing.
	if _, err := index.deleteMissing(ctx, seen, mirrorKeysForJobSQL, id); err != nil {
		return err
	}
	if publish && source != nil && source.ReviewUUID != "" {
		r.queuePublish(source.ReviewUUID)
	}
	return nil
}

func (r *Reconciler) drainChanges(ctx context.Context, index *Index) (bool, error) {
	jobs, through, err := r.store.ListSearchChanges(ctx, r.config.MirrorPageSize)
	if err != nil {
		return false, err
	}
	if through > 0 {
		r.mu.Lock()
		r.changesRequested = true
		r.health.MirrorComplete = false
		r.health.MirrorBacklog = nil
		r.mu.Unlock()
	}
	for _, id := range jobs {
		if err := r.refreshJob(ctx, index, id, true); err != nil {
			return false, err
		}
	}
	// A log row can expand to many jobs, or none, so drain until a page is empty.
	more := through > 0
	if more {
		if err := r.store.DeleteSearchChanges(ctx, through); err != nil {
			return false, err
		}
	}
	if len(jobs) > 0 {
		indexed, err := index.mirrorCount(ctx)
		if err != nil {
			return false, err
		}
		r.mu.Lock()
		r.health.Indexed = indexed
		r.mu.Unlock()
	}
	if !more {
		r.mu.Lock()
		now := r.config.Now()
		r.nextSweep = now.Add(r.config.SweepInterval)
		r.health.MirrorComplete = true
		r.health.MirrorBacklog = new(int64)
		r.health.LastSuccessAt = new(now)
		clearNonAuthenticationError(&r.health)
		more = r.mirrorRequested || r.changesRequested || len(r.pendingJobs) > 0
		r.mu.Unlock()
	}
	return more, nil
}
