package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/testenv"
)

func updateTestEndpoint(t *testing.T, handler http.Handler) daemon.DaemonEndpoint {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	return daemon.DaemonEndpoint{Network: "tcp", Address: u.Host}
}

func TestPrepareUpdateDaemonLegacyPolicies(t *testing.T) {
	for _, tc := range []struct {
		policy       runningReviewPolicy
		wantFallback bool
		wantErr      bool
	}{
		{policy: policyWait, wantFallback: true},
		{policy: policyInterrupt, wantErr: true},
		{policy: policyAbort, wantFallback: true},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/status" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"running_jobs":0}`)
					return
				}
				http.NotFound(w, r)
			}))
			session, err := prepareUpdateDaemon(
				t.Context(), endpoint, "owner", tc.policy, io.Discard,
			)
			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, session)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.wantFallback, session.Legacy)
		})
	}
}

func TestUpdateDaemonLeaseRoundTrip(t *testing.T) {
	var renewCalls atomic.Int32
	var releaseCalls atomic.Int32
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/update/prepare":
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":1,"targeted_running_jobs":1,"active_workers":1,"recovering":false}`)
		case "/api/update/renew":
			renewCalls.Add(1)
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":0,"recovering":false}`)
		case "/api/update/release":
			releaseCalls.Add(1)
			_, _ = io.WriteString(w, `{"released":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	session, err := prepareUpdateDaemon(
		t.Context(), endpoint, "owner", policyWait, io.Discard,
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.True(t, session.Prepared)
	assert.Equal(t, "lease-1", session.Token)

	require.NoError(t, waitForPreparedDrain(t.Context(), session, io.Discard))
	released, err := session.release(t.Context())
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, int32(1), renewCalls.Load())
	assert.Equal(t, int32(1), releaseCalls.Load())
}

func TestUpdateDaemonRenewDoesNotMutateSharedStatus(t *testing.T) {
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/update/prepare":
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":1,"targeted_running_jobs":1,"active_workers":1,"recovering":false}`)
		case "/api/update/renew":
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":0,"recovering":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	session, err := prepareUpdateDaemon(
		t.Context(), endpoint, "owner", policyWait, io.Discard,
	)
	require.NoError(t, err)

	status, err := session.renew(t.Context())

	require.NoError(t, err)
	assert.Equal(t, int64(0), status.RunningJobs)
	assert.Equal(t, int64(1), session.status.RunningJobs)
}

func TestUpdateDaemonHeartbeatReportsLeaseLoss(t *testing.T) {
	var renewCalls atomic.Int32
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/update/prepare" {
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":0,"recovering":false}`)
			return
		}
		if r.URL.Path == "/api/update/renew" {
			renewCalls.Add(1)
			http.Error(w, `{"title":"Conflict","status":409}`, http.StatusConflict)
			return
		}
		http.NotFound(w, r)
	}))
	session, err := prepareUpdateDaemon(
		t.Context(), endpoint, "owner", policyWait, io.Discard,
	)
	require.NoError(t, err)
	oldInterval := updateLeaseRenewInterval
	updateLeaseRenewInterval = time.Millisecond
	t.Cleanup(func() { updateLeaseRenewInterval = oldInterval })

	errCh := session.startHeartbeat(t.Context())
	heartbeatErr := <-errCh

	require.Error(t, heartbeatErr)
	assert.Contains(t, heartbeatErr.Error(), "renew")
	assert.Equal(t, int32(1), renewCalls.Load())
}

func TestUpdateDaemonHeartbeatCancellationIsNotLeaseFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/update/prepare":
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":0,"recovering":false}`)
		case "/api/update/renew":
			close(started)
			<-release
			_, _ = io.WriteString(w, `{"lease_token":"lease-1","policy":"wait","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":0,"recovering":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	session, err := prepareUpdateDaemon(
		t.Context(), endpoint, "owner", policyWait, io.Discard,
	)
	require.NoError(t, err)
	oldInterval := updateLeaseRenewInterval
	updateLeaseRenewInterval = time.Millisecond
	t.Cleanup(func() { updateLeaseRenewInterval = oldInterval })

	errCh := session.startHeartbeat(t.Context())
	require.True(t, waitForUpdateTestSignal(started, time.Second))
	session.stopHeartbeat()
	close(release)
	heartbeatErr, ok := <-errCh

	assert.False(t, ok)
	assert.NoError(t, heartbeatErr)
}

func TestWaitForPreparedInterruptReportsWorkerUnwindAndTerminatesLine(t *testing.T) {
	var renewCalls atomic.Int32
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		running := 1
		if renewCalls.Add(1) > 1 {
			running = 0
		}
		_, _ = fmt.Fprintf(w, `{"lease_token":"lease-1","policy":"interrupt","expires_at":"2030-01-01T00:00:00Z","running_jobs":0,"targeted_running_jobs":0,"active_workers":%d,"recovering":false}`, running)
	}))
	session := &updateDaemonSession{
		Endpoint: endpoint, Token: "lease-1", Policy: policyInterrupt, Prepared: true,
	}
	oldPoll := updateDrainPollInterval
	updateDrainPollInterval = time.Millisecond
	t.Cleanup(func() { updateDrainPollInterval = oldPoll })
	var out bytes.Buffer

	require.NoError(t, waitForPreparedDrain(t.Context(), session, &out))
	assert.Contains(t, out.String(), "waiting for 1 worker to unwind")
	assert.True(t, strings.HasSuffix(out.String(), "\n"))
}

func TestRequireUpdatedDaemonVersion(t *testing.T) {
	require.NoError(t, requireUpdatedDaemonVersion("v0.65.0", "0.65.0"))
	err := requireUpdatedDaemonVersion("v0.64.0", "v0.65.0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected v0.65.0")
}

func TestWaitForLegacyDaemonExitRespectsCancellation(t *testing.T) {
	stubRestartVars(t)
	runtimeStale = func(*daemon.RuntimeInfo) bool { return false }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := waitForLegacyDaemonExit(ctx, &daemon.RuntimeInfo{PID: 42})

	require.ErrorIs(t, err, context.Canceled)
}

// A daemon from an old release saved no identity. After it exits, another
// program can take its PID, here this test binary.
func TestUpdateWaitWhenAnotherProgramHoldsPreviousPID(t *testing.T) {
	stubRestartVars(t)
	testenv.SetDataDir(t)
	runtimeStale, runtimeOtherProgram = (*daemon.RuntimeInfo).Stale, (*daemon.RuntimeInfo).OtherProgram
	listAllRuntimes = daemon.ListAllRuntimes
	// The old daemon was killed, so its record is still there.
	_, err := daemon.RuntimeStore().Write(kitdaemon.RuntimeRecord{
		PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:1",
	})
	require.NoError(t, err)
	runtimes, err := daemon.ListAllRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 1)
	previous := runtimes[0]

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	require.NoError(t, waitForLegacyDaemonExit(ctx, previous))
	replacementPID, err := waitForDaemonExitContext(ctx, previous)
	require.NoError(t, err)
	assert.Zero(t, replacementPID, "the leftover record is not a replacement")

	// While the previous record still answers, it is not a replacement either.
	answering, stop := context.WithCancel(t.Context())
	probes := 0
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		if probes++; probes == 3 {
			stop()
		}
		return previous, nil
	}
	_, err = waitForDaemonExitContext(answering, previous)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRestartAndVerifyUpdatedDaemonStartsAndChecksVersion(t *testing.T) {
	stubs := stubRestartVars(t)
	started := false
	startUpdatedDaemon = func(string) (daemonLaunch, error) {
		stubs.startCalls++
		started = true
		return daemonLaunch{}, nil
	}
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		if !started {
			return nil, errors.New("old daemon exited")
		}
		return &daemon.RuntimeInfo{PID: 200, Version: "v0.65.0"}, nil
	}

	err := restartAndVerifyUpdatedDaemon(
		t.Context(), "/tmp/bin", "0.65.0",
		&daemon.RuntimeInfo{PID: 100}, nil,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, stubs.startCalls)
}

func TestRestartAndVerifyUpdatedDaemonWaitsBeyondReadinessTimeoutForShutdown(
	t *testing.T,
) {
	stubs := stubRestartVars(t)
	updateRestartWaitTimeout = 5 * time.Millisecond
	updateRestartPollInterval = time.Millisecond
	var probes atomic.Int32
	var started atomic.Bool
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		if started.Load() {
			return &daemon.RuntimeInfo{PID: 200, Version: "v0.65.0"}, nil
		}
		if probes.Add(1) < 15 {
			return &daemon.RuntimeInfo{PID: 100, Version: "v0.64.0"}, nil
		}
		return nil, errors.New("old daemon exited")
	}
	runtimeStale = func(info *daemon.RuntimeInfo) bool {
		return info.PID != 100 || probes.Load() >= 15
	}
	startUpdatedDaemon = func(string) (daemonLaunch, error) {
		stubs.startCalls++
		started.Store(true)
		return daemonLaunch{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	err := restartAndVerifyUpdatedDaemon(
		ctx, "/tmp/bin", "0.65.0", &daemon.RuntimeInfo{PID: 100}, nil,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, stubs.startCalls)
}

func TestRestartAndVerifyUpdatedDaemonReportsStartupError(t *testing.T) {
	testenv.SetDataDir(t)
	stubRestartVars(t)
	updateRestartWaitTimeout = 5 * time.Millisecond
	updateRestartPollInterval = time.Millisecond
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	oldSpawn := startDaemonDetached
	t.Cleanup(func() { startDaemonDetached = oldSpawn })
	startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
		_, err := io.WriteString(opts.Stderr, "Error: synthetic startup failure\n")
		return err
	}
	startUpdatedDaemon = func(string) (daemonLaunch, error) {
		return spawnDaemon(t.Context(), detachedDaemonOptions{})
	}

	err := restartAndVerifyUpdatedDaemon(
		t.Context(), "/tmp/bin", "v0.65.0",
		&daemon.RuntimeInfo{PID: 100}, nil,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not become ready: synthetic startup failure\nStartup log: "+daemonStderrLogPath())
}

func TestRestartAndVerifyUpdatedDaemonHoldsStartLockWhileWaiting(t *testing.T) {
	testenv.SetDataDir(t)
	stubRestartVars(t)
	oldSpawn := startDaemonDetached
	t.Cleanup(func() { startDaemonDetached = oldSpawn })
	spawns := 0
	startDaemonDetached = func(_ context.Context, opts detachedDaemonOptions) error {
		spawns++
		if spawns == 1 {
			_, err := io.WriteString(opts.Stderr, "synthetic migration running\n")
			return err
		}
		_, err := io.WriteString(opts.Stderr, "Error: database is already owned by a daemon\n")
		opts.Exited(errors.New("exit status 1"))
		return err
	}
	startUpdatedDaemon = func(string) (daemonLaunch, error) {
		return spawnDaemon(t.Context(), detachedDaemonOptions{})
	}
	var otherCommand sync.Once
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		if spawns == 1 {
			// Another command starts a daemon mid-wait if the start lock is free.
			otherCommand.Do(func() {
				release, free, err := daemon.RuntimeStore().TryAcquireStartLock(t.Context())
				require.NoError(t, err)
				if free {
					release()
					require.Error(t, startDaemon())
				}
			})
		}
		return nil, os.ErrNotExist
	}

	err := restartAndVerifyUpdatedDaemon(
		t.Context(), "/tmp/bin", "v0.65.0",
		&daemon.RuntimeInfo{PID: 100}, nil,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Latest startup message: synthetic migration running")
	assert.NotContains(t, err.Error(), "database is already owned")
	release, free, err := daemon.RuntimeStore().TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	require.True(t, free, "the start lock stays held after the restart")
	release()
}

func TestRestartAndVerifyUpdatedDaemonRejectsWrongVersion(t *testing.T) {
	stubRestartVars(t)
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{PID: 200, Version: "v0.64.0"}, nil
	}

	err := restartAndVerifyUpdatedDaemon(
		t.Context(), "/tmp/bin", "v0.65.0",
		&daemon.RuntimeInfo{PID: 100}, nil,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon version mismatch")
}

func TestPrepareUpdateDaemonConflictIncludesDetail(t *testing.T) {
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":  "Conflict",
			"status": 409,
			"detail": "another update is in progress; lease expires in 42s",
		})
	}))

	_, err := prepareUpdateDaemon(
		t.Context(), endpoint, "owner", policyWait, io.Discard,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "lease expires in 42s")
}

func waitForUpdateTestSignal(ch <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

func TestRestartAndVerifyUpdatedDaemonThroughLaunchdJob(t *testing.T) {
	for _, respawned := range []bool{false, true} {
		t.Run(fmt.Sprintf("respawned=%t", respawned), func(t *testing.T) {
			stubServiceRecovery(t)
			stubs := stubRestartVars(t)
			started := respawned
			ready := false
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
				assert.False(t, ready, "reuse the service readiness result for version verification")
				if !started {
					return nil, os.ErrNotExist
				}
				return &daemon.RuntimeInfo{PID: 200, Version: "v0.65.0"}, nil
			}
			getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				return &daemon.RuntimeInfo{PID: 200, Version: "v0.65.0"}, nil
			}
			calls := 0
			startDaemonService = func(_ context.Context, unit string) error {
				assert.Equal(t, "gui/501/com.example.roborev", unit)
				calls++
				started = true
				return nil
			}
			serviceMainPID = func(_ context.Context, unit string) (int, error) {
				assert.Equal(t, "gui/501/com.example.roborev", unit)
				ready = true
				return 200, nil
			}
			err := restartAndVerifyUpdatedDaemon(t.Context(), "/tmp/bin", "0.65.0", &daemon.RuntimeInfo{PID: 100}, &daemonService{unit: "gui/501/com.example.roborev"})
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, stubs.startCalls)
		})
	}
}
