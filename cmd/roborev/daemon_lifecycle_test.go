package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestGetDaemonEndpointAvoidsDefaultDaemonPortInTests(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	if !isGoTestBinaryPath(exe) {
		t.Skipf("expected go test binary path, got %q", exe)
	}

	origServerAddr := serverAddr
	origParsed := parsedServerEndpoint
	origGetAnyRunningDaemon := getAnyRunningDaemon
	serverAddr = ""
	parsedServerEndpoint = nil
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		serverAddr = origServerAddr
		parsedServerEndpoint = origParsed
		getAnyRunningDaemon = origGetAnyRunningDaemon
	})

	got := getDaemonEndpoint()
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "127.0.0.1:1", got.Address)
}

func TestGetDaemonEndpointIgnoresCachedDefaultFromEmptyServerFlagInTests(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	if !isGoTestBinaryPath(exe) {
		t.Skipf("expected go test binary path, got %q", exe)
	}

	origServerAddr := serverAddr
	origParsed := parsedServerEndpoint
	origGetAnyRunningDaemon := getAnyRunningDaemon
	serverAddr = ""
	parsedServerEndpoint = nil
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		serverAddr = origServerAddr
		parsedServerEndpoint = origParsed
		getAnyRunningDaemon = origGetAnyRunningDaemon
	})

	require.NoError(t, validateServerFlag())

	got := getDaemonEndpoint()
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "127.0.0.1:1", got.Address)
}

func TestEnsureDaemonHandlesVersionProbe(t *testing.T) {
	for _, tc := range []struct {
		name          string
		probeErr      error
		accessDenied  bool
		managed       bool
		hook          bool
		statusTimeout bool
		running       int64
		wantStarts    int
	}{
		{name: "ordinary command", running: 1, wantStarts: 1},
		{name: "busy hook", hook: true, running: 1},
		{name: "idle hook", hook: true, wantStarts: 1},
		{name: "hook, status unreadable", hook: true, statusTimeout: true},
		{name: "probe access denied", probeErr: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EPERM}, accessDenied: true},
		{name: "live unresponsive managed daemon", probeErr: errors.New("probe timed out"), managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDaemonSelection(t)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
			var service *daemonService
			if tc.managed {
				stubServiceRecovery(t)
				service = ownedDaemonService(t)
			}
			oldDiscovery, oldStatus, oldOut := getAnyRunningDaemonForStart, fetchStatusForEnsure, lifecycleOut
			t.Cleanup(func() {
				getAnyRunningDaemonForStart, fetchStatusForEnsure, lifecycleOut = oldDiscovery, oldStatus, oldOut
			})
			var out bytes.Buffer
			lifecycleOut = &out
			current := &daemon.RuntimeInfo{PID: os.Getpid(), Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return current, nil }
			getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return current, nil }
			probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
				if tc.probeErr != nil {
					return nil, tc.probeErr
				}
				return &daemon.PingInfo{OK: true, Service: "roborev", Version: "v-other-daemon"}, nil
			}
			starts := 0
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
				assert.Equal(t, current.PID, pid)
				return service, nil
			}
			startDaemonForEnsure = func() error { starts++; return nil }
			reads := 0
			fetchStatusForEnsure = func(ctx context.Context, _ daemon.DaemonEndpoint) (*generated.DaemonStatus, error) {
				reads++
				if tc.statusTimeout {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &generated.DaemonStatus{RunningJobs: tc.running}, nil
			}
			var err error
			if tc.statusTimeout {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					err = ensureDaemonForHook()
					assert.Equal(t, 2*time.Second, time.Since(start))
				})
			} else if tc.hook {
				err = ensureDaemonForHook()
			} else {
				err = ensureDaemon()
			}
			if tc.managed {
				var managed *managedRecoveryError
				require.ErrorAs(t, err, &managed)
				var exit *exitError
				require.ErrorAs(t, err, &exit)
				assert.Empty(t, exit.hint)
				assert.Equal(t, 1, exit.code)
				assert.Equal(t, "daemon_unreachable", exit.kind)
				assert.Zero(t, starts)
			} else if tc.accessDenied {
				require.True(t, daemon.IsDaemonAccessError(err))
				assert.Zero(t, starts)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantStarts, starts)
				if tc.hook {
					assert.Equal(t, 1, reads)
				} else {
					assert.Zero(t, reads)
				}
				if tc.hook && tc.running > 0 {
					assert.Equal(t, "Daemon upgrade deferred; reviews are running. Run roborev daemon restart to upgrade now.\n", out.String())
				} else {
					assert.NotContains(t, out.String(), "Daemon upgrade deferred")
				}
			}
		})
	}
}

func TestStartDaemonUsesAlternateAwareDiscoveryInsideStartLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are not supported on Windows")
	}
	testenv.SetDataDir(t)

	primary := daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}
	alternate := daemon.DaemonEndpoint{
		Network: "unix",
		Address: filepath.Join(t.TempDir(), "daemon.sock"),
	}
	require.NoError(t, daemon.WriteRuntime(primary, &alternate, version.Version, nil))

	origGet := getAnyRunningDaemonForStart
	getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{
			PID:     os.Getpid(),
			Network: alternate.Network,
			Address: alternate.Address,
			Version: version.Version,
		}, nil
	}
	t.Cleanup(func() { getAnyRunningDaemonForStart = origGet })

	require.NoError(t, startDaemon())
}

func TestStartDaemonDoesNotSpawnAfterAccessDeniedDiscoveryInsideStartLock(t *testing.T) {
	testenv.SetDataDir(t)

	origGet := getAnyRunningDaemonForStart
	origStart := startDaemonDetached
	spawnCalls := 0
	getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
		return nil, daemon.ErrDaemonAccessDenied
	}
	startDaemonDetached = func(context.Context, detachedDaemonOptions) error {
		spawnCalls++
		return nil
	}
	t.Cleanup(func() {
		getAnyRunningDaemonForStart = origGet
		startDaemonDetached = origStart
	})

	err := startDaemon()
	require.ErrorIs(t, err, daemon.ErrDaemonAccessDenied)
	assert.Zero(t, spawnCalls)
}

func TestStartDaemonUsesAlternateAwareDiscoveryWhileWaiting(t *testing.T) {
	testenv.SetDataDir(t)

	origGet := getAnyRunningDaemonForStart
	origStart := startDaemonDetached
	discoveryCalls := 0
	spawnCalls := 0
	getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
		discoveryCalls++
		if discoveryCalls <= 2 {
			return nil, os.ErrNotExist
		}
		return &daemon.RuntimeInfo{
			PID:     os.Getpid(),
			Network: "unix",
			Address: filepath.Join(t.TempDir(), "daemon.sock"),
			Version: version.Version,
		}, nil
	}
	startDaemonDetached = func(context.Context, detachedDaemonOptions) error {
		spawnCalls++
		return nil
	}
	t.Cleanup(func() {
		getAnyRunningDaemonForStart = origGet
		startDaemonDetached = origStart
	})

	require.NoError(t, startDaemon())
	assert.Equal(t, 1, spawnCalls)
}

func TestFindDaemonForStartHonorsCanceledContext(t *testing.T) {
	testenv.SetDataDir(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ready, err := findDaemonForStart(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, ready)
}

func TestStartDaemonReportsStartupProgress(t *testing.T) {
	for _, tc := range []struct {
		name        string
		readyAfter  time.Duration
		startupLog  string
		wantMessage string
		wantTimeout bool
	}{
		{name: "fast startup", readyAfter: time.Second},
		{
			name: "database initialization", readyAfter: 30 * time.Second,
			startupLog:  "Opening database\nRestoring archived reviews\n",
			wantMessage: "Restoring archived reviews",
		},
		{
			name: "startup failure", readyAfter: 3 * time.Minute,
			startupLog:  "Opening database\nError: invalid daemon configuration\n",
			wantMessage: "Error: invalid daemon configuration", wantTimeout: true,
		},
		{name: "timeout without new logs", readyAfter: 3 * time.Minute, wantTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testenv.SetDataDir(t)
			logPath := filepath.Join(dataDir, "logs", "daemon.stderr.log")
			require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
			require.NoError(t, os.WriteFile(logPath, []byte("Error: previous startup failure\n"), 0o600))
			origGet, origStart, origOut := getAnyRunningDaemonForStart, startDaemonDetached, lifecycleOut
			t.Cleanup(func() {
				getAnyRunningDaemonForStart, startDaemonDetached, lifecycleOut = origGet, origStart, origOut
			})

			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				var progress bytes.Buffer
				lifecycleOut = &progress
				var readyAt time.Time
				getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
					if readyAt.IsZero() || time.Now().Before(readyAt) {
						return nil, os.ErrNotExist
					}
					return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
				}
				spawnCalls := 0
				startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
					spawnCalls++
					// Database initialization may consume SQLite's 30-second busy
					// wait before the daemon can publish its runtime.
					readyAt = time.Now().Add(tc.readyAfter)
					_, err := io.WriteString(opts.Stderr, tc.startupLog)
					return err
				}

				err := startDaemon()
				if tc.wantTimeout {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Contains(err.Error(), "2m0s")
					assert.Contains(err.Error(), logPath)
					assert.NotContains(err.Error(), "previous startup failure")
					if tc.wantMessage != "" {
						assert.Contains(err.Error(), tc.wantMessage)
					}
				} else {
					require.NoError(t, err)
				}
				assert.Equal(1, spawnCalls)
				if tc.readyAfter == time.Second {
					assert.Empty(progress.String())
				} else {
					assert.Contains(progress.String(), "Still waiting for daemon startup")
					assert.Contains(progress.String(), logPath)
					assert.NotContains(progress.String(), "previous startup failure")
					if tc.wantMessage != "" {
						assert.Contains(progress.String(), tc.wantMessage)
					}
				}
			})
		})
	}
}

func TestDaemonSearchOpensDerivedSidecarWithoutEmbeddingsAndClosesIt(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	search, err := newDaemonSearch(t.Context(), db, dbPath, config.DefaultConfig())
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(filepath.Dir(dbPath), "reviews.search.db"), search.path)
	assert.NoFileExists(t, search.path, "construction must not synchronously open the search sidecar")

	_, err = search.service.Search(t.Context(), searchindex.SearchParams{
		Query: "needle", Mode: searchindex.ModeLexical, Limit: 20,
	})
	var modeErr *searchindex.ModeError
	require.ErrorAs(t, err, &modeErr)
	assert.Equal(t, http.StatusServiceUnavailable, modeErr.Status)
	assert.Equal(t, searchindex.ReasonIndexInitializing, modeErr.Reason)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- search.reconciler.Run(ctx) }()
	// Wall-clock wait: reconciler opens a real SQLite sidecar on disk.
	require.Eventually(t, func() bool { return search.reconciler.Health().MirrorComplete }, 5*time.Second, time.Millisecond)
	assert.FileExists(t, search.path)

	result, err := search.service.Search(t.Context(), searchindex.SearchParams{
		Query: "needle", Mode: searchindex.ModeLexical, Limit: 20,
	})
	require.NoError(t, err)
	assert.Empty(t, result.Hits)
	assert.Equal(t, searchindex.ModeLexical, result.Mode)

	opened := search.reconciler.Index()
	require.NotNil(t, opened)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	require.NoError(t, search.Close())
	assert.Nil(t, search.reconciler.Index())
	_, _, err = opened.ActiveGeneration(t.Context())
	require.Error(t, err)
}

func TestDaemonSearchDoesNotOpenSidecarOnConstructionFailures(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*config.Config)
		wantError string
	}{
		{
			name: "partial config",
			configure: func(cfg *config.Config) {
				cfg.Search.Embeddings = &embedconfig.Embedder{BaseURL: "https://embeddings.example"}
			},
			wantError: "search.embeddings: embed base_url, model, and positive dims",
		},
		{
			name: "invalid embedding client",
			configure: func(cfg *config.Config) {
				cfg.Search.Embeddings = &embedconfig.Embedder{
					BaseURL: "file:///tmp/provider", Model: "model", Dims: 2,
				}
			},
			wantError: "embed endpoint must use http or https",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "reviews")
			db, err := storage.Open(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			originalOpen := openDaemonSearchIndex
			openCalls := 0
			openDaemonSearchIndex = func(ctx context.Context, path string) (*searchindex.Index, error) {
				openCalls++
				return originalOpen(ctx, path)
			}
			t.Cleanup(func() { openDaemonSearchIndex = originalOpen })

			cfg := config.DefaultConfig()
			tc.configure(cfg)
			_, err = newDaemonSearch(t.Context(), db, dbPath, cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Zero(t, openCalls)
		})
	}
}

type fakeDaemonLifecycle struct {
	startErr error
	stopErr  error
	starts   int
	stops    int
}

func (f *fakeDaemonLifecycle) Start(context.Context) error {
	f.starts++
	return f.startErr
}

func (f *fakeDaemonLifecycle) Stop() error {
	f.stops++
	return f.stopErr
}

type fakeSearchCloser struct {
	err   error
	calls int
}

func (f *fakeSearchCloser) Close() error {
	f.calls++
	return f.err
}

func TestRunDaemonWithSearchClosesSidecarOnEveryExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		startErr error
		stopErr  error
		closeErr error
	}{
		{name: "normal shutdown"},
		{name: "startup failure", startErr: errors.New("listen failed")},
		{name: "shutdown failure", stopErr: errors.New("drain failed")},
		{name: "sidecar close failure", closeErr: errors.New("close failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &fakeDaemonLifecycle{startErr: tc.startErr, stopErr: tc.stopErr}
			search := &fakeSearchCloser{err: tc.closeErr}

			err := runDaemonWithSearch(t.Context(), server, search)
			assert.Equal(t, 1, server.starts)
			assert.Equal(t, 1, server.stops)
			assert.Equal(t, 1, search.calls)
			for _, expected := range []error{tc.startErr, tc.stopErr, tc.closeErr} {
				if expected != nil {
					require.ErrorIs(t, err, expected)
				}
			}
		})
	}
}

func TestDaemonSearchMissingCredentialStartsLexical(t *testing.T) {
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(401) }))
	defer provider.Close()
	t.Setenv("ROBOREV_TEST_EMBEDDING_KEY", "")
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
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
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: []byte(`{"schema_version":1,"summary":"needle review","findings":[]}`), Verdict: storage.VerdictPass}))
	cfg := config.DefaultConfig()
	cfg.Search.Embeddings = &embedconfig.Embedder{BaseURL: provider.URL, Model: "test", Dims: 2, APIKey: secretref.Ref{Env: "ROBOREV_TEST_EMBEDDING_KEY"}, TrustPrivateNetwork: true}
	search, err := newDaemonSearch(t.Context(), db, dbPath, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, search.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- search.reconciler.Run(ctx) }()
	require.Eventually(t, func() bool { return search.reconciler.Health().MirrorComplete }, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	health := search.reconciler.Health()
	assert.Equal(t, "missing", health.Credential)
	assert.Equal(t, "env:ROBOREV_TEST_EMBEDDING_KEY", health.CredentialSource)
	result, err := search.service.Search(t.Context(), searchindex.SearchParams{Query: "needle"})
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	assert.Equal(t, job.ID, result.Hits[0].JobID)
	assert.Equal(t, searchindex.ModeLexical, result.Mode)
	assert.True(t, result.Degraded)
	assert.Contains(t, result.DegradedReason, "no embedding API key")
	assert.Contains(t, result.DegradedReason, "ROBOREV_TEST_EMBEDDING_KEY")
	assert.True(t, result.Coverage.EmbeddingsConfigured)
	assert.Equal(t, searchindex.VectorUnavailable, result.Coverage.VectorState)
	for _, mode := range []searchindex.SearchMode{searchindex.ModeSemantic, searchindex.ModeHybrid} {
		_, err = search.service.Search(t.Context(), searchindex.SearchParams{Query: "needle", Mode: mode})
		var modeErr *searchindex.ModeError
		require.ErrorAs(t, err, &modeErr)
		assert.Equal(t, 503, modeErr.Status)
		assert.Equal(t, result.DegradedReason, modeErr.Reason)
	}
	assert.Zero(t, requests.Load())
	assert.NotContains(t, logs.String(), "embedding API key")
}

func TestDaemonSearchCredentialFiles(t *testing.T) {
	for _, tc := range []struct {
		name, contents, credential, reason string
		mode                               os.FileMode
	}{
		{"private", "example-key\n", "ok", "", 0o600},
		{"empty", "\n", "missing", "file is empty", 0o600},
		{"insecure", "example-key", "missing", "trusted permissions", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.name == "insecure" {
				t.Skip("Unix permissions")
			}
			dir := t.TempDir()
			// Secret-file resolution checks parent permissions, independent of umask.
			require.NoError(t, os.Chmod(dir, 0o700))
			path := filepath.Join(dir, "embedding.key")
			file, err := safefileio.CreatePrivateFile(path)
			require.NoError(t, err)
			_, err = file.WriteString(tc.contents)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			if tc.mode != 0o600 {
				require.NoError(t, os.Chmod(path, tc.mode))
			}
			dbPath := filepath.Join(t.TempDir(), "reviews.db")
			db, err := storage.Open(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			cfg := config.DefaultConfig()
			cfg.Search.Embeddings = &embedconfig.Embedder{BaseURL: "https://api.example.test/v1", Model: "test", Dims: 2, APIKey: secretref.Ref{File: path}}
			search, err := newDaemonSearch(t.Context(), db, dbPath, cfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, search.Close()) })
			health := search.reconciler.Health()
			assert.Equal(t, tc.credential, health.Credential)
			assert.Equal(t, "file:"+path, health.CredentialSource)
			if tc.reason != "" {
				assert.Contains(t, health.CredentialReason, tc.reason)
			} else {
				assert.Empty(t, health.CredentialReason)
			}
			assert.NotContains(t, health.CredentialReason, "example-key")
		})
	}
}

func TestStartDaemonChildExitRecovery(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprint(takeover), func(t *testing.T) {
			testenv.SetDataDir(t)
			oldGet, oldStart, oldOut := getAnyRunningDaemonForStart, startDaemonDetached, lifecycleOut
			t.Cleanup(func() { getAnyRunningDaemonForStart, startDaemonDetached, lifecycleOut = oldGet, oldStart, oldOut })
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				lifecycleOut = &output
				var exited atomic.Bool
				failure := errors.New("synthetic child failure")
				getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
					if exited.Load() && takeover {
						return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
					}
					return nil, os.ErrNotExist
				}
				startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
					require.NotNil(t, opts.Exited)
					_, err := io.WriteString(opts.Stderr, "synthetic startup failure\n")
					require.NoError(t, err)
					go func() {
						time.Sleep(time.Second)
						exited.Store(true)
						opts.Exited(failure)
					}()
					return nil
				}
				err := startDaemon()
				if takeover {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, failure)
					assert.Contains(t, err.Error(), "synthetic startup failure")
					assert.Contains(t, err.Error(), "Startup log:")
					var exit *exitError
					require.ErrorAs(t, err, &exit)
					assert.Contains(t, exit.hint, "roborev doctor")
				}
				assert.Empty(t, output.String(), "child exit completes before a progress report")
			})
		})
	}
}

func TestStartDaemonWaitsForDatabaseOwnerAfterChildExit(t *testing.T) {
	testenv.SetDataDir(t)
	owner, err := lockDaemonDatabase(storage.DefaultDBPath())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })

	oldGet, oldStart := getAnyRunningDaemonForStart, startDaemonDetached
	t.Cleanup(func() { getAnyRunningDaemonForStart, startDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		readyAt := time.Now().Add(time.Second)
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if !time.Now().Before(readyAt) {
				return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(errors.New("synthetic duplicate daemon could not acquire database ownership"))
			return nil
		}

		require.NoError(t, startDaemon())
	})
}

func TestStartDaemonWaitsForLogOwnerAfterChildExit(t *testing.T) {
	testenv.SetDataDir(t)
	closeLogs, err := setupDaemonLogging(config.DataDir(), io.Discard, maxDaemonLogBytes)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeLogs()) })

	oldGet, oldStart, oldList := getAnyRunningDaemonForStart, startDaemonDetached, listAllRuntimes
	t.Cleanup(func() {
		getAnyRunningDaemonForStart, startDaemonDetached, listAllRuntimes = oldGet, oldStart, oldList
	})
	synctest.Test(t, func(t *testing.T) {
		readyAt := time.Now().Add(time.Second)
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if !time.Now().Before(readyAt) {
				return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return nil, nil }
		startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(errors.New("synthetic duplicate daemon could not acquire logging ownership"))
			return nil
		}

		require.NoError(t, startDaemon())
		_, err := os.Stat(storage.DefaultDBPath() + ".daemon.lock")
		require.ErrorIs(t, err, os.ErrNotExist, "a held log lock must be checked before probing database ownership")
	})
}

func TestStartDaemonReportsChildExitWithLegacyRuntime(t *testing.T) {
	dataDir := testenv.SetDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "daemon.legacy.json"),
		fmt.Appendf(nil, `{"pid":%d,"addr":"127.0.0.1:7373","version":"0.56.0"}`, os.Getpid()), 0o600))

	oldGet, oldStart := getAnyRunningDaemonForStart, startDaemonDetached
	t.Cleanup(func() {
		getAnyRunningDaemonForStart, startDaemonDetached = oldGet, oldStart
	})
	synctest.Test(t, func(t *testing.T) {
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			return nil, os.ErrNotExist
		}
		failure := errors.New("replacement could not bind the legacy daemon endpoint")
		startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(failure)
			return nil
		}

		require.ErrorIs(t, startDaemon(), failure)
	})
}

func TestStartDaemonExitAfterTransientReady(t *testing.T) {
	testenv.SetDataDir(t)
	oldGet, oldStart := getAnyRunningDaemonForStart, startDaemonDetached
	t.Cleanup(func() { getAnyRunningDaemonForStart, startDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		var options *detachedDaemonOptions
		sawReady := false
		failure := errors.New("synthetic child exited after readiness")
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if options != nil && !sawReady {
				sawReady = true
				options.Exited(failure)
				return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error { options = &opts; return nil }
		err := startDaemon()
		require.ErrorIs(t, err, failure)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestFindDaemonForStartPreservesMissingCredentialError(t *testing.T) {
	oldGet := getAnyRunningDaemonForStart
	t.Cleanup(func() { getAnyRunningDaemonForStart = oldGet })
	failure := fmt.Errorf("%w: %w", daemon.ErrClientConfig, os.ErrNotExist)
	getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return nil, failure }
	ready, err := findDaemonForStart(t.Context())
	assert.Nil(t, ready)
	require.ErrorIs(t, err, daemon.ErrClientConfig)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestStartDaemonTakeoverAfterTransientReady(t *testing.T) {
	testenv.SetDataDir(t)
	oldGet, oldStart := getAnyRunningDaemonForStart, startDaemonDetached
	t.Cleanup(func() { getAnyRunningDaemonForStart, startDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		var options *detachedDaemonOptions
		probes := 0
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if options == nil {
				return nil, os.ErrNotExist
			}
			probes++
			switch probes {
			case 1:
				return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
			case 2:
				options.Exited(errors.New("synthetic losing starter"))
				return nil, os.ErrNotExist
			default:
				return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
			}
		}
		startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error { options = &opts; return nil }
		require.NoError(t, startDaemon())
		assert.Equal(t, 3, probes)
	})
}

func TestDaemonSearchLegacyAPIKeyEnvMissingCredentialStartsLexical(t *testing.T) {
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(401)
	}))
	defer provider.Close()
	t.Setenv("ROBOREV_TEST_LEGACY_EMBEDDING_KEY", "")

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, fmt.Appendf(nil, `[search.embeddings]
base_url = %q
model = "test"
dims = 2
api_key_env = "ROBOREV_TEST_LEGACY_EMBEDDING_KEY"
trust_private_network = true
`, provider.URL), 0o600))

	cfg, err := config.LoadGlobalFrom(cfgPath)
	require.NoError(t, err)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	search, err := newDaemonSearch(t.Context(), db, dbPath, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, search.Close()) })

	health := search.reconciler.Health()
	assert.Equal(t, "missing", health.Credential)
	assert.Equal(t, "env:ROBOREV_TEST_LEGACY_EMBEDDING_KEY", health.CredentialSource)
	assert.Contains(t, health.CredentialReason, `api_key = { env = "ROBOREV_TEST_LEGACY_EMBEDDING_KEY" }`)
	assert.Zero(t, requests.Load())
}

func TestDaemonSearchEmptyLegacyAPIKeyEnvReportsMissing(t *testing.T) {
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(401)
	}))
	defer provider.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, fmt.Appendf(nil, `[search.embeddings]
base_url = %q
model = "test"
dims = 2
api_key_env = ""
trust_private_network = true
`, provider.URL), 0o600))

	cfg, err := config.LoadGlobalFrom(cfgPath)
	require.NoError(t, err)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	search, err := newDaemonSearch(t.Context(), db, dbPath, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, search.Close()) })

	health := search.reconciler.Health()
	assert.Equal(t, "missing", health.Credential)
	assert.Contains(t, health.CredentialReason, `api_key = { env = "NAME" }`)
	assert.Zero(t, requests.Load())
}

func TestLogGlobalConfigDiagnosticsLogsDeprecationsAndUnknownKeys(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
defualt_agent = "codex"

[search.embeddings]
base_url = "https://api.voyageai.com/v1"
model = "voyage-3-lite"
dims = 512
api_key_env = "VOYAGE_API_KEY"
`), 0o600))

	cfg, err := config.LoadGlobalFrom(cfgPath)
	require.NoError(t, err)

	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })

	logGlobalConfigDiagnostics(cfgPath, cfg)
	out := logs.String()
	assert.Contains(t, out, `search.embeddings.api_key_env is deprecated; use api_key = { env = "VOYAGE_API_KEY" }`)
	assert.Contains(t, out, "unknown key(s)")
	assert.Contains(t, out, "defualt_agent")
	assert.NotContains(t, out, "unknown key(s) in "+cfgPath+" are ignored: defualt_agent, search.embeddings.api_key_env")
}
