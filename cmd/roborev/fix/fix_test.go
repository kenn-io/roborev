package fix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func patchFixDaemonRetryForTest(t *testing.T, ensure func() error) {
	t.Helper()

	oldServerAddr := lifecycle.ServerAddr
	oldMaxRetries := fixDaemonMaxRetries
	oldRecoveryWait := fixDaemonRecoveryWait
	oldRecoveryPoll := fixDaemonRecoveryPoll
	oldEnsure := fixDaemonEnsure
	oldSleep := fixDaemonSleep
	oldProbeAttempts := enqueueIfNeededProbeAttempts
	oldProbeDelay := enqueueIfNeededProbeDelay

	fixDaemonMaxRetries = 1
	fixDaemonRecoveryWait = 25 * time.Millisecond
	fixDaemonRecoveryPoll = 5 * time.Millisecond
	if ensure != nil {
		fixDaemonEnsure = ensure
	} else {
		fixDaemonEnsure = lifecycle.EnsureDaemon
	}
	fixDaemonSleep = time.Sleep
	enqueueIfNeededProbeAttempts = 1
	enqueueIfNeededProbeDelay = 5 * time.Millisecond

	t.Cleanup(func() {
		lifecycle.ServerAddr = oldServerAddr
		fixDaemonMaxRetries = oldMaxRetries
		fixDaemonRecoveryWait = oldRecoveryWait
		fixDaemonRecoveryPoll = oldRecoveryPoll
		fixDaemonEnsure = oldEnsure
		fixDaemonSleep = oldSleep
		enqueueIfNeededProbeAttempts = oldProbeAttempts
		enqueueIfNeededProbeDelay = oldProbeDelay
	})
}

func closeConnNoResponse(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	hj, ok := w.(http.Hijacker)
	assert.True(t, ok, "response writer does not support hijacking")
	conn, _, err := hj.Hijack()
	require.NoError(t, err, "hijack connection: %v")

	_ = conn.Close()
}

func TestWithFixDaemonRetryContextRetriesClientTimeoutWhenCallerContextActive(t *testing.T) {
	var ensureCalls atomic.Int32
	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		return nil
	})

	var attempts atomic.Int32
	value, err := withFixDaemonRetryContext(t.Context(), "http://127.0.0.1:1", func(addr string) (string, error) {
		if attempts.Add(1) == 1 {
			return "", &neturl.Error{Op: "Get", URL: addr, Err: context.DeadlineExceeded}
		}
		return "ok", nil
	})
	require.NoError(t, err, "withFixDaemonRetryContext")
	assert.Equal(t, "ok", value)
	assert.EqualValues(t, 2, attempts.Load())
	assert.EqualValues(t, 1, ensureCalls.Load())
}

func TestWithFixDaemonRetryContextStopsAfterCancellationDuringRecovery(t *testing.T) {
	oldRecoveryWait := fixDaemonRecoveryWait
	oldRecoveryPoll := fixDaemonRecoveryPoll
	oldEnsure := fixDaemonEnsure
	oldSleep := fixDaemonSleep
	fixDaemonRecoveryWait = time.Second
	fixDaemonRecoveryPoll = time.Millisecond
	t.Cleanup(func() {
		fixDaemonRecoveryWait = oldRecoveryWait
		fixDaemonRecoveryPoll = oldRecoveryPoll
		fixDaemonEnsure = oldEnsure
		fixDaemonSleep = oldSleep
	})

	ctx, cancel := context.WithCancel(t.Context())
	var ensureCalls atomic.Int32
	fixDaemonEnsure = func() error {
		ensureCalls.Add(1)
		return errors.New("daemon still down")
	}
	fixDaemonSleep = func(time.Duration) {
		cancel()
	}

	var attempts atomic.Int32
	_, err := withFixDaemonRetryContext(ctx, "http://127.0.0.1:1", func(addr string) (string, error) {
		attempts.Add(1)
		return "", &neturl.Error{Op: "Get", URL: addr, Err: syscall.ECONNREFUSED}
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, attempts.Load())
	assert.NotEqual(t, 0, ensureCalls.Load(), "expected daemon recovery to be attempted")
}

func TestWithFixDaemonRetryContextReturnsRecoveryFailure(t *testing.T) {
	oldMaxRetries := fixDaemonMaxRetries
	oldRecoveryWait := fixDaemonRecoveryWait
	oldRecoveryPoll := fixDaemonRecoveryPoll
	oldEnsure := fixDaemonEnsure
	oldSleep := fixDaemonSleep
	fixDaemonMaxRetries = 1
	fixDaemonRecoveryWait = time.Millisecond
	fixDaemonRecoveryPoll = time.Millisecond
	recoveryErr := errors.New("refusing to auto-start daemon from ephemeral binary")
	fixDaemonEnsure = func() error { return recoveryErr }
	fixDaemonSleep = func(time.Duration) {}
	t.Cleanup(func() {
		fixDaemonMaxRetries = oldMaxRetries
		fixDaemonRecoveryWait = oldRecoveryWait
		fixDaemonRecoveryPoll = oldRecoveryPoll
		fixDaemonEnsure = oldEnsure
		fixDaemonSleep = oldSleep
	})

	var attempts atomic.Int32
	_, err := withFixDaemonRetryContext(t.Context(), "http://127.0.0.1:1", func(addr string) (string, error) {
		attempts.Add(1)
		return "", &neturl.Error{Op: "Get", URL: addr, Err: syscall.ECONNREFUSED}
	})
	require.ErrorIs(t, err, recoveryErr)
	assert.EqualValues(t, 1, attempts.Load())
}

func TestWithFixDaemonRetryContextRecoversOnlyFromMissingDaemon(t *testing.T) {
	discoveryErr := errors.New("runtime directory read failed")
	for _, tc := range []struct {
		name        string
		discovery   error
		wantErr     error
		wantEnsures int32
	}{
		{name: "missing runtime starts the daemon", discovery: os.ErrNotExist, wantErr: lifecycle.ErrDaemonNotRunning, wantEnsures: 1},
		{name: "discovery failure is returned", discovery: discoveryErr, wantErr: discoveryErr, wantEnsures: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.IsolateDaemonSelection(t)
			lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, tc.discovery }
			var ensureCalls atomic.Int32
			patchFixDaemonRetryForTest(t, func() error {
				ensureCalls.Add(1)
				return nil
			})

			_, err := withFixDaemonRetryContext(t.Context(), lifecycle.GetDaemonEndpoint().BaseURL(), func(addr string) (struct{}, error) {
				getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, addr+"/api/jobs", nil)
				require.NoError(t, err)
				resp, err := lifecycle.GetDaemonHTTPClientForURL(addr, time.Second).Do(getRequest)
				if resp != nil {
					_ = resp.Body.Close()
				}
				return struct{}{}, err
			})
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.wantEnsures, ensureCalls.Load())
		})
	}
}

func TestAddJobResponse(t *testing.T) {
	var gotJobID int64
	var gotContent string

	var gotCommenter string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.False(t, r.URL.Path != "/api/comment" || r.Method != http.MethodPost)

		var req map[string]any
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)
		gotJobID = int64(req["job_id"].(float64))
		gotContent = req["comment"].(string)
		gotCommenter = req["commenter"].(string)

		w.WriteHeader(http.StatusCreated)
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	err := addJobResponse(t.Context(), ts.URL, 123, "roborev-fix", "Fix applied: caf\xe9")
	require.NoError(t, err, "addJobResponse")

	assert.EqualValues(t, 123, gotJobID)
	assert.Equal(t, "Fix applied: caf�", gotContent)
	assert.Equal(t, "roborev-fix", gotCommenter)
}

func TestPostFixWritesAuthDenialDoesNotAttemptRecovery(t *testing.T) {
	for _, endpoint := range []string{"/api/comment", "/api/enqueue"} {
		t.Run(endpoint, func(t *testing.T) {
			var recoveryAttempted atomic.Bool
			patchFixDaemonRetryForTest(t, func() error {
				recoveryAttempted.Store(true)
				return errors.New("unexpected daemon recovery")
			})

			var deniedPosts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/jobs":
					clitest.WriteJobs(w, nil)
				case r.Method == http.MethodPost && r.URL.Path == endpoint:
					deniedPosts.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					clitest.WriteJSON(w, map[string]string{"error": "unauthorized"})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			clitest.PatchServerAddr(t, server.URL)

			var err error
			if endpoint == "/api/comment" {
				err = addJobResponse(t.Context(), server.URL, 42, "roborev-fix", "Fix applied")
			} else {
				repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
				err = enqueueIfNeeded(t.Context(), server.URL, repo.Dir, repo.Run("rev-parse", "HEAD"))
			}

			require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
			require.ErrorContains(t, err, "check the daemon auth key source (auth_key, auth_key_file, ROBOREV_AUTH_KEY or ROBOREV_AUTH_KEY_FILE)")
			assert.EqualValues(t, 1, deniedPosts.Load())
			assert.False(t, recoveryAttempted.Load())
		})
	}
}

func TestAddJobResponseAvoidsDuplicatePostAfterConnectionDrop(t *testing.T) {
	var firstPostCount atomic.Int32
	var recoveryPostCount atomic.Int32
	var responsesMu sync.Mutex
	var responses []storage.Response

	startServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/comment":
			firstPostCount.Add(1)
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				assert.NoError(t, err, "decode request body: %v")
			}
			responsesMu.Lock()
			responses = append(responses, storage.Response{
				ID:        int64(len(responses) + 1),
				JobID:     new(int64(123)),
				Responder: req["commenter"].(string),
				Response:  req["comment"].(string),
			})
			responsesMu.Unlock()
			closeConnNoResponse(t, w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer startServer.Close()

	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/comments":
			responsesMu.Lock()
			responsesCopy := append([]storage.Response(nil), responses...)
			responsesMu.Unlock()
			clitest.WriteJSON(w, map[string]any{"responses": responsesCopy})
		case "/api/comment":
			recoveryPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})
	lifecycle.ServerAddr = startServer.URL

	err := addJobResponse(t.Context(), startServer.URL, 123, "roborev-fix", "Fix applied")
	require.NoError(t, err, "addJobResponse: %v")

	assert.EqualValues(t, 1, firstPostCount.Load())
	assert.EqualValues(t, 0, recoveryPostCount.Load())
}

func TestAddJobResponseDeadlineExceededCancelsHTTPCall(t *testing.T) {
	var recoveryAttempted atomic.Bool
	patchFixDaemonRetryForTest(t, func() error {
		recoveryAttempted.Store(true)
		return nil
	})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/comment" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	err := addJobResponse(ctx, ts.URL, 123, "roborev-fix", "Fix applied")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, recoveryAttempted.Load(), "unexpected daemon recovery attempt")
}

func TestFormatJobIDs(t *testing.T) {
	tests := []struct {
		ids  []int64
		want string
	}{
		{[]int64{1}, "1"},
		{[]int64{1, 2, 3}, "1, 2, 3"},
		{[]int64{100, 200}, "100, 200"},
	}
	for _, tt := range tests {
		got := formatJobIDs(tt.ids)
		assert.Equal(t, tt.want, got)
	}
}

func TestEnqueueIfNeededSkipsWhenJobExists(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := "abc123def456"

	var enqueueCalls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			assert.Equal(t, "true", r.URL.Query().Get("omit_stats"))
			// Return an existing job — hook already fired
			json.NewEncoder(w).Encode(map[string]any{
				"jobs": []map[string]any{{"id": 42}},
			})
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": 99})
		}
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	err := enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.EqualValues(t, 0, enqueueCalls.Load())
}

func TestEnqueueIfNeededReturnsAuthDeniedDuringJobProbe(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	enqueueIfNeededProbeAttempts = 3

	var probeCalls atomic.Int32
	var enqueueCalls atomic.Int32
	var sleepCalls atomic.Int32
	fixDaemonSleep = func(time.Duration) { sleepCalls.Add(1) }

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			probeCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	lifecycle.ServerAddr = ts.URL

	err := enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha)
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)

	assert := assert.New(t)
	assert.Equal(int32(1), probeCalls.Load())
	assert.Zero(sleepCalls.Load())
	assert.Zero(enqueueCalls.Load())
}

func TestHasJobForSHAContextReturnsAccessDeniedOnUnauthorized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.URL.Query().Get("omit_stats"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	_, err := hasJobForSHAContext(t.Context(), ts.URL, "synthetic-sha")
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
}

func TestHasJobResponseContextReturnsAccessDeniedOnUnauthorized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	_, err := hasJobResponseContext(t.Context(), ts.URL, 123, "roborev-fix", "Fix applied")
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
}

func TestEnqueueIfNeededAvoidsDuplicatePostAfterConnectionDrop(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	var firstPostCount atomic.Int32
	var recoveryPostCount atomic.Int32
	var jobExists atomic.Bool

	startServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			clitest.WriteJobs(w, nil)
		case "/api/enqueue":
			firstPostCount.Add(1)
			var req daemonapi.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, storage.JobSourcePostCommit, req.Source)
			jobExists.Store(true)
			closeConnNoResponse(t, w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer startServer.Close()

	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			jobs := []storage.ReviewJob{}
			if jobExists.Load() {
				jobs = append(jobs, storage.ReviewJob{ID: 42, GitRef: sha})
			}
			clitest.WriteJobs(w, jobs)
		case "/api/enqueue":
			recoveryPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})
	lifecycle.ServerAddr = startServer.URL

	err := enqueueIfNeeded(t.Context(), startServer.URL, repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.EqualValues(t, 1, firstPostCount.Load())
	assert.EqualValues(t, 0, recoveryPostCount.Load())
}

func TestEnqueueIfNeededSkipsEnqueueAfterTransientProbeFailure(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	// The patch restores both probe settings when the test ends.
	patchFixDaemonRetryForTest(t, nil)
	enqueueIfNeededProbeAttempts = 2
	enqueueIfNeededProbeDelay = time.Millisecond

	var jobsCalls atomic.Int32
	var enqueueCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			if jobsCalls.Add(1) == 1 {
				closeConnNoResponse(t, w)
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, GitRef: sha}})
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	lifecycle.ServerAddr = ts.URL

	err := enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.EqualValues(t, 0, enqueueCalls.Load())
	assert.GreaterOrEqual(t, jobsCalls.Load(), int32(2))
}

func TestEnqueueIfNeededVerificationFailureReturnsErrorWithoutDuplicatePost(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	var firstPostCount atomic.Int32
	var recoveryPostCount atomic.Int32

	startServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			clitest.WriteJobs(w, nil)
		case "/api/enqueue":
			firstPostCount.Add(1)
			closeConnNoResponse(t, w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer startServer.Close()

	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/api/enqueue":
			recoveryPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})
	lifecycle.ServerAddr = startServer.URL

	err := enqueueIfNeeded(t.Context(), startServer.URL, repo.Dir, sha)
	require.Error(t, err)

	require.Contains(t, err.Error(), "verify enqueue after retryable failure")
	assert.EqualValues(t, 1, firstPostCount.Load())
	assert.EqualValues(t, 0, recoveryPostCount.Load())
}

func TestEnqueueIfNeededDeadlineExceededCancelsProbeRequest(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	patchFixDaemonRetryForTest(t, func() error {
		require.Condition(t, func() bool { return false }, "enqueueIfNeeded should not attempt daemon recovery after request deadline exceeded")
		return nil
	})

	var enqueueCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			<-r.Context().Done()
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	lifecycle.ServerAddr = ts.URL

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	err := enqueueIfNeeded(ctx, ts.URL, repo.Dir, sha)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualValues(t, 0, enqueueCalls.Load())
}

func TestEnqueueIfNeededRefreshesProbeAddressAfterConnectionError(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	oldProbeAttempts := enqueueIfNeededProbeAttempts
	oldProbeDelay := enqueueIfNeededProbeDelay
	enqueueIfNeededProbeAttempts = 2
	enqueueIfNeededProbeDelay = time.Millisecond
	t.Cleanup(func() {
		enqueueIfNeededProbeAttempts = oldProbeAttempts
		enqueueIfNeededProbeDelay = oldProbeDelay
	})

	var ensureCalls atomic.Int32
	var jobsCalls atomic.Int32
	var enqueueCalls atomic.Int32
	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			jobsCalls.Add(1)
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, GitRef: sha}})
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})

	err := enqueueIfNeeded(t.Context(), "http://127.0.0.1:1", repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.NotZero(t, ensureCalls.Load(), "expected daemon recovery to be attempted")
	assert.NotZero(t, jobsCalls.Load(), "expected probe to hit refreshed daemon address")
	assert.EqualValues(t, 0, enqueueCalls.Load())
}

func TestHasJobForSHADoesNotTriggerDaemonRecovery(t *testing.T) {
	var ensureCalls atomic.Int32
	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		return fmt.Errorf("hasJobForSHA should not attempt daemon recovery")
	})

	found, err := hasJobForSHAContext(t.Context(), "http://127.0.0.1:1", "abc123def456")
	require.Error(t, err)

	assert.Zero(t, ensureCalls.Load(), "hasJobForSHA should not attempt daemon recovery")
	assert.False(t, found, "expected no job match on connection failure")
}

func TestResolveCurrentRepoRoots(t *testing.T) {
	repo, worktreeDir := clitest.SetupWorktree(t)
	clitest.Chdir(t, worktreeDir)

	resolvedWorktreeDir, err := filepath.EvalSymlinks(worktreeDir)
	require.NoError(t, err)

	roots, err := cli.CurrentRepoRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, resolvedWorktreeDir, roots.WorktreeRoot)
	assert.Equal(t, repo.Dir, roots.MainRepoRoot)
}

func TestResolveCurrentBranchFilter(t *testing.T) {
	t.Run("uses worktree branch when branch omitted", func(t *testing.T) {
		_, worktreeDir := clitest.SetupWorktree(t)
		assert.Equal(t, "wt-branch", resolveCurrentBranchFilter(t.Context(), worktreeDir, "", false))
	})

	t.Run("returns explicit branch", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("a.txt", "a", "initial")
		assert.Equal(t, "feature/custom", resolveCurrentBranchFilter(t.Context(), repo.Dir, "feature/custom", false))
	})

	t.Run("returns empty string for all branches", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("a.txt", "a", "initial")
		assert.Empty(t, resolveCurrentBranchFilter(t.Context(), repo.Dir, "", true))
	})
}

func TestResolveFixModel(t *testing.T) {
	// The generic default_model is paired with default_agent, so it applies
	// only while the fix agent is effectively the default one (including via
	// an alias). A CLI --model always wins.
	tests := []struct {
		name      string
		config    string
		cliAgent  string
		cliModel  string
		reasoning string
		wantModel string
	}{
		{
			name:      "no CLI agent uses default_model",
			config:    "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\n",
			wantModel: "gpt-5.4",
		},
		{
			name:     "CLI agent skips default_model",
			config:   "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\n",
			cliAgent: "test",
		},
		{
			name:      "CLI agent with CLI model uses CLI model",
			config:    "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\n",
			cliAgent:  "test",
			cliModel:  "my-model",
			wantModel: "my-model",
		},
		{
			name:      "no CLI agent with CLI model uses CLI model",
			config:    "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\n",
			cliModel:  "my-model",
			wantModel: "my-model",
		},
		{
			name:      "same agent uses default_model",
			config:    "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\n",
			cliAgent:  "codex",
			wantModel: "gpt-5.4",
		},
		{
			name:      "alias matches default uses default_model",
			config:    "default_agent = \"claude-code\"\ndefault_model = \"gpt-5.4\"\n",
			cliAgent:  "claude",
			wantModel: "gpt-5.4",
		},
		{
			// fix_agent differs from default_agent and no fix_model is set,
			// so the fix agent keeps its own built-in default model.
			name:      "configured fix agent skips default_model",
			config:    "default_agent = \"codex\"\ndefault_model = \"gpt-5.4\"\nfix_agent = \"claude\"\n",
			cliAgent:  "claude-code",
			reasoning: "standard",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", tmpDir)
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "config.toml"), []byte(tt.config), 0o644))
			cfg, err := config.LoadGlobal()
			require.NoError(t, err)

			reasoning := tt.reasoning
			if reasoning == "" {
				reasoning = "fast"
			}
			modelStr, err := resolveFixModel(tt.cliAgent, tt.cliModel, tmpDir, cfg, reasoning)
			require.NoError(t, err)
			assert.Equal(t, tt.wantModel, modelStr)
		})
	}
}

func TestResolveFixAgentBackupUsesBackupModel(t *testing.T) {
	t.Cleanup(testutil.MockExecutableIsolated(t, "codex", 0))

	tmpDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", tmpDir)

	cfgPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
default_agent = "codex"
default_model = "gpt-5.4"
fix_agent = "claude"
fix_backup_agent = "codex"
fix_backup_model = "backup-gpt"
`), 0o644); err != nil {
		require.NoError(t, err)
	}

	selected, err := resolveFixAgent(tmpDir, fixOptions{})
	require.NoError(t, err, "resolveFixAgent: %v")

	codexAgent, ok := selected.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Equal(t, "backup-gpt", codexAgent.Model)
}

func TestFixUsesConfiguredClaudeAPIKey(t *testing.T) {
	keyFile := clitest.SetupClaudeKeyRecorder(t, "OK")
	repo := clitest.NewGitRepo(t)
	a, err := resolveFixAgent(repo.Dir, fixOptions{agentName: "claude"})
	require.NoError(t, err)
	_, err = a.Review(t.Context(), repo.Dir, "HEAD", "fix", nil)
	require.NoError(t, err)
	key, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	assert.Equal(t, "configured-test-key", string(key))
}

func TestEnqueueIfNeededSkipsHookRange(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f": "x"})
	sha := repo.HeadSHA()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/enqueue" {
			calls.Add(1)
			w.WriteHeader(http.StatusCreated)
			clitest.WriteJSON(w, map[string]int{"id": 99})
			return
		}
		if r.URL.Query().Get("job_type") == storage.JobTypeRange {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, JobType: storage.JobTypeRange, GitRef: "base.." + sha, Source: storage.JobSourcePostCommit, Status: storage.JobStatusQueued}})
			return
		}
		clitest.WriteJobs(w, nil)
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)
	require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha))
	assert.Zero(t, calls.Load())
}

func TestEnqueueIfNeededRangeLookupError(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{".roborev.toml": `post_commit_review = "branch"`})
	var calls atomic.Int32
	ts := clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("job_type") == storage.JobTypeRange {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		clitest.WriteJobs(w, nil)
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		clitest.WriteJSON(w, map[string]int{"id": 99})
	}).Build()
	require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, repo.HeadSHA()))
	assert.EqualValues(t, 1, calls.Load())
}
