package main

import (
	"bufio"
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

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/client/generated"
)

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
			clitest.IsolateDaemonSelection(t)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
			var service *lifecycle.DaemonService
			if tc.managed {
				clitest.StubServiceRecovery(t)
				service = clitest.OwnedDaemonService(t)
			}
			oldDiscovery, oldStatus, oldOut := lifecycle.GetAnyRunningDaemonForStart, lifecycle.FetchStatusForEnsure, cli.LifecycleOut
			t.Cleanup(func() {
				lifecycle.GetAnyRunningDaemonForStart, lifecycle.FetchStatusForEnsure, cli.LifecycleOut = oldDiscovery, oldStatus, oldOut
			})
			var out bytes.Buffer
			cli.LifecycleOut = &out
			current := &daemon.RuntimeInfo{PID: os.Getpid(), Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}
			lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return current, nil }
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return current, nil }
			lifecycle.ProbeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
				if tc.probeErr != nil {
					return nil, tc.probeErr
				}
				return &daemon.PingInfo{OK: true, Service: "roborev", Version: "v-other-daemon"}, nil
			}
			starts := 0
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				assert.Equal(t, current.PID, pid)
				return service, nil
			}
			lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }
			reads := 0
			lifecycle.FetchStatusForEnsure = func(ctx context.Context, _ daemon.DaemonEndpoint) (*generated.DaemonStatus, error) {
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
					err = lifecycle.EnsureDaemonForHook()
					assert.Equal(t, 2*time.Second, time.Since(start))
				})
			} else if tc.hook {
				err = lifecycle.EnsureDaemonForHook()
			} else {
				err = lifecycle.EnsureDaemon()
			}
			if tc.managed {
				var managed *lifecycle.ManagedRecoveryError
				require.ErrorAs(t, err, &managed)
				var exit *cli.ExitError
				require.ErrorAs(t, err, &exit)
				assert.Empty(t, exit.Hint)
				assert.Equal(t, 1, exit.Code)
				assert.Equal(t, "daemon_unreachable", exit.Kind)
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

func TestDaemonSearchOpensDerivedSidecarWithoutEmbeddingsAndClosesIt(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	search, err := newDaemonSearch(t.Context(), db, dbPath, config.DefaultConfig())
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(filepath.Dir(dbPath), "reviews.search.db"), search.path)
	assert.FileExists(t, search.path)

	result, err := search.service.Search(t.Context(), searchindex.SearchParams{
		Query: "needle", Mode: searchindex.ModeLexical, Limit: 20,
	})
	require.NoError(t, err)
	assert.Empty(t, result.Hits)
	assert.Equal(t, searchindex.ModeLexical, result.Mode)

	require.NoError(t, search.Close())
	_, _, err = search.index.ActiveGeneration(t.Context())
	require.Error(t, err)
}

func TestDaemonSearchClosesSidecarOnConstructionFailures(t *testing.T) {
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

			originalClose := closeDaemonSearchIndex
			closeCalls := 0
			closeDaemonSearchIndex = func(index *searchindex.Index) error {
				closeCalls++
				return originalClose(index)
			}
			t.Cleanup(func() { closeDaemonSearchIndex = originalClose })

			cfg := config.DefaultConfig()
			tc.configure(cfg)
			_, err = newDaemonSearch(t.Context(), db, dbPath, cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Equal(t, 1, closeCalls)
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

func TestDaemonSearchLegacyAPIKeyEnvMissingCredentialStartsLexical(t *testing.T) {
	for _, tc := range []struct {
		name, envName, wantSource, wantReason string
	}{
		{"unset variable", "ROBOREV_TEST_LEGACY_EMBEDDING_KEY", "env:ROBOREV_TEST_LEGACY_EMBEDDING_KEY", `api_key = { env = "ROBOREV_TEST_LEGACY_EMBEDDING_KEY" }`},
		{"empty variable name", "", "", `api_key = { env = "NAME" }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(401)
			}))
			defer provider.Close()
			if tc.envName != "" {
				t.Setenv(tc.envName, "")
			}

			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(cfgPath, fmt.Appendf(nil, `[search.embeddings]
base_url = %q
model = "test"
dims = 2
api_key_env = %q
trust_private_network = true
`, provider.URL, tc.envName), 0o600))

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
			if tc.wantSource != "" {
				assert.Equal(t, tc.wantSource, health.CredentialSource)
			}
			assert.Contains(t, health.CredentialReason, tc.wantReason)
			assert.Zero(t, requests.Load())
		})
	}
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

func assertSameDirectory(t *testing.T, expected, actual string) {
	t.Helper()
	wantInfo, err := os.Stat(expected)
	require.NoError(t, err, "stat expected dir %q", expected)
	gotInfo, err := os.Stat(actual)
	require.NoError(t, err, "stat actual dir %q", actual)
	assert.True(t, os.SameFile(wantInfo, gotInfo), "expected directory %q, got %q", expected, actual)
}

func envLookup(env []string, key string) (string, bool) {
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if (runtime.GOOS == "windows" && strings.EqualFold(k, key)) || k == key {
			return v, true
		}
	}
	return "", false
}

func TestStartDaemonSetsNeutralWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	dataDir := filepath.Join(base, "data")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))

	t.Chdir(callerDir)
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	t.Setenv("GIT_DIR", filepath.Join(callerDir, ".git"))

	oldGet, oldStart := lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonDetached
	t.Cleanup(func() { lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonDetached = oldGet, oldStart })

	var captured lifecycle.DetachedDaemonOptions
	spawned := false
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
		if spawned {
			return &daemon.RuntimeInfo{PID: os.Getpid()}, nil
		}
		return nil, os.ErrNotExist
	}
	lifecycle.StartDaemonDetached = func(_ context.Context, opts lifecycle.DetachedDaemonOptions) error {
		captured = opts
		spawned = true
		return nil
	}

	require.NoError(t, lifecycle.StartDaemon())
	assert := assert.New(t)
	assert.True(filepath.IsAbs(captured.Dir), "daemon working dir %q must be absolute", captured.Dir)
	assertSameDirectory(t, dataDir, captured.Dir)
	_, hasGitDir := envLookup(captured.Env, "GIT_DIR")
	assert.False(hasGitDir, "GIT_DIR must be stripped from detached daemon env")
	envDataDir, hasDataDir := envLookup(captured.Env, "ROBOREV_DATA_DIR")
	require.True(t, hasDataDir)
	assertSameDirectory(t, dataDir, envDataDir)
}

func TestStartUpdatedDaemonSetsNeutralWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	dataDir := filepath.Join(base, "data")
	binDir := filepath.Join(base, "bin")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))

	t.Chdir(callerDir)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join("..", "data"))
	t.Setenv("GIT_WORK_TREE", callerDir)

	oldStart := lifecycle.StartDaemonDetached
	t.Cleanup(func() { lifecycle.StartDaemonDetached = oldStart })
	var captured lifecycle.DetachedDaemonOptions
	lifecycle.StartDaemonDetached = func(_ context.Context, opts lifecycle.DetachedDaemonOptions) error {
		captured = opts
		return nil
	}

	_, err := lifecycle.StartUpdatedDaemon(binDir)
	require.NoError(t, err)
	wantExe := filepath.Join(binDir, "roborev")
	if runtime.GOOS == "windows" {
		wantExe += ".exe"
	}
	assert := assert.New(t)
	assert.Equal(wantExe, captured.Executable)
	assert.Equal([]string{"daemon", "run"}, captured.Args)
	assert.True(filepath.IsAbs(captured.Dir), "updated daemon working dir %q must be absolute", captured.Dir)
	assertSameDirectory(t, dataDir, captured.Dir)
	_, hasGitWorkTree := envLookup(captured.Env, "GIT_WORK_TREE")
	assert.False(hasGitWorkTree, "GIT_WORK_TREE must be stripped from updated daemon env")
	envDataDir, hasDataDir := envLookup(captured.Env, "ROBOREV_DATA_DIR")
	require.True(t, hasDataDir)
	assert.True(filepath.IsAbs(envDataDir))
	assertSameDirectory(t, dataDir, envDataDir)
}

func TestStartDetachedDaemonUsesRequestedWorkingDirectory(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	targetDir := filepath.Join(base, "data")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))
	require.NoError(t, os.MkdirAll(targetDir, 0o700))

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	origDir, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(callerDir)

	exited := make(chan error, 1)
	env := append(os.Environ(), "ROBOREV_TEST_DETACHED_CWD_ADDR="+ln.Addr().String())
	err = lifecycle.StartDetachedDaemon(t.Context(), lifecycle.DetachedDaemonOptions{
		Executable: exe,
		Dir:        targetDir,
		Env:        env,
		Exited:     func(err error) { exited <- err },
	})
	require.NoError(t, err)

	// Leave callerDir in the parent so only a leaked cwd handle in the
	// detached child could keep callerDir locked on Windows.
	require.NoError(t, os.Chdir(origDir))

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		accepted <- acceptResult{conn: conn, err: acceptErr}
	}()

	var (
		conn       net.Conn
		connectErr error
		joined     bool
	)
	select {
	case res := <-accepted:
		conn, connectErr = res.conn, res.err
	case exitErr := <-exited:
		joined = true
		connectErr = fmt.Errorf("detached child exited before connecting: %w", exitErr)
	case <-time.After(15 * time.Second):
		connectErr = errors.New("timed out waiting for detached child to connect")
	}
	require.NoError(t, connectErr)
	t.Cleanup(func() {
		_ = conn.Close()
		if !joined {
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
			}
		}
	})

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	childWD := strings.TrimSpace(line)
	assertSameDirectory(t, targetDir, childWD)

	// The detached child is still blocked reading from conn; removing
	// callerDir must succeed even on Windows.
	require.NoError(t, os.Remove(callerDir))
	_, statErr := os.Stat(callerDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	require.NoError(t, conn.Close())
	var waitErr error
	select {
	case waitErr = <-exited:
		joined = true
	case <-time.After(10 * time.Second):
		waitErr = errors.New("timed out waiting for detached child to exit")
	}
	require.NoError(t, waitErr)
}

func TestDaemonRunChangesWorkingDirectoryAndResolvesRelativePaths(t *testing.T) {
	for _, removeCaller := range []bool{true, false} {
		name := "restores caller dir on return"
		if removeCaller {
			name = "allows removing caller dir while running"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			callerDir := filepath.Join(base, "worktree")
			dataDir := filepath.Join(base, "data")
			require.NoError(t, os.MkdirAll(callerDir, 0o755))
			require.NoError(t, os.MkdirAll(dataDir, 0o700))

			t.Chdir(callerDir)

			relDataDir := filepath.Join("..", "data")
			relConfigPath := filepath.Join(relDataDir, "config.toml")
			relDBPath := filepath.Join(relDataDir, "custom.db")
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("max_workers = 1\n"), 0o600))
			t.Setenv("ROBOREV_DATA_DIR", relDataDir)

			stop := errors.New("stop after daemon working directory switch")
			origOpenSearch := openDaemonSearchIndex
			t.Cleanup(func() { openDaemonSearchIndex = origOpenSearch })
			var observedWD string
			var observedDBPath string
			openDaemonSearchIndex = func(_ context.Context, path string) (*searchindex.Index, error) {
				var wdErr error
				observedWD, wdErr = os.Getwd()
				require.NoError(t, wdErr)
				observedDBPath = path
				if removeCaller {
					// On Windows this fails if daemon run still holds callerDir as cwd.
					require.NoError(t, os.Remove(callerDir))
				}
				return nil, stop
			}

			cmd := daemonRunCmd()
			cmd.SetArgs([]string{
				"--db", relDBPath,
				"--config", relConfigPath,
				"--addr", "127.0.0.1:0",
			})
			require.ErrorIs(t, cmd.Execute(), stop)

			assertSameDirectory(t, dataDir, observedWD)
			assert.True(t, filepath.IsAbs(observedDBPath), "search sidecar path %q should come from absolute db path", observedDBPath)
			assert.FileExists(t, filepath.Join(dataDir, "custom.db"))
			if removeCaller {
				_, statErr := os.Stat(callerDir)
				require.ErrorIs(t, statErr, os.ErrNotExist)
			} else {
				afterWD, wdErr := os.Getwd()
				require.NoError(t, wdErr)
				assertSameDirectory(t, callerDir, afterWD)
			}
		})
	}
}

func TestDaemonRunValidatesRelativeConfigPathsFromDataDir(t *testing.T) {
	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	dataDir := filepath.Join(base, "data")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))
	require.NoError(t, os.MkdirAll(dataDir, 0o700))

	t.Chdir(callerDir)
	t.Setenv("ROBOREV_DATA_DIR", dataDir)

	// Place a decoy token file in the caller's directory only; validation must
	// resolve relative config paths from dataDir so startup validation cannot
	// read a different file than runtime and config reloads.
	validToken := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"
	require.NoError(t, os.WriteFile(filepath.Join(callerDir, "web-token"), []byte(validToken), 0o600))
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[web]\nauth_token_file = \"web-token\"\n"), 0o600))

	cmd := daemonRunCmd()
	cmd.SetArgs([]string{
		"--db", filepath.Join(dataDir, "reviews.db"),
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read web auth token file: secretref: file: file is missing")

	// Once the token file exists in dataDir, validation succeeds from the same
	// working directory the running daemon uses.
	require.NoError(t, secretref.WriteFile(filepath.Join(dataDir, "web-token"), strings.TrimSpace(validToken)))
	stop := errors.New("stop after config validation")
	origOpenSearch := openDaemonSearchIndex
	t.Cleanup(func() { openDaemonSearchIndex = origOpenSearch })
	openDaemonSearchIndex = func(context.Context, string) (*searchindex.Index, error) {
		return nil, stop
	}

	cmd = daemonRunCmd()
	cmd.SetArgs([]string{
		"--db", filepath.Join(dataDir, "reviews.db"),
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	})
	require.ErrorIs(t, cmd.Execute(), stop)
}
