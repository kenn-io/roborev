package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/daemonlog"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/version"
)

func TestGetDaemonEndpointIgnoresCachedDefaultFromEmptyServerFlagInTests(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	if !procutil.IsGoTestBinaryPath(exe) {
		t.Skipf("expected go test binary path, got %q", exe)
	}

	origServerAddr := ServerAddr
	origParsed := ParsedServerEndpoint
	origGetAnyRunningDaemon := GetAnyRunningDaemon
	ServerAddr = ""
	ParsedServerEndpoint = nil
	GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		ServerAddr = origServerAddr
		ParsedServerEndpoint = origParsed
		GetAnyRunningDaemon = origGetAnyRunningDaemon
	})

	require.NoError(t, ValidateServerFlag())

	got := GetDaemonEndpoint()
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "127.0.0.1:1", got.Address)
}

func TestStartDaemonUsesAlternateAwareDiscoveryInsideStartLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are not supported on Windows")
	}
	testenv.SetDataDir(t)

	primary := daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}
	alternate := daemonapi.DaemonEndpoint{
		Network: "unix",
		Address: filepath.Join(t.TempDir(), "daemon.sock"),
	}
	require.NoError(t, daemonapi.WriteRuntime(primary, &alternate, version.Version, nil))

	origGet := GetAnyRunningDaemonForStart
	GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
		return &daemonapi.RuntimeInfo{
			PID:     os.Getpid(),
			Network: alternate.Network,
			Address: alternate.Address,
			Version: version.Version,
		}, nil
	}
	t.Cleanup(func() { GetAnyRunningDaemonForStart = origGet })

	require.NoError(t, StartDaemon())
}

func TestStartDaemonDoesNotSpawnAfterAccessDeniedDiscoveryInsideStartLock(t *testing.T) {
	testenv.SetDataDir(t)

	origGet := GetAnyRunningDaemonForStart
	origStart := StartDaemonDetached
	spawnCalls := 0
	GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
		return nil, daemonapi.ErrDaemonAccessDenied
	}
	StartDaemonDetached = func(context.Context, DetachedDaemonOptions) error {
		spawnCalls++
		return nil
	}
	t.Cleanup(func() {
		GetAnyRunningDaemonForStart = origGet
		StartDaemonDetached = origStart
	})

	err := StartDaemon()
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
	assert.Zero(t, spawnCalls)
}

func TestStartDaemonUsesAlternateAwareDiscoveryWhileWaiting(t *testing.T) {
	testenv.SetDataDir(t)

	origGet := GetAnyRunningDaemonForStart
	origStart := StartDaemonDetached
	discoveryCalls := 0
	spawnCalls := 0
	GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
		discoveryCalls++
		if discoveryCalls <= 2 {
			return nil, os.ErrNotExist
		}
		return &daemonapi.RuntimeInfo{
			PID:     os.Getpid(),
			Network: "unix",
			Address: filepath.Join(t.TempDir(), "daemon.sock"),
			Version: version.Version,
		}, nil
	}
	StartDaemonDetached = func(context.Context, DetachedDaemonOptions) error {
		spawnCalls++
		return nil
	}
	t.Cleanup(func() {
		GetAnyRunningDaemonForStart = origGet
		StartDaemonDetached = origStart
	})

	require.NoError(t, StartDaemon())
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
		wantError   string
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
			wantMessage: "invalid daemon configuration", wantTimeout: true,
			wantError: "context deadline exceeded: invalid daemon configuration\nDaemon did not become ready",
		},
		{
			name: "timeout while initializing", readyAfter: 3 * time.Minute,
			startupLog:  "Opening database\n",
			wantMessage: "Opening database", wantTimeout: true,
			wantError: "Latest startup message: Opening database",
		},
		{name: "timeout without new logs", readyAfter: 3 * time.Minute, wantTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testenv.SetDataDir(t)
			logPath := filepath.Join(dataDir, "logs", "daemon.stderr.log")
			require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
			require.NoError(t, os.WriteFile(logPath, []byte("Error: previous startup failure\n"), 0o600))
			origGet, origStart, origOut := GetAnyRunningDaemonForStart, StartDaemonDetached, cli.LifecycleOut
			t.Cleanup(func() {
				GetAnyRunningDaemonForStart, StartDaemonDetached, cli.LifecycleOut = origGet, origStart, origOut
			})

			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				var progress bytes.Buffer
				cli.LifecycleOut = &progress
				var readyAt time.Time
				GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
					if readyAt.IsZero() || time.Now().Before(readyAt) {
						return nil, os.ErrNotExist
					}
					return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
				}
				spawnCalls := 0
				StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
					spawnCalls++
					// Database initialization may consume SQLite's 30-second busy
					// wait before the daemon can publish its runtime.
					readyAt = time.Now().Add(tc.readyAfter)
					_, err := io.WriteString(opts.Stderr, tc.startupLog)
					return err
				}

				err := StartDaemon()
				if tc.wantTimeout {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Contains(err.Error(), "2m0s")
					assert.Contains(err.Error(), logPath)
					assert.NotContains(err.Error(), "previous startup failure")
					assert.Contains(err.Error(), "it may still be initializing.")
					assert.Contains(err.Error(), tc.wantError)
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

func TestStartDaemonChildExitRecovery(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprint(takeover), func(t *testing.T) {
			testenv.SetDataDir(t)
			oldGet, oldStart, oldOut := GetAnyRunningDaemonForStart, StartDaemonDetached, cli.LifecycleOut
			t.Cleanup(func() { GetAnyRunningDaemonForStart, StartDaemonDetached, cli.LifecycleOut = oldGet, oldStart, oldOut })
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				cli.LifecycleOut = &output
				var exited atomic.Bool
				failure := errors.New("synthetic child failure")
				GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
					if exited.Load() && takeover {
						return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
					}
					return nil, os.ErrNotExist
				}
				StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
					require.NotNil(t, opts.Exited)
					_, err := io.WriteString(opts.Stderr, "Error: synthetic startup failure\n"+
						"hint: run 'roborev daemon run --help' for usage and examples\n")
					require.NoError(t, err)
					go func() {
						time.Sleep(time.Second)
						exited.Store(true)
						opts.Exited(failure)
					}()
					return nil
				}
				err := StartDaemon()
				if takeover {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, failure)
					assert.Contains(t, err.Error(), "synthetic child failure: synthetic startup failure\nStartup log:")
					assert.NotContains(t, err.Error(), "daemon run --help")
					var exit *cli.ExitError
					require.ErrorAs(t, err, &exit)
					assert.Contains(t, exit.Hint, "roborev doctor")
				}
				assert.Empty(t, output.String(), "child exit completes before a progress report")
			})
		})
	}
}

func TestStartDaemonChildExitWithoutLoggedError(t *testing.T) {
	testenv.SetDataDir(t)
	oldGet, oldStart := GetAnyRunningDaemonForStart, StartDaemonDetached
	t.Cleanup(func() { GetAnyRunningDaemonForStart, StartDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("exit status 2")
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			return nil, os.ErrNotExist
		}
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
			_, err := io.WriteString(opts.Stderr, "Opening database\npanic: synthetic crash\n")
			require.NoError(t, err)
			go opts.Exited(failure)
			return nil
		}

		err := StartDaemon()

		require.ErrorIs(t, err, failure)
		assert.Contains(t, err.Error(), "exit status 2\nStartup log: "+DaemonStderrLogPath()+
			"\nLatest startup message: panic: synthetic crash")
	})
}

func TestStartDaemonWaitsForDatabaseOwnerAfterChildExit(t *testing.T) {
	testenv.SetDataDir(t)
	owner, err := LockDaemonDatabase(storage.DefaultDBPath())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })

	oldGet, oldStart := GetAnyRunningDaemonForStart, StartDaemonDetached
	t.Cleanup(func() { GetAnyRunningDaemonForStart, StartDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		readyAt := time.Now().Add(time.Second)
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			if !time.Now().Before(readyAt) {
				return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(errors.New("synthetic duplicate daemon could not acquire database ownership"))
			return nil
		}

		require.NoError(t, StartDaemon())
	})
}

func TestStartDaemonWaitsForLogOwnerAfterChildExit(t *testing.T) {
	testenv.SetDataDir(t)
	closeLogs, err := daemonlog.Setup(config.DataDir(), io.Discard, daemonlog.MaxBytes)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeLogs()) })

	oldGet, oldStart, oldList := GetAnyRunningDaemonForStart, StartDaemonDetached, ListAllRuntimes
	t.Cleanup(func() {
		GetAnyRunningDaemonForStart, StartDaemonDetached, ListAllRuntimes = oldGet, oldStart, oldList
	})
	synctest.Test(t, func(t *testing.T) {
		readyAt := time.Now().Add(time.Second)
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			if !time.Now().Before(readyAt) {
				return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return nil, nil }
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(errors.New("synthetic duplicate daemon could not acquire logging ownership"))
			return nil
		}

		require.NoError(t, StartDaemon())
		_, err := os.Stat(storage.DefaultDBPath() + ".daemon.lock")
		require.ErrorIs(t, err, os.ErrNotExist, "a held log lock must be checked before probing database ownership")
	})
}

func TestStartDaemonReportsChildExitWithLegacyRuntime(t *testing.T) {
	dataDir := testenv.SetDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "daemon.legacy.json"),
		fmt.Appendf(nil, `{"pid":%d,"addr":"127.0.0.1:7373","version":"0.56.0"}`, os.Getpid()), 0o600))

	oldGet, oldStart := GetAnyRunningDaemonForStart, StartDaemonDetached
	t.Cleanup(func() {
		GetAnyRunningDaemonForStart, StartDaemonDetached = oldGet, oldStart
	})
	synctest.Test(t, func(t *testing.T) {
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			return nil, os.ErrNotExist
		}
		failure := errors.New("replacement could not bind the legacy daemon endpoint")
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error {
			require.NotNil(t, opts.Exited)
			opts.Exited(failure)
			return nil
		}

		require.ErrorIs(t, StartDaemon(), failure)
	})
}

func TestStartDaemonExitAfterTransientReady(t *testing.T) {
	testenv.SetDataDir(t)
	oldGet, oldStart := GetAnyRunningDaemonForStart, StartDaemonDetached
	t.Cleanup(func() { GetAnyRunningDaemonForStart, StartDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		var options *DetachedDaemonOptions
		sawReady := false
		failure := errors.New("synthetic child exited after readiness")
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			if options != nil && !sawReady {
				sawReady = true
				options.Exited(failure)
				return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
			}
			return nil, os.ErrNotExist
		}
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error { options = &opts; return nil }
		err := StartDaemon()
		require.ErrorIs(t, err, failure)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestFindDaemonForStartPreservesMissingCredentialError(t *testing.T) {
	oldGet := GetAnyRunningDaemonForStart
	t.Cleanup(func() { GetAnyRunningDaemonForStart = oldGet })
	failure := fmt.Errorf("%w: %w", daemonapi.ErrClientConfig, os.ErrNotExist)
	GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return nil, failure }
	ready, err := findDaemonForStart(t.Context())
	assert.Nil(t, ready)
	require.ErrorIs(t, err, daemonapi.ErrClientConfig)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestStartDaemonTakeoverAfterTransientReady(t *testing.T) {
	testenv.SetDataDir(t)
	oldGet, oldStart := GetAnyRunningDaemonForStart, StartDaemonDetached
	t.Cleanup(func() { GetAnyRunningDaemonForStart, StartDaemonDetached = oldGet, oldStart })
	synctest.Test(t, func(t *testing.T) {
		var options *DetachedDaemonOptions
		probes := 0
		GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
			if options == nil {
				return nil, os.ErrNotExist
			}
			probes++
			switch probes {
			case 1:
				return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
			case 2:
				options.Exited(errors.New("synthetic losing starter"))
				return nil, os.ErrNotExist
			default:
				return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
			}
		}
		StartDaemonDetached = func(_ context.Context, opts DetachedDaemonOptions) error { options = &opts; return nil }
		require.NoError(t, StartDaemon())
		assert.Equal(t, 3, probes)
	})
}

func TestIsTransportError(t *testing.T) {
	t.Run("url.Error wrapping OpError is transport error", func(t *testing.T) {
		err := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		}}
		assert.True(t, IsTransportError(err))
	})

	t.Run("url.Error without OpError is not transport error", func(t *testing.T) {
		err := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: errors.New("some non-transport error")}
		assert.False(t, IsTransportError(err))
	})

	t.Run("registerRepoError is not transport error", func(t *testing.T) {
		err := &registerRepoError{StatusCode: 500, Body: "internal error"}
		assert.False(t, IsTransportError(err))
	})

	t.Run("plain error is not transport error", func(t *testing.T) {
		err := fmt.Errorf("something else")
		assert.False(t, IsTransportError(err))
	})

	t.Run("wrapped url.Error with OpError is transport error", func(t *testing.T) {
		inner := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		}}
		err := fmt.Errorf("register failed: %w", inner)
		assert.True(t, IsTransportError(err))
	})
}

func TestStartDaemonRefusesFromGoTestBinary(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err, "os.Executable failed: %v")

	if !procutil.IsGoTestBinaryPath(exe) {
		t.Skipf("expected go test binary path, got %q", exe)
	}

	t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "")
	err = StartDaemon()
	require.Error(t, err, "expected startDaemon to refuse go test binary auto-start")
	if !strings.Contains(err.Error(), "refusing to auto-start daemon from ephemeral binary") {
		require.NoError(t, err)
	}
}

func TestAuthStartUsesAuthenticatedDiscovery(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`), 0o600))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", r.Header.Get("Authorization"))
		fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, os.Getpid())
	}))
	defer server.Close()
	ep, err := daemonapi.ParseEndpoint(server.Listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, daemonapi.WriteRuntime(ep, nil, "test-version", nil))
	require.NoError(t, StartDaemon())
	assert.EqualValues(t, 1, requests.Load())
}
