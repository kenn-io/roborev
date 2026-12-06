package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// safeRecorder wraps httptest.ResponseRecorder with mutex protection for concurrent access
type safeRecorder struct {
	*httptest.ResponseRecorder
	mu sync.Mutex
}

func newSafeRecorder() *safeRecorder {
	return &safeRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (s *safeRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ResponseRecorder.Write(p)
}

func (s *safeRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ResponseRecorder.WriteHeader(code)
}

func (s *safeRecorder) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ResponseRecorder.Flush()
}

func (s *safeRecorder) Header() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ResponseRecorder.Header()
}

func (s *safeRecorder) bodyString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Body.String()
}

func (s *safeRecorder) wasFlushed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Flushed
}

// Call from the bubble root so the subscription settles before inspection.
func waitForSubscriberIncrease(b Broadcaster, initialCount int) bool {
	synctest.Wait()
	return b.SubscriberCount() > initialCount
}

// Call from the bubble root so event writes settle before inspection.
func waitForEvents(w *safeRecorder, minEvents int) bool {
	synctest.Wait()
	return strings.Count(w.bodyString(), "\n") >= minEvents
}

// newTestServer creates a Server with a test DB and default config.
// Returns the server, DB (for seeding/assertions), and temp directory.
// setJobStatus is a test helper to update a job's status.
func setJobStatus(t *testing.T, db *storage.DB, jobID int64, status storage.JobStatus) {
	t.Helper()
	var query string
	switch status {
	case storage.JobStatusRunning:
		query = `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`
	case storage.JobStatusDone:
		query = `UPDATE review_jobs SET status = 'done', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`
	case storage.JobStatusFailed:
		query = `UPDATE review_jobs SET status = 'failed', started_at = datetime('now'), finished_at = datetime('now'), error = 'test error' WHERE id = ?`
	case storage.JobStatusCanceled:
		query = `UPDATE review_jobs SET status = 'canceled', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`
	default:
		require.Condition(t, func() bool {
			return false
		}, "unsupported status in helper: %v", status)
	}
	res, err := db.ExecContext(t.Context(), query, jobID)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "failed to set job status: %v", err)
	}
	if rows, err := res.RowsAffected(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "failed to get rows affected: %v", err)
	} else if rows != 1 {
		require.Condition(t, func() bool {
			return false
		}, "expected 1 row affected when setting job status, got %d", rows)
	}
}

// createTestJob is a helper to reduce boilerplate for creating a test repo, commit, and job.
func createTestJob(t *testing.T, db *storage.DB, dir, gitRef, agent string) *storage.ReviewJob {
	t.Helper()
	repo, err := db.GetOrCreateRepo(dir)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "GetOrCreateRepo failed: %v", err)
	}
	commit, err := db.GetOrCreateCommit(repo.ID, gitRef, "Author", "Subject", time.Now())
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "GetOrCreateCommit failed: %v", err)
	}
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: gitRef, Agent: agent})
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "EnqueueJob failed: %v", err)
	}
	return job
}

func createTestGoalReviewJob(t *testing.T, db *storage.DB, dir string) *storage.ReviewJob {
	t.Helper()
	repo, err := db.GetOrCreateRepo(dir)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:     repo.ID,
		GitRef:     "goal-review-digest",
		Agent:      "test",
		ReviewType: "goal",
		JobType:    storage.JobTypeGoalReview,
	})
	require.NoError(t, err)
	return job
}

func newTestServer(t *testing.T) (*Server, *storage.DB, string) {
	t.Helper()
	db, tmpDir := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	server := newServerWithLogs(db, cfg, "", newTestErrorLog(), newTestActivityLog())
	// Server construction spawns a HookRunner goroutine and worker-pool state. Without
	// teardown, each test that calls newTestServer leaks them; on slow
	// Windows runners the cumulative goroutine / channel work pushes the
	// daemon test package past its 10m timeout. Close() stops the
	// HookRunner, the (empty) worker pool, and any other internal
	// background work.
	t.Cleanup(func() { _ = server.Close() })
	return server, db, tmpDir
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	w := httptest.NewRecorder()
	rt.handler.ServeHTTP(w, req.Clone(req.Context()))
	resp := w.Result()
	resp.Request = req
	return resp, nil
}

// newHandlerAPIClient returns a generated API client wired directly to handler
// in memory so tests exercise the typed HTTP client without allocating loopback
// TCP sockets or exhausting Windows ephemeral ports.
func newHandlerAPIClient(t *testing.T, handler http.Handler) *roborevclient.Client {
	t.Helper()
	api, err := roborevclient.NewWithHTTPClient("http://roborev.test", &http.Client{
		Transport: handlerRoundTripper{handler: handler},
	})
	require.NoError(t, err)
	return api
}

func newTestErrorLog() *ErrorLog {
	return &ErrorLog{
		recent:    make([]ErrorEntry, MaxErrorLogEntries),
		maxRecent: MaxErrorLogEntries,
	}
}

func newTestActivityLog() *ActivityLog {
	return &ActivityLog{
		recent:        make([]ActivityEntry, activityLogCapacity),
		maxRecent:     activityLogCapacity,
		maxSize:       maxActivityLogSize,
		checkInterval: rotateCheckInterval,
	}
}

func setShortRuntimeDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are not supported on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "rr-xdg-*")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o700))
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

func startServerAndWaitForRuntime(t *testing.T, server *Server) (<-chan error, *RuntimeInfo) {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	var startErr error
	ready := false
	select {
	case startErr = <-errCh:
	case <-server.readyCh:
		ready = true
	case <-t.Context().Done():
		require.NoError(t, t.Context().Err(), "context ended before daemon published runtime info")
	}
	require.NoError(t, startErr)
	require.True(t, ready, "daemon exited before publishing runtime info")

	info, err := ReadRuntime()
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), info.PID)
	server.endpointMu.Lock()
	endpointAddr := server.endpoint.Address
	server.endpointMu.Unlock()
	require.Equal(t, endpointAddr, info.Address)
	return errCh, info
}

func stopTestServer(t *testing.T, server *Server, errCh <-chan error) {
	t.Helper()
	require.NoError(t, server.Stop())
	var stopErr error
	// Wall-clock wait: real daemon listener shutdown.
	require.Eventually(t, func() bool {
		select {
		case stopErr = <-errCh:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, stopErr)
}

func TestServerStartRejectsNonLoopbackBindAddr(t *testing.T) {
	tests := []struct {
		name string
		addr string
	}{
		{name: "all interfaces", addr: "0.0.0.0:0"},
		{name: "unspecified host", addr: ":7373"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := testutil.OpenTestDBWithDir(t)
			cfg := config.DefaultConfig()
			cfg.ServerAddr = tt.addr

			server := NewServer(db, cfg, "")
			err := server.Start(t.Context())
			if err == nil {
				require.Condition(t, func() bool {
					return false
				}, "expected start error for %q", tt.addr)
			}
			if !strings.Contains(err.Error(), "loopback host") {
				require.Condition(t, func() bool {
					return false
				}, "unexpected error for %q: %v", tt.addr, err)
			}
		})
	}
}

func TestServerStartRejectsExistingDaemonWithOtherKey(t *testing.T) {
	testenv.SetDataDir(t)
	existing := httptest.NewServer(newAuthTestServer(t, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210").httpServer.Handler)
	defer existing.Close()
	require.NoError(t, WriteRuntime(authEndpoint(t, existing.URL), nil, "test-version", nil))

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	server := NewServer(db, cfg, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	// Ping answers without the other daemon's key, so startup still finds it.
	err := server.Start(t.Context())
	require.ErrorContains(t, err, "daemon already running")
	assert.FileExists(t, RuntimePath())
	assert.Empty(t, server.endpoint.Address)
}

func TestWaitForServerReadySurfacesServeError(t *testing.T) {
	serveErrCh := make(chan error, 1)
	wantErr := errors.New("serve failed")
	serveErrCh <- wantErr

	ready, serveExited, err := waitForServerReady(t.Context(), DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, time.Second, serveErrCh, config.ClientAuth{})
	if ready {
		require.Condition(t, func() bool {
			return false
		}, "expected ready=false when serve exits early")
	}
	if !serveExited {
		require.Condition(t, func() bool {
			return false
		}, "expected serveExited=true when serveErrCh was consumed")
	}
	if !errors.Is(err, wantErr) {
		require.Condition(t, func() bool {
			return false
		}, "expected error %v, got %v", wantErr, err)
	}
}

func TestWaitForServerReadyWaitsForSlowListener(t *testing.T) {
	// A busy host can take longer than the failure budget to answer the first
	// probe. The listener is serving, so startup must keep waiting. This test
	// uses wall-clock time because the probe goes through a real socket.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"service":"roborev"}`))
	}))
	defer server.Close()

	//nolint:kennlint // deadlinetest: the budget bounds refused connections; this listener accepts, so the result does not depend on timing
	ready, serveExited, err := waitForServerReady(t.Context(), authEndpoint(t, server.URL), 50*time.Millisecond, make(chan error), config.ClientAuth{})
	require.NoError(t, err)
	assert.True(t, ready)
	assert.False(t, serveExited)
}

func TestWaitForServerReadyGivesUpWhenNothingListens(t *testing.T) {
	//nolint:kennlint // deadlinetest: nothing listens, so every probe is refused and the budget always expires
	ready, serveExited, err := waitForServerReady(t.Context(), DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, 50*time.Millisecond, make(chan error), config.ClientAuth{})
	require.ErrorContains(t, err, "failed to become ready")
	assert.False(t, ready)
	assert.False(t, serveExited)
}

func TestWaitForServerReadyLeavesServeExitUnreadWhenContextAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	serveErrCh := make(chan error, 1)
	serveErrCh <- http.ErrServerClosed

	ready, serveExited, err := waitForServerReady(ctx, DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, time.Second, serveErrCh, config.ClientAuth{})
	if ready {
		require.Condition(t, func() bool {
			return false
		}, "expected ready=false when startup is canceled")
	}
	if serveExited {
		require.Condition(t, func() bool {
			return false
		}, "expected serveExited=false when waitForServerReady exits before reading serveErrCh")
	}
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "expected nil error, got %v", err)
	}
}

func TestAwaitServeExitOnUnreadyStartupReturnsImmediatelyWhenServeAlreadyExited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serveErrCh := make(chan error)
		done := make(chan error, 1)
		go func() {
			done <- awaitServeExitOnUnreadyStartup(true, serveErrCh)
		}()

		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "serve-exited path did not return")
		}
	})
}

func TestAwaitServeExitOnUnreadyStartupWaitsForServeExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serveErrCh := make(chan error)
		done := make(chan error, 1)
		go func() {
			done <- awaitServeExitOnUnreadyStartup(false, serveErrCh)
		}()

		synctest.Wait()
		require.Empty(t, done)

		serveErrCh <- http.ErrServerClosed
		require.NoError(t, <-done)
	})
}

func TestServerStartReadinessFailureDoesNotLeavePanelSweep(t *testing.T) {
	testenv.SetDataDir(t)

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	server := NewServer(db, cfg, "")
	t.Cleanup(func() { _ = server.Close() })

	server.httpServer.Handler = http.NotFoundHandler()

	err := server.Start(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to become ready")

	server.sweepMu.Lock()
	sweepCancel := server.sweepCancel
	server.sweepMu.Unlock()
	assert.Nil(t, sweepCancel, "panel sweep must not remain active after startup readiness failure")
}

func TestServerStartReadySignalsAfterRuntimePublication(t *testing.T) {
	t.Run("closes readyCh only after readiness and runtime publication", func(t *testing.T) {
		testenv.SetDataDir(t)
		db, _ := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.Web.Enabled = false
		server := NewServer(db, cfg, "")
		t.Cleanup(func() { require.NoError(t, server.Close()) })

		pingEntered := make(chan struct{})
		allowPing := make(chan struct{})
		var enteredOnce sync.Once
		baseHandler := server.httpServer.Handler
		server.httpServer.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/ping" {
				enteredOnce.Do(func() { close(pingEntered) })
				select {
				case <-allowPing:
				case <-r.Context().Done():
					return
				}
			}
			baseHandler.ServeHTTP(w, r)
		})

		errCh := make(chan error, 1)
		go func() { errCh <- server.Start(t.Context()) }()

		var startErr error
		pingReached := false
		select {
		case <-pingEntered:
			pingReached = true
		case startErr = <-errCh:
		}
		require.NoError(t, startErr)
		require.True(t, pingReached, "server exited before readiness probe")

		// While the readiness probe is blocked, startup has not published runtime
		// metadata and must not signal readiness.
		readyEarly := false
		select {
		case <-server.readyCh:
			readyEarly = true
		default:
		}
		assert.False(t, readyEarly)
		assert.NoFileExists(t, RuntimePath())

		close(allowPing)

		ready := false
		select {
		case <-server.readyCh:
			ready = true
		case startErr = <-errCh:
		}
		require.NoError(t, startErr)
		require.True(t, ready, "server exited before signaling ready")

		info, err := ReadRuntime()
		require.NoError(t, err)
		assert.Equal(t, os.Getpid(), info.PID)
		server.endpointMu.Lock()
		endpointAddr := server.endpoint.Address
		server.endpointMu.Unlock()
		assert.Equal(t, endpointAddr, info.Address)
		assert.Equal(t, WebDisabledReasonConfig, info.WebDisabledReason)

		stopTestServer(t, server, errCh)
	})

	t.Run("leaves readyCh open on startup error", func(t *testing.T) {
		testenv.SetDataDir(t)
		db, _ := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "0.0.0.0:0"
		server := NewServer(db, cfg, "")
		t.Cleanup(func() { require.NoError(t, server.Close()) })

		require.Error(t, server.Start(t.Context()))
		ready := false
		select {
		case <-server.readyCh:
			ready = true
		default:
		}
		assert.False(t, ready)
	})
}

func TestServerStartRefusesLegacyLivePID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux process identities")
	}
	testenv.SetDataDir(t)
	setShortRuntimeDir(t)
	mockIdentifyProcess(t, func(int) processIdentity { return processUnknown })
	rec := kitdaemon.RuntimeRecord{
		PID: os.Getppid(), Network: "tcp", Address: "127.0.0.1:1",
	}
	path, err := runtimeStore().Write(rec)
	require.NoError(t, err)
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	server := NewServer(db, cfg, "")
	t.Cleanup(func() { _ = server.Close() })
	// Bound a regression that starts a real listener instead of refusing.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	require.ErrorContains(t, server.Start(ctx), "daemon process still running")
	assert.FileExists(t, path)
}

func TestServerStartSupportsIPv6LoopbackBindAddr(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback not available: %v", err)
	}
	ln.Close()

	testenv.SetDataDir(t)

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "[::1]:0"
	server := NewServer(db, cfg, "")

	errCh, info := startServerAndWaitForRuntime(t, server)
	host, _, err := net.SplitHostPort(info.Address)
	require.NoError(t, err, "runtime addr %q is invalid", info.Address)
	assert.Equal(t, "::1", host)
	stopTestServer(t, server, errCh)
}

func TestServerServesPrimaryAndAuxiliaryEndpoints(t *testing.T) {
	testenv.SetDataDir(t)
	setShortRuntimeDir(t)

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	server := NewServer(db, cfg, "")
	errCh, info := startServerAndWaitForRuntime(t, server)

	endpoints := info.Endpoints()
	require.Len(t, endpoints, 2)
	assert.Equal(t, "tcp", endpoints[0].Network)
	assert.Equal(t, "unix", endpoints[1].Network)
	for _, endpoint := range endpoints {
		_, err := ProbeDaemon(endpoint, time.Second)
		require.NoError(t, err)
	}
	assert.FileExists(t, endpoints[1].Address)

	stopTestServer(t, server, errCh)
	assert.NoFileExists(t, endpoints[1].Address)
}

func TestServerContinuesWhenAuxiliaryListenerFails(t *testing.T) {
	testenv.SetDataDir(t)
	setShortRuntimeDir(t)

	origListen := listenAuxiliaryEndpointForServer
	listenAuxiliaryEndpointForServer = func(DaemonEndpoint) (net.Listener, *DaemonEndpoint, error) {
		return nil, nil, errors.New("synthetic auxiliary bind failure")
	}
	t.Cleanup(func() { listenAuxiliaryEndpointForServer = origListen })

	origLogOutput := log.Writer()
	var logOutput bytes.Buffer
	log.SetOutput(&logOutput)
	t.Cleanup(func() { log.SetOutput(origLogOutput) })

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	server := NewServer(db, cfg, "")
	errCh, info := startServerAndWaitForRuntime(t, server)

	assert.Len(t, info.Endpoints(), 1)
	_, err := ProbeDaemon(info.Endpoint(), time.Second)
	require.NoError(t, err)
	// SetOutput waits for in-flight log writes and keeps workers from changing the buffer.
	log.SetOutput(origLogOutput)
	assert.Contains(t, logOutput.String(), "auxiliary Unix listener")
	assert.Contains(t, logOutput.String(), "synthetic auxiliary bind failure")

	stopTestServer(t, server, errCh)
}

func TestServerSocketActivationSkipsAuxiliaryListener(t *testing.T) {
	testenv.SetDataDir(t)
	setShortRuntimeDir(t)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	origSystemd := getSystemdListenerForServer
	systemdCalls := 0
	getSystemdListenerForServer = func() (net.Listener, DaemonEndpoint, error) {
		systemdCalls++
		return listener, endpoint, nil
	}
	t.Cleanup(func() { getSystemdListenerForServer = origSystemd })

	origListen := listenAuxiliaryEndpointForServer
	auxiliaryCalls := 0
	listenAuxiliaryEndpointForServer = func(DaemonEndpoint) (net.Listener, *DaemonEndpoint, error) {
		auxiliaryCalls++
		return nil, nil, nil
	}
	t.Cleanup(func() { listenAuxiliaryEndpointForServer = origListen })

	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	startup, err := PrepareStartup(cfg)
	require.NoError(t, err)
	defer startup.Close()
	server := NewServer(db, cfg, "", WithStartup(startup))
	errCh, info := startServerAndWaitForRuntime(t, server)

	assert.Equal(t, endpoint, info.Endpoint())
	assert.Len(t, info.Endpoints(), 1)
	assert.Zero(t, auxiliaryCalls)
	assert.Equal(t, 1, systemdCalls)

	stopTestServer(t, server, errCh)
}

func TestPrepareStartupRetainsTLS(t *testing.T) {
	testenv.SetDataDir(t)
	setShortRuntimeDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.DaemonTLS = newTestPKI(t)
	writeMutualTLSClientConfig(t, "", cfg.DaemonTLS)
	startup, err := PrepareStartup(cfg)
	require.NoError(t, err)
	require.NotNil(t, startup.tlsConfig)
	require.NoError(t, os.Remove(cfg.DaemonTLS.CertFile))
	require.NoError(t, os.Remove(cfg.DaemonTLS.KeyFile))
	db, _ := testutil.OpenTestDBWithDir(t)
	server := NewServer(db, cfg, "", WithStartup(startup))
	errCh, info := startServerAndWaitForRuntime(t, server)
	ping, err := ProbeDaemon(info.Endpoints()[0], time.Second)
	require.NoError(t, err)
	assert.True(t, ping.OK)
	stopTestServer(t, server, errCh)
}

func TestPrepareStartupRejectsInvalidReadinessInputs(t *testing.T) {
	t.Run("invalid TCP port", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:abc"
		_, err := PrepareStartup(cfg)
		require.Error(t, err)
	})
	t.Run("missing client certificate", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.DaemonTLS = newTestPKI(t)
		require.NoError(t, os.Remove(cfg.DaemonTLS.ClientCertFile))
		_, err := PrepareStartup(cfg)
		require.Error(t, err)
	})
	t.Run("socket path is a nonempty directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix sockets are not supported on Windows")
		}
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		path := filepath.Join(dir, "socket")
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "file"), nil, 0o600))
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "unix://" + path
		_, err := PrepareStartup(cfg)
		require.Error(t, err)
	})
}

func TestPrepareStartupWithoutTCPEncryption(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	for _, addr := range []string{"127.0.0.1:0", "unix://" + filepath.Join(dir, "daemon.sock")} {
		t.Run(addr, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.HasPrefix(addr, "unix:") {
				t.Skip("Unix sockets are not supported on Windows")
			}
			cfg := config.DefaultConfig()
			cfg.ServerAddr = addr
			if strings.HasPrefix(addr, "unix:") {
				cfg.DaemonTLS = newTestPKI(t)
			}
			startup, err := PrepareStartup(cfg)
			require.NoError(t, err)
			defer startup.Close()
			assert.Nil(t, startup.tlsConfig)
		})
	}
}

func TestPrepareStartupClosesListenerOnTLSFailure(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	orig := getSystemdListenerForServer
	getSystemdListenerForServer = func() (net.Listener, DaemonEndpoint, error) {
		return listener, DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}, nil
	}
	t.Cleanup(func() { getSystemdListenerForServer = orig })
	cfg := config.DefaultConfig()
	cfg.DaemonTLS = newTestPKI(t)
	require.NoError(t, os.Remove(cfg.DaemonTLS.CertFile))
	_, err = PrepareStartup(cfg)
	require.Error(t, err)
	_, err = listener.Accept()
	assert.ErrorIs(t, err, net.ErrClosed)
}

func TestPrepareStartupCloseReleasesListener(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	orig := getSystemdListenerForServer
	getSystemdListenerForServer = func() (net.Listener, DaemonEndpoint, error) {
		return listener, DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}, nil
	}
	t.Cleanup(func() { getSystemdListenerForServer = orig })
	startup, err := PrepareStartup(config.DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, startup.Close())
	_, err = listener.Accept()
	assert.ErrorIs(t, err, net.ErrClosed)
}

func TestNewServerAllowUnsafeAgents(t *testing.T) {
	boolTrue := true
	boolFalse := false

	t.Run("config nil keeps agent state false", func(t *testing.T) {
		// Save and restore global state
		prev := agent.AllowUnsafeAgents()
		t.Cleanup(func() { agent.SetAllowUnsafeAgents(prev) })

		// Pre-set to true to verify it gets reset
		agent.SetAllowUnsafeAgents(true)

		db, _ := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.AllowUnsafeAgents = nil // not set

		_ = NewServer(db, cfg, "")

		if agent.AllowUnsafeAgents() {
			assert.Condition(t, func() bool {
				return false
			}, "expected AllowUnsafeAgents to be false when config is nil")
		}
	})

	t.Run("config false sets agent state false", func(t *testing.T) {
		prev := agent.AllowUnsafeAgents()
		t.Cleanup(func() { agent.SetAllowUnsafeAgents(prev) })

		// Pre-set to true to verify it gets reset
		agent.SetAllowUnsafeAgents(true)

		db, _ := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.AllowUnsafeAgents = &boolFalse

		_ = NewServer(db, cfg, "")

		if agent.AllowUnsafeAgents() {
			assert.Condition(t, func() bool {
				return false
			}, "expected AllowUnsafeAgents to be false when config is false")
		}
	})

	t.Run("config true sets agent state true", func(t *testing.T) {
		prev := agent.AllowUnsafeAgents()
		t.Cleanup(func() { agent.SetAllowUnsafeAgents(prev) })

		// Pre-set to false to verify it gets set
		agent.SetAllowUnsafeAgents(false)

		db, _ := testutil.OpenTestDBWithDir(t)
		cfg := config.DefaultConfig()
		cfg.AllowUnsafeAgents = &boolTrue

		_ = NewServer(db, cfg, "")

		if !agent.AllowUnsafeAgents() {
			assert.Condition(t, func() bool {
				return false
			}, "expected AllowUnsafeAgents to be true when config is true")
		}
	})
}

// seedRepoWithJobs creates a repo and enqueues a number of jobs with predictable SHAs.
// shaPrefix is used to generate SHAs like "{prefix}sha{a,b,c...}".
func seedRepoWithJobs(t *testing.T, db *storage.DB, repoPath string, jobCount int, shaPrefix string) (*storage.Repo, []*storage.ReviewJob) {
	t.Helper()
	repo, err := db.GetOrCreateRepo(repoPath)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "GetOrCreateRepo failed: %v", err)
	}

	var jobs []*storage.ReviewJob
	for i := range jobCount {
		sha := fmt.Sprintf("%ssha%c", shaPrefix, 'a'+i)
		commit, err := db.GetOrCreateCommit(repo.ID, sha, "Author", "Subject", time.Now())
		if err != nil {
			require.Condition(t, func() bool {
				return false
			}, "GetOrCreateCommit failed: %v", err)
		}
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "test"})
		if err != nil {
			require.Condition(t, func() bool {
				return false
			}, "EnqueueJob failed: %v", err)
		}
		jobs = append(jobs, job)
	}
	return repo, jobs
}

// setJobBranch directly updates a job's branch in the DB (for test setup).
func setJobBranch(t *testing.T, db *storage.DB, jobID int64, branch string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = ? WHERE id = ?", branch, jobID); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "setJobBranch failed: %v", err)
	}
}

func TestGetMachineID(t *testing.T) {
	t.Run("returns database machine ID", func(t *testing.T) {
		server, db, _ := newTestServer(t)

		id1 := server.getMachineID()
		require.NotNil(t, id1, "Expected non-empty machine ID on first call")
		assert.NotEqual(t, uuid.Nil(), *id1)
		want, err := db.GetMachineID()
		require.NoError(t, err)
		assert.Equal(t, want, *id1)
	})

	t.Run("omits nil UUID", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		_, err := db.ExecContext(t.Context(), "UPDATE sync_state SET value = ? WHERE key = ?", uuid.Nil(), storage.SyncStateMachineID)
		require.NoError(t, err)

		assert.Nil(t, server.getMachineID())
	})

	t.Run("returns nil on database error", func(t *testing.T) {
		server, db, _ := newTestServer(t)

		// Close the DB to simulate error condition
		require.NoError(t, db.Close())

		// The uncached lookup fails because the DB is closed.
		id1 := server.getMachineID()
		require.Nil(t, id1, "Expected empty machine ID on error")
	})
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		input string
		want  time.Duration
		err   bool
	}{
		{"7d", 7 * 24 * time.Hour, false},
		{"24h", 24 * time.Hour, false},
		{"2w", 14 * 24 * time.Hour, false},
		{"1d", 24 * time.Hour, false},
		// Error cases
		{"", 0, true},
		{"d", 0, true},
		{"-7d", 0, true},
		{"0d", 0, true},
		{"7m", 0, true},
		{"abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseDuration(tt.input)
			if tt.err {
				if err == nil {
					t.Errorf("parseDuration(%q) expected error, got %v", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Errorf("parseDuration(%q) unexpected error: %v", tt.input, err)
				return
			}
			if got != tt.want {
				t.Errorf("parseDuration(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestServerStop_StopsCIPoller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, db, _ := newTestServer(t)
		cfg := config.DefaultConfig()
		cfg.CI.Enabled = true
		cfg.CI.PollInterval = "1h"
		poller := NewCIPoller(db, NewStaticConfig(cfg), server.Broadcaster())
		require.NoError(t, poller.Start())
		synctest.Wait()
		healthy, _ := poller.HealthCheck()
		assert.True(t, healthy)
		server.SetCIPoller(poller)
		require.NoError(t, server.Stop())
		healthy, msg := poller.HealthCheck()
		assert.False(t, healthy)
		assert.Equal(t, "not running", msg)
	})
}

func TestCostOptionsFromInput(t *testing.T) {
	assert := assert.New(t)

	opts, err := costOptionsFromInput(&GetCostInput{
		Repo:        []string{"/a", "/b"},
		BranchEmpty: "true",
	})
	require.NoError(t, err)
	assert.Equal([]string{"/a", "/b"}, opts.RepoPaths)
	assert.True(opts.BranchEmpty)
	assert.True(opts.Since.IsZero(), "empty since means all-time")

	opts, err = costOptionsFromInput(&GetCostInput{Branch: "main", Since: "7d"})
	require.NoError(t, err)
	assert.Equal("main", opts.Branch)
	assert.False(opts.BranchEmpty)
	assert.False(opts.Since.IsZero())

	_, err = costOptionsFromInput(&GetCostInput{Since: "bogus"})
	assert.Error(err)
}

func TestStripJobPromptsKeepsActiveJobs(t *testing.T) {
	assert := assert.New(t)
	diff := "diff"
	jobs := []storage.ReviewJob{
		{Status: storage.JobStatusQueued, Prompt: "queued prompt"},
		{Status: storage.JobStatusRunning, Prompt: "running prompt"},
		{Status: storage.JobStatusDone, Prompt: "done prompt", DiffContent: &diff},
	}
	stripJobPrompts(jobs)

	assert.Equal("queued prompt", jobs[0].Prompt,
		"queued jobs keep the prompt: it is the only way to see what was asked")
	assert.Equal("running prompt", jobs[1].Prompt,
		"running jobs keep the prompt for the TUI prompt view")
	assert.Empty(jobs[2].Prompt, "terminal jobs are stripped")
	assert.Nil(jobs[2].DiffContent, "diff content is always stripped")
}

func TestServerServesPprof(t *testing.T) {
	assert := assert.New(t)
	server, _, _ := newTestServer(t)

	index := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(index, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil))
	assert.Equal(http.StatusOK, index.Code)

	heap := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(heap, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/heap", nil))
	assert.Equal(http.StatusOK, heap.Code)
}
