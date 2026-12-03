package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
)

func TestServerStartDoesNotBlockOnWorktreeCleanupOrSearchOpen(t *testing.T) {
	assert := assert.New(t)
	testenv.SetDataDir(t)

	staleDir := filepath.Join(ciWorktreeParentDir(), "sample-repo", ciWorktreePrefix+"42-stale")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))

	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	origRemove := removeStaleCIWorktreeFn
	removeStaleCIWorktreeFn = func(ctx context.Context, dir string) error {
		assert.Equal(staleDir, dir)
		close(cleanupStarted)
		select {
		case <-releaseCleanup:
			return os.RemoveAll(dir)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() { removeStaleCIWorktreeFn = origRemove })

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	searchOpenStarted := make(chan struct{})
	releaseSearchOpen := make(chan struct{})
	reconciler := searchindex.NewReconciler(db, nil, nil, searchindex.ReconcilerConfig{
		OpenIndex: func(ctx context.Context) (*searchindex.Index, error) {
			close(searchOpenStarted)
			select {
			case <-releaseSearchOpen:
				return searchindex.Open(ctx, searchindex.PathFor(dbPath))
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		SweepInterval: time.Hour,
	})
	searchService := searchindex.NewService(db, nil, nil, reconciler)
	t.Cleanup(func() { require.NoError(t, reconciler.CloseIndex(nil)) })

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	server := NewServer(db, cfg, "", WithSearch(searchService, reconciler))

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	// Server must publish runtime and signal ready while both stale CI worktree
	// cleanup and search sidecar opening remain blocked.
	var startErr error
	ready := false
	select {
	case <-server.readyCh:
		ready = true
	case startErr = <-errCh:
	case <-time.After(5 * time.Second):
	}
	require.NoError(t, startErr)
	require.True(t, ready, "server startup blocked on background work")

	info, err := ReadRuntime()
	require.NoError(t, err)
	assert.Equal(os.Getpid(), info.PID)

	// Both background tasks must have started after readiness without blocking it.
	cleanupBegan := false
	select {
	case <-cleanupStarted:
		cleanupBegan = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, cleanupBegan, "stale CI worktree cleanup did not start")

	searchBegan := false
	select {
	case <-searchOpenStarted:
		searchBegan = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, searchBegan, "search sidecar open did not start")

	// Health reports ready while background search open and worktree cleanup run.
	healthResp := executeHealthCheck(t.Context(), server, http.MethodGet)
	require.Equal(t, http.StatusOK, healthResp.Code)
	health := decodeHealthStatus(t, healthResp)
	assert.True(health.Ready)

	// Search returns 503 while the sidecar is still initializing.
	ep := DaemonEndpoint{Network: info.Network, Address: info.Address}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/search?q=needle", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(5 * time.Second).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(http.StatusServiceUnavailable, resp.StatusCode)
	var problem map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(searchindex.ReasonIndexInitializing, problem["detail"])

	// Stop cancels both blocked background tasks and returns cleanly.
	stopTestServer(t, server, errCh)
}

func TestHealthReadyNotBlockedByInitialCIPollOrDisconnectedSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.DefaultAgent = "test"
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
		h.Poller.repoResolver.canonicalRepoFn = nil

		releasePoll := make(chan struct{})
		h.Poller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
			select {
			case <-releasePoll:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())

		syncWorker := storage.NewSyncWorker(h.DB, config.SyncConfig{
			Enabled:        true,
			Interval:       "1h",
			ConnectTimeout: "1s",
		})
		server.SetSyncWorker(syncWorker)
		server.SetCIPoller(h.Poller)
		require.NoError(t, h.Poller.Start())
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		synctest.Wait()

		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Ready, "initial CI poll and unconnected sync must not mark daemon unready")
		assert.False(health.Healthy, "health still reflects pending initial poll and unconnected sync")
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: false, Message: "waiting for initial poll",
		})
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "sync", Healthy: false, Message: "not running",
		})

		close(releasePoll)
		synctest.Wait()

		health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Ready)
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: true, Message: "running",
		})
	})
}

func TestCIPollerStartDoesNotBlockOnStartupAttemptRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Poller.repoResolver.canonicalRepoFn = nil

		pollStarted := make(chan struct{})
		releasePoll := make(chan struct{})
		h.Poller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
			close(pollStarted)
			select {
			case <-releasePoll:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// Seed a deferred transient attempt in the future so startup repair wakes it.
		nowStr := time.Now().UTC().Format(time.RFC3339)
		_, err := h.DB.ExecContext(t.Context(), `
			INSERT INTO ci_pr_review_attempts
				(github_repo, pr_number, head_sha, attempt, state, last_error_class, first_attempt_at, next_attempt_at, updated_at)
			VALUES ('acme/api', 9, 'sha9', 1, 'deferred', 'transient', ?, ?, ?)
		`, nowStr, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), nowStr)
		require.NoError(t, err)

		require.NoError(t, h.Poller.Start())
		t.Cleanup(h.Poller.Stop)

		<-pollStarted
		attempt, err := h.DB.GetReviewAttempt("acme/api", 9, "sha9")
		require.NoError(t, err)
		require.NotNil(t, attempt)
		require.NotNil(t, attempt.NextAttemptAt)
		assert.False(t, attempt.NextAttemptAt.After(time.Now().UTC()),
			"run goroutine must wake deferred transient attempts before the initial poll")

		close(releasePoll)
		synctest.Wait()
	})
}
