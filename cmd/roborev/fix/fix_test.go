package fix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

func TestFirstLineStripsColorBeforeTruncation(t *testing.T) {
	output := strings.Repeat("\x1b[31m", 20) + "Missing error check\x1b[0m\nDetails"
	assert.Equal(t, "Missing error check", firstLine(output))
}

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

// findingsReview is what the mock daemon returns for a job with findings.
var findingsReview = storage.Review{
	VerdictBool: testutil.ReviewFixtureVerdict("findings"), Output: "findings",
}

// runFixOpenIn runs runFixOpen from dir with the test agent.
func runFixOpenIn(
	t *testing.T, dir, branch string, allBranches, explicitBranch, newestFirst bool, opts fixOptions,
) (string, error) {
	t.Helper()
	return clitest.RunWithOutput(t, dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		return runFixOpen(cmd, branch, allBranches, explicitBranch, newestFirst, opts, tracker)
	})
}

// fixJobsAPI fakes /api/jobs for fix discovery. The n-th open-jobs query
// (closed=false, limit=0) returns pages[n], or no jobs once the pages run
// out. A fetch by id records the id and returns a done job with that id.
type fixJobsAPI struct {
	pages [][]storage.ReviewJob
	// checkQuery, when set, inspects every open-jobs query.
	checkQuery func(neturl.Values)

	mu      sync.Mutex
	queries int
	fetched []int64
}

func (a *fixJobsAPI) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a.mu.Lock()
	defer a.mu.Unlock()
	if q.Get("closed") == "false" && q.Get("limit") == "0" {
		if a.checkQuery != nil {
			a.checkQuery(q)
		}
		var page []storage.ReviewJob
		if a.queries < len(a.pages) {
			page = a.pages[a.queries]
		}
		a.queries++
		clitest.WriteJobs(w, page)
		return
	}
	var id int64
	_, _ = fmt.Sscan(q.Get("id"), &id)
	a.fetched = append(a.fetched, id)
	clitest.WriteJobs(w, []storage.ReviewJob{{ID: id, Status: storage.JobStatusDone, Agent: "test"}})
}

func (a *fixJobsAPI) queryCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.queries
}

func (a *fixJobsAPI) fetchedIDs() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.fetched)
}

func closeConnNoResponse(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	hj, ok := w.(http.Hijacker)
	assert.True(t, ok, "response writer does not support hijacking")
	conn, _, err := hj.Hijack()
	require.NoError(t, err, "hijack connection: %v")

	_ = conn.Close()
}

func TestFetchCommentsSkipsLegacyLookupForDirtyJob(t *testing.T) {
	assert := assert.New(t)
	var sawLegacy bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RawQuery {
		case "job_id=11":
			assert.NoError(json.NewEncoder(w).Encode(struct {
				Responses []storage.Response `json:"responses"`
			}{
				Responses: []storage.Response{{Responder: "alice", Response: "job comment"}},
			}))
		case "commit_id=42":
			sawLegacy = true
			assert.NoError(json.NewEncoder(w).Encode(struct {
				Responses []storage.Response `json:"responses"`
			}{
				Responses: []storage.Response{{Responder: "bob", Response: "base commit comment"}},
			}))
		default:
			http.Error(w, "unexpected query: "+r.URL.RawQuery, http.StatusBadRequest)
		}
	}))
	defer server.Close()
	clitest.PatchServerAddr(t, server.URL)

	got, err := fetchComments(t.Context(), server.URL, 11, 42, "dirty")
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal("alice", got[0].Responder)
	assert.False(sawLegacy, "dirty jobs must not fetch legacy comments for the base commit")
}

func TestFetchJob(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		jobs       []storage.ReviewJob
		wantErr    bool
		wantErrMsg string
	}{
		{
			name:       "success",
			statusCode: http.StatusOK,
			jobs: []storage.ReviewJob{{
				ID:     42,
				Status: storage.JobStatusDone,
				Agent:  "test",
			}},
		},
		{
			name:       "not found",
			statusCode: http.StatusOK,
			jobs:       []storage.ReviewJob{},
			wantErr:    true,
			wantErrMsg: "not found",
		},
		{
			name:       "server error",
			statusCode: http.StatusInternalServerError,
			wantErr:    true,
			wantErrMsg: "server error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
				if tt.statusCode == http.StatusOK {
					clitest.WriteJobs(w, tt.jobs)
				}
			}))
			defer ts.Close()
			clitest.PatchServerAddr(t, ts.URL)

			job, err := fetchJob(t.Context(), ts.URL, 42)

			if tt.wantErr {
				require.Error(t, err, "expected error")
				assert.Contains(t, err.Error(), tt.wantErrMsg, "unexpected error")
				return
			}

			require.NoError(t, err)
			assert.EqualValues(t, 42, job.ID)
		})
	}
}

func TestFetchJobCanceledContextDoesNotRetryRecovery(t *testing.T) {
	var recoveryAttempted atomic.Bool
	patchFixDaemonRetryForTest(t, func() error {
		recoveryAttempted.Store(true)
		return nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := fetchJob(ctx, "http://127.0.0.1:1", 42)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, recoveryAttempted.Load(), "unexpected daemon recovery attempt")
}

func TestFetchReview(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		review     *storage.Review
		wantErr    bool
		wantErrMsg string
	}{
		{
			name:       "success",
			statusCode: http.StatusOK,
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Analysis output here"),
				JobID:       42,
				Output:      "Analysis output here",
			},
		},
		{
			name:       "server error",
			statusCode: http.StatusInternalServerError,
			wantErr:    true,
			wantErrMsg: "server error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/review", r.URL.Path)
				assert.Equal(t, "42", r.URL.Query().Get("job_id"))

				w.WriteHeader(tt.statusCode)
				if tt.review != nil {
					clitest.WriteJSON(w, tt.review)
				}
			}))
			defer ts.Close()
			clitest.PatchServerAddr(t, ts.URL)

			review, err := fetchReview(t.Context(), ts.URL, 42)

			if tt.wantErr {
				require.Error(t, err, "expected error")
				assert.Contains(t, err.Error(), tt.wantErrMsg, "unexpected error")
				return
			}

			require.NoError(t, err, "fetchReview")
			assert.Equal(t, review.JobID, tt.review.JobID)
			assert.Equal(t, review.Output, tt.review.Output)
		})
	}
}

func TestFetchReviewDeadlineExceededDoesNotRetryRecovery(t *testing.T) {
	var recoveryAttempted atomic.Bool
	patchFixDaemonRetryForTest(t, func() error {
		recoveryAttempted.Store(true)
		return nil
	})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer ts.Close()
	clitest.PatchServerAddr(t, ts.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	_, err := fetchReview(ctx, ts.URL, 42)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, recoveryAttempted.Load(), "unexpected daemon recovery attempt")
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

func TestFixSingleJob(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	cmd, output := clitest.NewTestCmd(t)

	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
	}

	tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
	err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
	require.NoError(t, err, "fixSingleJob")

	// Verify output contains expected content
	outputStr := output.String()
	assert.Contains(t, outputStr, "Issues")
}

// If the direct command path forgets to thread global policy into its builder,
// unit-level formatting can pass while the actual fix agent never receives it.
func TestFixSingleJobPassesGlobalFixGuidelinesToAgent(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`fix_guidelines = "Direct policy sentinel"`), 0o600))
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := clitest.NewTestCmd(t)
	require.NoError(t, fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, fixOptions{agentName: "test", reasoning: "fast"}, tracker))

	calls := tester.Calls()
	require.NotEmpty(t, calls)
	assert.Contains(t, calls[0].Prompt, "Direct policy sentinel")
}

func TestFixSingleJobPassesReviewedRefToAgent(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "## Issues\n- Restore removed behavior",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, GitRef: "abc123def456"}})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := clitest.NewTestCmd(t)
	require.NoError(t, fixSingleJob(
		cmd, singleCheckoutRoots(repo.Dir), 99,
		fixOptions{agentName: "test", reasoning: "fast"}, tracker,
	))

	calls := tester.Calls()
	require.NotEmpty(t, calls)
	assert.Contains(t, calls[0].Prompt, "Reviewed git ref: \"abc123def456\".")
}

// If the batch production path omits policy routing, batch fixes behave
// differently from direct fixes despite sharing the same global setting.
func TestProcessFixBatchPassesGlobalFixGuidelinesToAgent(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`fix_guidelines = "Batch policy sentinel"`), 0o600))
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := clitest.NewTestCmd(t)
	roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
	require.NoError(t, processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, fixOptions{agentName: "test", reasoning: "fast"}, tracker))

	calls := tester.Calls()
	require.NotEmpty(t, calls)
	assert.Contains(t, calls[0].Prompt, "Batch policy sentinel")
}

func TestFixBatchDropsSeverityFilterOnlyForTaskJobs(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	jobs := map[string]storage.ReviewJob{
		"10": {ID: 10, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeTask},
		"20": {ID: 20, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview},
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithReview(10, "Rename the helper").
		WithReview(20, "Low: typo in a comment").
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			var found []storage.ReviewJob
			if job, ok := jobs[r.URL.Query().Get("id")]; ok {
				found = append(found, job)
			}
			clitest.WriteJobs(w, found)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }).
		WithHandler("/api/review/close", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }).
		Build()
	var prompts []string
	fixAgent := &agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
			prompts = append(prompts, prompt)
			return "No change needed.", nil
		},
	}
	cmd, _ := clitest.NewTestCmd(t)

	err := processFixBatch(t.Context(), cmd, cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}, []int64{10, 20}, 1,
		fixOptions{agentName: "test", minSeverity: "high"}, &fixSessionTracker{base: fixAgent, out: io.Discard})

	require.NoError(t, err)
	require.Len(t, prompts, 2)
	assert.Contains(t, prompts[0], "Rename the helper")
	assert.NotContains(t, prompts[0], "Severity filter:")
	assert.Contains(t, prompts[1], "typo in a comment")
	assert.Contains(t, prompts[1], "Severity filter:")
}

func TestFixReviewOutcome(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	for _, tc := range []struct {
		name, report, minSeverity        string
		batch, guidelines, closed, close bool
		enqueueStatus                    int
		quiet, commentFails, hook        bool
	}{
		{name: "enqueue rejected", enqueueStatus: http.StatusBadRequest},
		{name: "enqueue rejected with hook", hook: true, enqueueStatus: http.StatusBadRequest},
		{name: "batch enqueue rejected", batch: true, quiet: true, enqueueStatus: http.StatusBadRequest},
		{name: "enqueue and comment rejected", guidelines: true, commentFails: true, enqueueStatus: http.StatusBadRequest},
		{name: "review skipped", enqueueStatus: http.StatusOK, close: true},
		{name: "single", report: "Could not find the code."},
		{name: "closed review", closed: true, report: "Could not find the code."},
		{name: "batch declined", batch: true, guidelines: true, report: "Skipped job 99."},
		{name: "low threshold", minSeverity: "low", report: config.SeverityThresholdMarker},
		{name: "below threshold", minSeverity: "high", report: config.SeverityThresholdMarker, close: true},
		{name: "batch below threshold", batch: true, minSeverity: "high", report: config.SeverityThresholdMarker, close: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			failed := "F"
			var operations []string
			var commentBody []byte
			_ = clitest.NewMockDaemonBuilder(t).
				WithReview(99, "Finding").
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("git_ref") {
						clitest.WriteJobs(w, nil)
						return
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed, Closed: &tc.closed}})
				}).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
					operations = append(operations, "enqueue")
					w.WriteHeader(tc.enqueueStatus)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
				}).
				WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
					operations = append(operations, "comment")
					commentBody, _ = io.ReadAll(r.Body)
					if tc.commentFails {
						http.Error(w, "comment unavailable", http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusCreated)
				}).
				WithHandler("/api/review/close", func(w http.ResponseWriter, _ *http.Request) {
					operations = append(operations, "close")
					w.WriteHeader(http.StatusOK)
				}).
				Build()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			if tc.guidelines {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`fix_guidelines = "Verify before editing"`), 0o600))
			}

			fixAgent := &agent.FakeAgent{
				NameStr: "test",
				ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
					if tc.enqueueStatus != 0 {
						repo.Run("commit", "--allow-empty", "-m", "fix")
						if tc.hook {
							repo.WriteHook(githook.GeneratePostCommit())
						}
					}
					return tc.report, nil
				},
			}
			cmd, output := clitest.NewTestCmd(t)
			opts := fixOptions{agentName: "test", minSeverity: tc.minSeverity, quiet: tc.quiet}
			tracker := &fixSessionTracker{base: fixAgent, out: io.Discard}
			var err error
			if tc.batch {
				roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
				err = processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, opts, tracker)
			} else {
				err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
			}
			require.NoError(t, err)

			var request struct {
				Comment string `json:"comment"`
			}
			require.NoError(t, json.Unmarshal(commentBody, &request))
			assert := assert.New(t)
			if tc.enqueueStatus != 0 {
				require.NotEmpty(t, operations)
				assert.Equal("enqueue", operations[0])
				operations = operations[1:]
			}
			if tc.close {
				assert.Equal([]string{"comment", "close"}, operations)
			} else if tc.closed {
				assert.Equal([]string{"comment"}, operations)
				assert.Contains(output.String(), "Job 99 left closed")
				assert.NotContains(output.String(), "left open")
			} else {
				assert.Equal([]string{"comment"}, operations)
				assert.Contains(output.String(), "Job 99 left open")
			}
			if tc.enqueueStatus != 0 {
				fixSHA := gitrepo.ShortSHA(repo.Run("rev-parse", "HEAD"))
				assert.Contains(request.Comment, fixSHA)
				if !tc.close {
					assert.Contains(output.String(), "could not enqueue review for fix commit "+fixSHA)
				}
				return
			}
			assert.Contains(request.Comment, "No changes applied")
			assert.Contains(request.Comment, tc.report)
			assert.NotContains(request.Comment, "Fix applied")
		})
	}
}

func TestProcessFixBatchCommentFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		guidelines bool
		wantClose  int32
	}{
		{name: "with guidelines", guidelines: true},
		{name: "without guidelines", wantClose: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			failed := "F"
			var commentCalls atomic.Int32
			var closeCalls atomic.Int32
			_ = clitest.NewMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed}}).
				WithReview(99, "Finding").
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
				}).
				WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
					commentCalls.Add(1)
					http.Error(w, "comment unavailable", http.StatusInternalServerError)
				}).
				WithHandler("/api/review/close", func(w http.ResponseWriter, _ *http.Request) {
					closeCalls.Add(1)
					w.WriteHeader(http.StatusOK)
				}).
				Build()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			if tc.guidelines {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`fix_guidelines = "Verify before editing"`), 0o600))
			}

			fixAgent := &agent.FakeAgent{
				NameStr: "test",
				ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
					repo.CommitFile("fix.txt", "fixed", "Fix finding")
					return "fix complete", nil
				},
			}
			cmd, _ := clitest.NewTestCmd(t)
			roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
			err := processFixBatch(
				t.Context(), cmd, roots, []int64{99}, 0,
				fixOptions{agentName: "test", quiet: true},
				&fixSessionTracker{base: fixAgent, out: io.Discard},
			)
			require.NoError(t, err)

			assert.EqualValues(t, 1, commentCalls.Load())
			assert.Equal(t, tc.wantClose, closeCalls.Load())
		})
	}
}

// If a mixed policy-aware batch labels every job from the aggregate commit
// result, a skipped job is falsely recorded as having changes applied.
func TestProcessFixBatchUsesNeutralStatusForMixedPolicyOutcome(t *testing.T) {
	dataDir := t.TempDir()
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	failed := "F"
	comments := make(map[int64]string)
	var decodeErr error
	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{
			{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed},
			{ID: 100, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed},
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			jobID := int64(99)
			if r.URL.Query().Get("job_id") == "100" {
				jobID = 100
			}
			clitest.WriteJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Finding"), JobID: jobID, Output: "Finding",
			})
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				JobID   int64  `json:"job_id"`
				Comment string `json:"comment"`
			}
			decodeErr = json.NewDecoder(r.Body).Decode(&request)
			comments[request.JobID] = request.Comment
			w.WriteHeader(http.StatusCreated)
		}).
		Build()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`fix_guidelines = "Verify before editing"`), 0o600))

	fixAgent := &agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
			require.NoError(t, os.WriteFile(filepath.Join(repoPath, "fix.txt"), []byte("fixed\n"), 0o644))
			for _, args := range [][]string{{"add", "fix.txt"}, {"commit", "-m", "fix: apply batch change"}} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repoPath
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "git %v: %s", args, output)
			}
			return "Job 99 fixed.\nJob 100 skipped because no change was warranted.", nil
		},
	}
	cmd, _ := clitest.NewTestCmd(t)
	roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
	err := processFixBatch(
		t.Context(), cmd, roots, []int64{99, 100}, 0,
		fixOptions{agentName: "test", quiet: true},
		&fixSessionTracker{base: fixAgent, out: io.Discard},
	)
	require.NoError(t, err)
	require.NoError(t, decodeErr)

	require.Len(t, comments, 2)
	for _, comment := range comments {
		assert.Contains(t, comment, "Batch outcome recorded")
		assert.Contains(t, comment, "Job 99 fixed.")
		assert.Contains(t, comment, "Job 100 skipped")
		assert.NotContains(t, comment, "Changes applied")
	}
}

// If either agent-running path ignores a global parse error, users can get a
// panic or an unguided fix instead of an actionable configuration failure.
func TestFixFlowsRejectMalformedGlobalBeforeAgent(t *testing.T) {
	for _, mode := range []string{"direct", "batch"} {
		t.Run(mode, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			configPath := filepath.Join(dataDir, "config.toml")
			require.NoError(t, os.WriteFile(configPath, []byte(`fix_guidelines = [`), 0o600))
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
				ReviewOutput: "## Issues\n- Found minor issue",
				OnJobs: func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
				},
			})
			clitest.PatchServerAddr(t, ts.URL)

			tester := agent.NewTestAgent()
			tracker := &fixSessionTracker{base: tester, out: io.Discard}
			cmd, _ := clitest.NewTestCmd(t)
			var err error
			if mode == "direct" {
				err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, fixOptions{agentName: "test"}, tracker)
			} else {
				roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
				err = processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, fixOptions{agentName: "test"}, tracker)
			}

			require.ErrorContains(t, err, configPath)
			assert.Empty(t, tester.Calls())
		})
	}
}

func TestFixSingleJobRecoversPostFixDaemonCalls(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	originalAgent, err := agent.Get("test")
	require.NoError(t, err, "get test agent")
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
			fixPath := filepath.Join(repoPath, "fix.txt")
			if err := os.WriteFile(fixPath, []byte("fixed\n"), 0o644); err != nil {
				return "", fmt.Errorf("write fix: %w", err)
			}
			cmd := exec.CommandContext(t.Context(), "git", "add", "fix.txt")
			cmd.Dir = repoPath
			if out, err := cmd.CombinedOutput(); err != nil {
				return "", fmt.Errorf("git add: %w (%s)", err, out)
			}
			cmd = exec.CommandContext(t.Context(), "git", "commit", "-m", "fix: apply retry test")
			cmd.Dir = repoPath
			if out, err := cmd.CombinedOutput(); err != nil {
				return "", fmt.Errorf("git commit: %w (%s)", err, out)
			}
			return "applied fix", nil
		},
	})
	t.Cleanup(func() {
		agent.Register(originalAgent)
	})

	deadURL := "http://127.0.0.1:1"
	var enqueueCount atomic.Int32
	var commentCount atomic.Int32
	var closeCount atomic.Int32
	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			clitest.WriteJobs(w, nil)
		case "/api/enqueue":
			enqueueCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		case "/api/comment":
			commentCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		case "/api/comments":
			clitest.WriteJSON(w, map[string]any{"responses": []any{}})
		case "/api/review/close":
			closeCount.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	var ensureCalls atomic.Int32
	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})

	var daemonDead atomic.Bool
	hijackAndClose := func(w http.ResponseWriter) {
		hj, ok := w.(http.Hijacker)
		if ok {
			conn, _, _ := hj.Hijack()
			if conn != nil {
				conn.Close()
			}
		}
	}
	deadHandler := func(w http.ResponseWriter, r *http.Request) {
		hijackAndClose(w)
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if daemonDead.Load() {
				hijackAndClose(w)
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("## Issues\n- Found minor issue"), Output: "## Issues\n- Found minor issue",
			})
			// Simulate daemon death after responding
			daemonDead.Store(true)
			clitest.RemoveAllDaemonFiles(t)
			lifecycle.ServerAddr = deadURL
		}).
		WithHandler("/api/enqueue", deadHandler).
		WithHandler("/api/comment", deadHandler).
		WithHandler("/api/comments", deadHandler).
		WithHandler("/api/review/close", deadHandler).
		Build()

	cmd, output := clitest.NewTestCmd(t)

	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
	}

	base, err := resolveFixAgent(repo.Dir, opts)
	require.NoError(t, err, "resolveFixAgent")
	tracker := &fixSessionTracker{base: base, out: io.Discard}
	err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
	require.NoError(t, err, "fixSingleJob")

	outputStr := output.String()
	assert.NotEqual(t, 0, ensureCalls.Load(), "expected daemon recovery to be attempted")
	assert.NotContains(t, outputStr, "Warning: could not enqueue review for fix commit")
	assert.NotContains(t, outputStr, "Warning: could not add response to job")
	assert.NotContains(t, outputStr, "Warning: could not close job")
	assert.EqualValues(t, 1, enqueueCount.Load())
	assert.EqualValues(t, 1, commentCount.Load())
	assert.EqualValues(t, 1, closeCount.Load())
}

func TestFixJobNotComplete(t *testing.T) {
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, map[string]any{
				"jobs": []storage.ReviewJob{{
					ID:     99,
					Status: storage.JobStatusRunning, // Not complete
					Agent:  "test",
				}},
			})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	cmd, _ := clitest.NewTestCmd(t)

	tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
	err := fixSingleJob(cmd, singleCheckoutRoots(t.TempDir()), 99, fixOptions{agentName: "test"}, tracker)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not complete")
}

func TestFixCmdFlagValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "--goal with --list",
			args:    []string{"--goal", "--list"},
			wantErr: "--goal cannot be used with --list or --plan-only",
		},
		{
			name:    "--goal with --plan-only",
			args:    []string{"--goal", "--plan-only"},
			wantErr: "--goal cannot be used with --list or --plan-only",
		},
		{
			name:    "--all-branches with positional args",
			args:    []string{"--all-branches", "123"},
			wantErr: "--all-branches cannot be used with positional job IDs",
		},
		{
			name:    "--branch with positional args",
			args:    []string{"--branch", "main", "123"},
			wantErr: "--branch cannot be used with positional job IDs",
		},
		{
			name:    "--newest-first with positional args",
			args:    []string{"--newest-first", "123"},
			wantErr: "--newest-first cannot be used with positional job IDs",
		},
		{
			name:    "--all-branches with --branch",
			args:    []string{"--all-branches", "--branch", "main"},
			wantErr: "--all-branches and --branch are mutually exclusive",
		},
		{
			name:    "--batch with explicit IDs and --branch",
			args:    []string{"--batch", "--branch", "main", "123"},
			wantErr: "--branch cannot be used with positional job IDs",
		},
		{
			name:    "--batch with explicit IDs and --all-branches",
			args:    []string{"--batch", "--all-branches", "123"},
			wantErr: "--all-branches cannot be used with positional job IDs",
		},
		{
			name:    "--batch with explicit IDs and --newest-first",
			args:    []string{"--batch", "--newest-first", "123"},
			wantErr: "--newest-first cannot be used with positional job IDs",
		},
		{
			name:    "--list with positional args",
			args:    []string{"--list", "123"},
			wantErr: "--list cannot be used with positional job IDs",
		},
		{
			name:    "--resume-session with an empty ID",
			args:    []string{"--resume-session= "},
			wantErr: "--resume-session requires a non-empty session ID",
		},
		{
			name:    "--resume-session with a CLI option as ID",
			args:    []string{"--resume-session=--last"},
			wantErr: "--resume-session requires an ID without a leading dash or control characters",
		},
		{
			name:    "--resume-session with a terminal escape in the ID",
			args:    []string{"--resume-session", "existing\x1b[2J"},
			wantErr: "--resume-session requires an ID without a leading dash or control characters",
		},
		{
			name:    "--resume-session with --list",
			args:    []string{"--resume-session", "existing", "--list"},
			wantErr: "--resume-session cannot be used with --list or --plan-only",
		},
		{
			name:    "--resume-session with --plan-only",
			args:    []string{"--resume-session", "existing", "--plan-only"},
			wantErr: "--resume-session cannot be used with --list or --plan-only",
		},
		{
			name:    "--list with --batch",
			args:    []string{"--list", "--batch"},
			wantErr: "--list and --batch are mutually exclusive",
		},
		{
			name:    "--batch with --batch-size",
			args:    []string{"--batch", "--batch-size", "5"},
			wantErr: "--batch and --batch-size are mutually exclusive",
		},
		{
			name:    "--list with --batch-size",
			args:    []string{"--list", "--batch-size", "5"},
			wantErr: "--list and --batch-size are mutually exclusive",
		},
		{
			name:    "--batch-size below one",
			args:    []string{"--batch-size", "0"},
			wantErr: "--batch-size must be >= 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := FixCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			require.Error(t, err, "expected error")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestFixAllBranchesDiscovery(t *testing.T) {
	// --all-branches alone should pass validation and
	// route through open discovery.
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, nil)
	}))

	cmd := FixCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"--all-branches"})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestRunFixOpen(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	t.Run("no open jobs", func(t *testing.T) {
		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				assert.Equal(t, "done", q.Get("status"))
				assert.Equal(t, "false", q.Get("closed"))
				clitest.WriteJobs(w, nil)
			}).
			Build()

		out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test"})
		require.NoError(t, err, "runFixOpen")
		assert.Contains(t, out, "No open jobs found")
	})

	t.Run("finds and processes open jobs", func(t *testing.T) {
		var reviewCalls atomic.Int32
		passVerdict := "P"
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &passVerdict},
		}}}

		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				clitest.WriteJSON(w, findingsReview)
			}).
			Build()

		out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err, "runFixOpen")
		assert.Contains(t, out, "Found 2 open job(s)")
		assert.EqualValues(t, int64(2), reviewCalls.Load())
		assert.NotContains(t, jobs.fetchedIDs(), int64(30), "passed review should not be fetched for fixing")
	})

	t.Run("passes branch filter to API", func(t *testing.T) {
		var gotBranch string
		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("closed") == "false" {
					gotBranch = r.URL.Query().Get("branch")
				}
				clitest.WriteJobs(w, nil)
			}).
			Build()

		_, err := runFixOpenIn(t, repo.Dir, "feature-branch", false, true, false, fixOptions{agentName: "test"})
		require.NoError(t, err, "runFixOpen")
		assert.Equal(t, "feature-branch", gotBranch)
	})

	t.Run("server error", func(t *testing.T) {
		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("db error"))
			}).
			Build()

		_, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test"})
		require.Error(t, err, "expected error on server failure")
		assert.Contains(t, err.Error(), "server error")
	})

	t.Run("all-branches includes jobs from other branches", func(t *testing.T) {
		// The repo is on its default branch (e.g. "master"). Jobs from
		// "other-branch" should still be discovered when branch==""
		// (all-branches mode) — review.FilterReachableJobs must be skipped.
		var reviewCalls atomic.Int32
		jobs := &fixJobsAPI{
			pages: [][]storage.ReviewJob{{
				{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: "other-branch", GitRef: "dirty", JobType: storage.JobTypeDirty, Verdict: &failVerdict},
				{ID: 31, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: "yet-another", GitRef: "dirty", JobType: storage.JobTypeDirty, Verdict: &failVerdict},
			}},
			checkQuery: func(q neturl.Values) {
				assert.Empty(t, q.Get("branch"), "all-branches should not send branch filter")
			},
		}

		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				clitest.WriteJSON(w, findingsReview)
			}).
			Build()

		out, err := runFixOpenIn(t, repo.Dir, "", true, false, false, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err, "runFixOpen all-branches")
		assert.Contains(t, out, "Found 2 open job(s)")
		assert.GreaterOrEqual(t, reviewCalls.Load(), int32(2),
			"should process jobs from other branches")
	})

	t.Run("explicit branch filters by branch field", func(t *testing.T) {
		// When branch="target-branch", only jobs with that branch
		// should survive review.FilterReachableJobs (branchOnly path).
		var reviewCalls atomic.Int32
		jobs := &fixJobsAPI{
			pages: [][]storage.ReviewJob{{
				{ID: 40, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: "target-branch", GitRef: "dirty", JobType: storage.JobTypeDirty, Verdict: &failVerdict},
				{ID: 41, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: "wrong-branch", GitRef: "dirty", JobType: storage.JobTypeDirty, Verdict: &failVerdict},
			}},
			checkQuery: func(q neturl.Values) {
				assert.Equal(t, "target-branch", q.Get("branch"))
			},
		}

		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				clitest.WriteJSON(w, findingsReview)
			}).
			Build()

		out, err := runFixOpenIn(t, repo.Dir, "target-branch", false, true, false, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err, "runFixOpen with explicit branch")
		// Only job 40 matches; job 41 has wrong branch
		assert.Contains(t, out, "Found 1 open job(s)")
		assert.Equal(t, int32(1), reviewCalls.Load())
	})
}

func TestRunFixOpenOrdering(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	build := func() {
		// Return newest first (as the API does)
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		}}}
		clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				clitest.WriteJSON(w, findingsReview)
			}).
			Build()
	}

	t.Run("oldest first by default", func(t *testing.T) {
		build()

		out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err)

		assert.Contains(t, out, "[10 20 30]")
	})

	t.Run("newest first with flag", func(t *testing.T) {
		build()

		out, err := runFixOpenIn(t, repo.Dir, "", false, false, true, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err)

		assert.Contains(t, out, "[30 20 10]")
	})
}

func TestRunFixOpenRequery(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	// The second query sees a new job; the third sees nothing new.
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{
		{
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		},
		{
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		},
	}}
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		Build()

	out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
	require.NoError(t, err)

	assert.Contains(t, out, "Found 1 open job(s)")
	assert.Contains(t, out, "Found 1 new open job(s)")
	assert.Equal(t, 3, jobs.queryCount())
}

func TestRunFixOpenRecoversFromDaemonRestartOnRequery(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	deadURL := "http://127.0.0.1:1"
	var recoveryQueryCount atomic.Int32
	recoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			q := r.URL.Query()
			if q.Get("closed") == "false" && q.Get("limit") == "0" {
				if recoveryQueryCount.Add(1) == 1 {
					clitest.WriteJobs(w, []storage.ReviewJob{
						{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
						{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
					})
					return
				}
				clitest.WriteJobs(w, nil)
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{
				{ID: 20, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch},
			})
		case "/api/review":
			clitest.WriteJSON(w, findingsReview)
		case "/api/comment":
			w.WriteHeader(http.StatusCreated)
		case "/api/review/close":
			w.WriteHeader(http.StatusOK)
		case "/api/ping":
			clitest.WriteJSON(w, daemonapi.PingInfo{OK: true, Service: "roborev", Version: version.Version})
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	var ensureCalls atomic.Int32
	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		lifecycle.ServerAddr = recoveryServer.URL
		return nil
	})

	var openQueryCount atomic.Int32
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("closed") == "false" && q.Get("limit") == "0" {
				openQueryCount.Add(1)
				clitest.WriteJobs(w, []storage.ReviewJob{
					{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
				})
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{
				{ID: 10, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch},
			})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			// Simulate daemon death: remove runtime file so
			// GetDaemonEndpoint falls back to ServerAddr, then
			// point ServerAddr at a dead address.
			clitest.RemoveAllDaemonFiles(t)
			lifecycle.ServerAddr = deadURL
		}).
		Build()

	out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
	require.NoError(t, err)

	assert.NotZero(t, ensureCalls.Load(), "expected daemon recovery to be attempted")
	assert.Contains(t, out, "Found 1 open job(s)")
	assert.Contains(t, out, "Found 1 new open job(s)")
}

func TestFixJobDirectUnbornHead(t *testing.T) {
	t.Run("agent creates first commit", func(t *testing.T) {
		// A fresh repository has no commits (unborn HEAD).
		dir := clitest.NewGitRepo(t).Dir

		ag := &agent.FakeAgent{
			NameStr: "test",
			ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
				// Simulate agent creating the first commit
				if err := os.WriteFile(filepath.Join(repoPath, "fix.txt"), []byte("fixed"), 0o644); err != nil {
					return "", fmt.Errorf("write file: %w", err)
				}
				c := exec.CommandContext(ctx, "git", "add", ".")
				c.Dir = repoPath
				if err := c.Run(); err != nil {
					return "", fmt.Errorf("git add: %w", err)
				}
				c = exec.CommandContext(ctx, "git", "commit", "-m", "first commit")
				c.Dir = repoPath
				if err := c.Run(); err != nil {
					return "", fmt.Errorf("git commit: %w", err)
				}
				return "applied fix", nil
			},
		}

		result, err := fixJobDirect(t.Context(), fixJobParams{
			RepoRoot: dir,
			Agent:    ag,
		}, "fix things")
		require.NoError(t, err, "fixJobDirect: %v")

		assert.True(t, result.CommitCreated)
		assert.False(t, result.NoChanges)
		assert.NotEmpty(t, result.NewCommitSHA)
	})

	t.Run("agent makes no changes on unborn head", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.WriteFile("file.txt", "existing")
		calls := 0

		ag := &agent.FakeAgent{
			NameStr: "test",
			ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
				calls++
				return "nothing to do", nil
			},
		}

		result, err := fixJobDirect(t.Context(), fixJobParams{
			RepoRoot: repo.Dir,
			Agent:    ag,
		}, "fix things")
		require.NoError(t, err, "fixJobDirect: %v")

		assert.Equal(t, 1, calls)
		assert.False(t, result.CommitCreated)
		assert.True(t, result.NoChanges)
	})
}

func TestFixJobDirectExistingEdits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		editPath  string
		wantCalls int
	}{
		{"existing edit", "", 1},
		{"changed content", "file.txt", 2},
		{"submodule edit", "sub/file.txt", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewGitRepo(t)
			repo.CommitFile("file.txt", "original", "base")
			if tc.editPath == "sub/file.txt" {
				sub := clitest.NewGitRepo(t)
				sub.CommitFile("file.txt", "original", "base")
				repo.Run("-c", "protocol.file.allow=always", "submodule", "add", sub.Dir, "sub")
				repo.Run("commit", "-m", "add submodule")
			}
			repo.WriteFile("file.txt", "existing")
			calls := 0
			ag := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
				calls++
				if tc.editPath != "" {
					repo.WriteFile(tc.editPath, "updated")
					return "edited", nil
				}
				return "skipped", nil
			}}
			result, err := fixJobDirect(t.Context(), fixJobParams{RepoRoot: repo.Dir, Agent: ag}, "fix")
			require.NoError(t, err)
			assert.Equal(t, tc.editPath == "", result.NoChanges)
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestRunFixStep_UncommittedChanges(t *testing.T) {
	for _, outcome := range []string{"restored", "restaged", "snapshot error", "other edits remain", "hidden untracked"} {
		t.Run(outcome, func(t *testing.T) {
			repo := clitest.CreateTestRepo(t, map[string]string{"file": "base"})
			hidden := outcome == "hidden untracked"
			if hidden {
				repo.Run("config", "status.showUntrackedFiles", "no")
			} else {
				repo.WriteFile("file", "mine")
			}
			if outcome == "restaged" {
				repo.Run("add", "file")
				repo.Run("restore", "--source=HEAD", "file")
			}
			if outcome == "other edits remain" {
				repo.WriteFile("notes", "mine")
			}
			calls := 0
			ag := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				calls++
				if calls == 1 {
					if outcome == "snapshot error" {
						repo.WriteFile(".git/index", "invalid")
					} else if outcome == "restaged" {
						repo.Run("add", "file")
					} else if hidden {
						repo.WriteFile("new.txt", "fix")
					} else {
						repo.Run("restore", "file")
					}
				}
				return "", nil
			}}
			ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{})
			clitest.PatchServerAddr(t, ts.URL)
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			tracker := &fixSessionTracker{base: ag, out: io.Discard}
			result, err := runFixStep(t.Context(), cmd, tracker, fixOptions{}, ts.URL, false, fixJobParams{RepoRoot: repo.Dir, Agent: ag}, "fix")
			if outcome == "snapshot error" {
				require.ErrorContains(t, err, "snapshot after fix:")
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Equal(outcome == "restaged", result.NoChanges)
			assert.False(result.CommitCreated)
			assert.Equal(outcome != "restored" && outcome != "restaged", strings.Contains(out.String(), "Changes were made but not committed"))
			if hidden {
				assert.Equal(2, calls)
			} else {
				assert.Equal(1, calls)
				if outcome == "restored" {
					assert.NotContains(result.Response("fix", "guidelines"), "left uncommitted")
				}
			}
		})
	}
}

func TestFixJobDirect_CommitScope(t *testing.T) {
	for _, tc := range []struct {
		name, path      string
		existing, retry bool
	}{
		{"new file", "new.txt", false, true},
		{"shared file", "file", true, true},
		{"submodule edit", "sub", true, true},
		{"stage only", "file", true, false},
		{"stage nested repo", "nested", true, false},
		{"submodule", "sub", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.CreateTestRepo(t, map[string]string{"file": "base"})
			repo.WriteFile("private-notes.py", "notes")
			if tc.name == "stage nested repo" {
				sub := clitest.CreateTestRepo(t, map[string]string{"a": "base"})
				repo.Run("clone", sub.Dir, tc.path)
			} else if tc.path == "sub" {
				sub := clitest.CreateTestRepo(t, map[string]string{"a": "base"})
				sub.CommitFile("b", "more", "second")
				repo.Run("-c", "protocol.file.allow=always", "submodule", "add", sub.Dir, "sub")
				repo.Run("commit", "-m", "add submodule")
				repo.WriteFile("sub/notes", "notes")
			} else if tc.existing {
				repo.WriteFile(tc.path, "mine")
			}
			var prompts []string
			ag := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				prompts = append(prompts, prompt)
				if len(prompts) > 1 {
					return config.NoChangesMarker, nil
				}
				switch tc.name {
				case "submodule":
					repo.Run("-C", "sub", "checkout", "HEAD^")
				case "stage only", "stage nested repo":
					repo.Run("add", tc.path)
				case "submodule edit":
					repo.WriteFile("sub/notes", "edited")
				default:
					repo.WriteFile(tc.path, "fix")
				}
				return "", nil
			}}
			result, err := fixJobDirect(t.Context(), fixJobParams{RepoRoot: repo.Dir, Agent: ag}, "fix")
			require.NoError(t, err)
			assert.Equal(t, !tc.retry, result.NoChanges)
			if !tc.retry {
				require.Len(t, prompts, 1)
				return
			}
			require.Len(t, prompts, 2)
			assert.Contains(t, prompts[1], fmt.Sprintf("%q", tc.path))
			assert.NotContains(t, prompts[1], "private-notes.py")
			assert.Equal(t, tc.existing, strings.Contains(prompts[1], "leave the earlier ones uncommitted"))
		})
	}
}

type editingTestAgent struct{ *agent.TestAgent }

func (a editingTestAgent) Review(ctx context.Context, root, sha, prompt string, out io.Writer) (string, error) {
	if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("uncommitted"), 0o644); err != nil {
		return "", err
	}
	return a.TestAgent.Review(ctx, root, sha, prompt, out)
}

func TestFixJobDirect_RetryThreadsCapturedSessionID(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.Run("commit", "--allow-empty", "-m", "base")
	dir := repo.Dir
	tester := editingTestAgent{agent.NewTestAgent()}
	capture := agent.NewSessionCaptureWriter(io.Discard, nil, nil)

	_, err := fixJobDirect(t.Context(), fixJobParams{
		RepoRoot:      dir,
		Agent:         tester,
		Output:        capture,
		FixGuidelines: "Verify before committing.",
	}, "fix things")
	require.NoError(t, err)

	calls := tester.Calls()
	require.Len(t, calls, 2, "fixJobDirect should call Review twice when uncommitted changes remain")
	assert.Empty(t, calls[0].SessionID, "first call is fresh")
	assert.Equal(t, "test-session-1", calls[1].SessionID,
		"retry must resume the first call's session so the tracker captures the latest context")
	assert.Contains(t, calls[1].Prompt, "Verify before committing.")
	assert.Contains(t, calls[1].Prompt, "Check the pending changes against the autofix guidelines")
}

func TestFixJobDirect_SnapshotFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		retry, handoff bool
	}{
		{name: "after fix"},
		{name: "after commit retry", retry: true},
		{name: "after backup inherits a commit", handoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			var committed, queued string
			calls := 0
			ag := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
				calls++
				if calls == 1 && tc.retry {
					return "", os.WriteFile(filepath.Join(repo.Dir, "fix.txt"), []byte("pending"), 0o644)
				}
				if calls == 1 && tc.handoff {
					repo.Run("commit", "--allow-empty", "-m", "partial fix")
					committed = repo.Run("rev-parse", "HEAD")
					return "", errors.New("agent unavailable")
				}
				require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".git", "index"), []byte("invalid index"), 0o600))
				return "done", nil
			}}
			params := fixJobParams{RepoRoot: repo.Dir, Agent: ag, Enqueue: func(sha string) { queued = sha }}
			if tc.handoff {
				params.Failover = func(error) (agent.Agent, io.Writer) { return ag, io.Discard }
			}
			result, err := fixJobDirect(t.Context(), params, "fix things")
			require.ErrorContains(t, err, "snapshot after fix")
			assert.Nil(t, result)
			assert.Equal(t, committed, queued)
		})
	}
}

// If a commit retry replaces the initial fix report, the persisted outcome can
// lose the agent's fixed/skipped disposition.
func TestFixJobDirect_RetryPreservesInitialAndFinalAgentOutput(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	calls := 0
	ag := &agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
			calls++
			if calls == 1 {
				err := os.WriteFile(filepath.Join(repoPath, "fix.txt"), []byte("pending\n"), 0o644)
				return "initial report", err
			}

			for _, args := range [][]string{
				{"add", "fix.txt"},
				{"commit", "-m", "fix: apply reviewed change"},
			} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repoPath
				output, err := cmd.CombinedOutput()
				if err != nil {
					return "", fmt.Errorf("git %v: %w (%s)", args, err, output)
				}
			}
			return "final retry report", nil
		},
	}

	result, err := fixJobDirect(t.Context(), fixJobParams{
		RepoRoot:      repo.Dir,
		Agent:         ag,
		FixGuidelines: "Verify the finding before committing.",
	}, "fix things")
	require.NoError(t, err)

	assert := assert.New(t)
	assert.Equal(2, calls)
	assert.True(result.CommitCreated)
	assert.Contains(result.AgentOutput, "Initial fix report")
	assert.Contains(result.AgentOutput, "initial report")
	assert.Contains(result.AgentOutput, "Commit retry report")
	assert.Contains(result.AgentOutput, "final retry report")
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

func TestQueryOpenJobIDsDeadlineExceededCancelsRequest(t *testing.T) {
	patchFixDaemonRetryForTest(t, func() error {
		return fmt.Errorf("queryOpenJobs should not attempt daemon recovery after request deadline exceeded")
	})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/jobs" {
			http.NotFound(w, r)
			return
		}
		<-r.Context().Done()
	}))
	defer ts.Close()

	oldServerAddr := lifecycle.ServerAddr
	lifecycle.ServerAddr = ts.URL
	t.Cleanup(func() { lifecycle.ServerAddr = oldServerAddr })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	_, err := queryOpenJobs(ctx, "/tmp/repo", "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRunFixList(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	t.Run("finds a committed review from another clone", func(t *testing.T) {
		other := t.TempDir()
		jobs := &fixJobsAPI{
			checkQuery: func(q neturl.Values) {
				assert.Equal(t, "true", q.Get("shared_history"))
			},
			pages: [][]storage.ReviewJob{{
				{ID: 49, RepoPath: other, Branch: "(none)", GitRef: repo.HeadSHA(), Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
				{ID: 42, RepoPath: other, GitRef: repo.HeadSHA(), Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
			}},
		}
		clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(49, "Missing validation").
			WithReview(42, "Missing error handling").
			Build()

		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", false, false, false, false)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Job #42")
		assert.Contains(t, out, "Job #49")
	})

	t.Run("all branches excludes commits missing from this clone", func(t *testing.T) {
		missing := strings.Repeat("a", 40)
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 43, GitRef: missing, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
			{ID: 44, GitRef: repo.HeadSHA() + ".." + missing, Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: new("F")},
		}}}
		clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).Build()

		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "No open jobs found")
		assert.Empty(t, jobs.fetchedIDs())
	})

	t.Run("other clone's review must be on the local branch", func(t *testing.T) {
		other := t.TempDir()
		branch := repo.Run("branch", "--show-current")
		fetched := repo.Run("commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "fetched")
		job := func(id int64, branch, ref string) storage.ReviewJob {
			return storage.ReviewJob{
				ID: id, RepoPath: other, Branch: branch, GitRef: ref,
				Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F"),
			}
		}
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			job(46, branch, repo.HeadSHA()),
			job(47, branch, fetched),
			job(48, "missing-here", repo.HeadSHA()),
		}}}
		clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(46, "Missing error handling").
			Build()

		_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{46}, jobs.fetchedIDs())
	})

	t.Run("keeps this clone's reviews of commits that are gone", func(t *testing.T) {
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 45, RepoPath: repo.Dir + "/", GitRef: strings.Repeat("a", 40), Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
		}}}
		clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(45, "Missing error handling").
			Build()

		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Job #45")
	})

	t.Run("lists open jobs with details", func(t *testing.T) {
		finishedAt := time.Date(2024, 6, 15, 10, 30, 0, 0, time.UTC)
		verdict := "F"

		_ = clitest.NewMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{{
				ID:            42,
				RepoPath:      repo.Dir,
				GitRef:        repo.HeadSHA(),
				Branch:        "feature-branch",
				CommitSubject: "Fix the \u202ewidget",
				Agent:         "claude-code",
				Model:         "claude-3-opus",
				Status:        storage.JobStatusDone,
				JobType:       storage.JobTypeReview,
				FinishedAt:    &finishedAt,
				Verdict:       &verdict,
			}}).
			WithReview(42, "Found \u202e3 issues:\n- Missing error handling\n- Unused variable").
			Build()
			// ServerAddr is patched by DaemonFromHandler called inside Build()

		clitest.Chdir(t, repo.Dir)
		out := clitest.RunForStdout(t, FixCmd(), "--list", "--all-branches")

		// Check header
		assert.Contains(t, out, "Found 1 open job(s):")

		// Check job details are displayed
		assert.Contains(t, out, "Job #42")
		assert.Contains(t, out, "Git Ref:  "+repo.HeadSHA()[:7])
		assert.Contains(t, out, "Branch:   feature-branch")
		assert.Contains(t, out, "Subject:  Fix the widget")
		assert.Contains(t, out, "Agent:    claude-code")
		assert.Contains(t, out, "Model:    claude-3-opus")
		assert.Contains(t, out, "Verdict:  F")
		assert.Contains(t, out, "Summary:  Found 3 issues:")

		// Check usage hints
		assert.Contains(t, out, "roborev fix <job_id>")
		assert.Contains(t, out, "roborev fix\n")
	})

	t.Run("names the type and files of analysis jobs", func(t *testing.T) {
		// Older jobs have no saved analysis type or files.
		prefix := analyze.BuildOutputPrefix("refactor", []string{"a.go", "pkg/b.go"})
		_ = clitest.NewMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{{
				ID:           43,
				RepoPath:     repo.Dir,
				GitRef:       "refactor",
				Agent:        "test",
				Status:       storage.JobStatusDone,
				JobType:      storage.JobTypeTask,
				OutputPrefix: prefix,
			}}).
			WithReview(43, prefix+"**CODE SMELLS:**\n\n- **Severity**:\n\n**Unchecked error in save() loses data**\n\nReturn it.").
			Build()

		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)

		assert.Contains(t, out, "Analysis: refactor\n")
		assert.Contains(t, out, "Files:    a.go, pkg/b.go\n")
		assert.Contains(t, out, "Summary:  **Unchecked error in save() loses data**\n")
		assert.NotContains(t, out, "Git Ref:")
	})

	t.Run("summarizes compact jobs from their header", func(t *testing.T) {
		verdict := "F"
		prefix := buildCompactOutputPrefix(2, "", []int64{1, 2})
		_ = clitest.NewMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{{
				ID:           44,
				RepoPath:     repo.Dir,
				GitRef:       "compact",
				Agent:        "test",
				Status:       storage.JobStatusDone,
				JobType:      storage.JobTypeCompact,
				OutputPrefix: prefix,
				Verdict:      &verdict,
			}}).
			WithReview(44, prefix+"Remaining finding.").
			Build()

		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)

		assert.Contains(t, out, "Summary:  Verified and consolidated 2 open reviews\n")
	})

	t.Run("prints analyzed file names exactly", func(t *testing.T) {
		for _, tc := range []struct {
			name, file, sent, want string
		}{
			{"newline", "a\nb.go", "a\nb.go", "a\nb.go"},
			// The daemon's JSON replaces invalid bytes; the header quotes them.
			{"invalid UTF-8", "a\xff.go", "a\ufffd.go", `"a\xff.go"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prefix := analyze.BuildOutputPrefix("refactor", []string{tc.file})
				_ = clitest.NewMockDaemonBuilder(t).
					WithJobs([]storage.ReviewJob{{
						ID:            45,
						RepoPath:      repo.Dir,
						GitRef:        "refactor",
						Agent:         "test",
						Status:        storage.JobStatusDone,
						JobType:       storage.JobTypeTask,
						AnalysisFiles: []string{tc.sent},
						OutputPrefix:  prefix,
					}}).
					WithReview(45, prefix+"Finding.").
					Build()

				out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
					return runFixList(cmd, "", true, false, false, false)
				})
				require.NoError(t, err)

				assert.Contains(t, out, "Files:    "+tc.want+"\n")
			})
		}
	})

	t.Run("no open jobs", func(t *testing.T) {
		_ = clitest.NewMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{}).
			Build()

		clitest.Chdir(t, repo.Dir)
		out := clitest.RunForStdout(t, FixCmd(), "--list", "--all-branches")
		assert.Equal(t, "No open jobs found.\n", out)
	})

	t.Run("respects newest-first flag", func(t *testing.T) {
		failVerdict := "F"
		// API returns newest first
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
		}}}
		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(30, "findings").
			WithReview(20, "findings").
			WithReview(10, "findings").
			Build()

		_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, true, false)
		})
		require.NoError(t, err, "runFixList: %v")

		assert.Equal(t, []int64{30, 20, 10}, jobs.fetchedIDs())
	})
}

// setupWorktreeMockDaemon sets up a mock daemon that captures the repo query
// param from /api/jobs requests, returning empty results.
func setupWorktreeMockDaemon(t *testing.T) (receivedRepo *string) {
	t.Helper()
	var repo string
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			repo = r.URL.Query().Get("repo")
			assert.Empty(t, r.URL.Query().Get("include_findings"))
			clitest.WriteJobs(w, nil)
		}).
		Build()
	return &repo
}

func TestFixWorktreeRepoResolution(t *testing.T) {
	t.Run("runFixList sends main repo path", func(t *testing.T) {
		receivedRepo := setupWorktreeMockDaemon(t)
		repo, worktreeDir := clitest.SetupWorktree(t)
		clitest.Chdir(t, worktreeDir)

		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		require.NoError(t, runFixList(cmd, "", true, false, false, false))

		require.NotEmpty(t, *receivedRepo, "expected repo param to be sent")
		assert.Equal(t, *receivedRepo, repo.Dir)
	})

	t.Run("runFixOpen sends main repo path", func(t *testing.T) {
		receivedRepo := setupWorktreeMockDaemon(t)
		repo, worktreeDir := clitest.SetupWorktree(t)
		clitest.Chdir(t, worktreeDir)

		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		opts := fixOptions{quiet: true}
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		require.NoError(t, runFixOpen(cmd, "", false, false, false, opts, tracker))

		require.NotEmpty(t, *receivedRepo, "expected repo param to be sent")
		assert.Equal(t, *receivedRepo, repo.Dir)
	})

	t.Run("runFixBatch sends main repo path", func(t *testing.T) {
		receivedRepo := setupWorktreeMockDaemon(t)
		repo, worktreeDir := clitest.SetupWorktree(t)
		clitest.Chdir(t, worktreeDir)

		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		opts := fixOptions{quiet: true}
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		// nil jobIDs triggers discovery via queryOpenJobs
		require.NoError(t, runFixBatch(cmd, nil, "", false, false, false, 0, opts, tracker))

		require.NotEmpty(t, *receivedRepo, "expected repo param to be sent")
		assert.Equal(t, *receivedRepo, repo.Dir)
	})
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

func TestFixSingleJobSkipsPassVerdict(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	var closeCalls atomic.Int32
	var agentCalled atomic.Int32

	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "No issues found.",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	// Wrap the server to track close calls
	wrapper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/review/close" {
			closeCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		// Proxy to the original mock
		proxy, err := http.NewRequestWithContext(t.Context(), r.Method, ts.URL+r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resp, err := http.DefaultClient.Do(proxy)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(wrapper.Close)
	clitest.PatchServerAddr(t, wrapper.URL)

	cmd, output := clitest.NewTestCmd(t)

	// Use a fake agent that tracks invocations
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: "test-pass-skip",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			agentCalled.Add(1)
			return "", nil
		},
	})

	opts := fixOptions{agentName: "test-pass-skip"}

	tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
	err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
	require.NoError(t, err, "fixSingleJob")

	outputStr := output.String()
	assert.Contains(t, outputStr, "review passed, skipping fix")
	assert.EqualValues(t, 0, agentCalled.Load())
	assert.EqualValues(t, 1, closeCalls.Load())
}

func TestFixBatchSkipsPassVerdict(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	var mu sync.Mutex
	var closedJobIDs []int64

	passVerdict := "P"

	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("id") == "10" {
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: 10, Status: storage.JobStatusDone, Agent: "test", Verdict: &passVerdict}})
			} else if q.Get("id") == "20" {
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: 20, Status: storage.JobStatusDone, Agent: "test"}})
			} else {
				clitest.WriteJobs(w, nil)
			}
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			jobID := r.URL.Query().Get("job_id")
			if jobID == "10" {
				clitest.WriteJSON(w, storage.Review{
					VerdictBool: testutil.ReviewFixtureVerdict("No issues found."),
					JobID:       10,
					Output:      "No issues found.",
				})
			} else {
				clitest.WriteJSON(w, storage.Review{
					VerdictBool: testutil.ReviewFixtureVerdict("## Issues\n- Bug in foo.go"),
					JobID:       20,
					Output:      "## Issues\n- Bug in foo.go",
				})
			}
		}).
		WithHandler("/api/review/close", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				JobID int64 `json:"job_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				mu.Lock()
				closedJobIDs = append(closedJobIDs, body.JobID)
				mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		}).
		Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runFixBatch(
			cmd,
			[]int64{10, 20},
			"",
			false, false, false,
			0,
			fixOptions{agentName: "test", reasoning: "fast"},
			&fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard},
		)
	})
	require.NoError(t, err, "runFixBatch: %v")

	assert.Contains(t, out, "Skipping job 10 (review passed)")
	// Job 20 (FAIL) should be processed — its findings should appear
	assert.Contains(t, out, "Bug in foo.go")

	// Verify PASS job 10 was closed during the skip phase
	mu.Lock()
	ids := closedJobIDs
	mu.Unlock()
	assert.True(t, slices.Contains(ids, int64(10)))
}

// TestRunFixBatchRequery verifies that runFixBatch in discovery mode
// (no explicit job IDs) re-queries for open jobs after processing the
// initial set, picking up new jobs that appeared mid-run. This mirrors
// the keep-going behavior of runFixOpen.
func TestRunFixBatchRequery(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{
		{
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		},
		{
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		},
	}}
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		return runFixBatch(cmd, nil, "", false, false, false, 1,
			fixOptions{agentName: "test", reasoning: "fast"}, tracker)
	})
	require.NoError(t, err)

	assert.Equal(t, 3, jobs.queryCount(),
		"expected 3 discovery queries: initial, requery picks up job 20, requery sees nothing")
	assert.Contains(t, out, "Found 1 open job(s)")
	assert.Contains(t, out, "Found 1 new open job(s)")
}

func setupFixErrorMockDaemon(t *testing.T, processedJobs *[]int64, mu *sync.Mutex) {
	t.Helper()
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			jobIDStr := q.Get("id")
			if jobIDStr == "" {
				clitest.WriteJobs(w, nil)
				return
			}
			var id int64
			fmt.Sscanf(jobIDStr, "%d", &id)
			mu.Lock()
			*processedJobs = append(*processedJobs, id)
			mu.Unlock()

			// Job 20 is "running" (not complete), which causes fixSingleJob
			// to return an error.
			status := storage.JobStatusDone
			if id == 20 {
				status = storage.JobStatusRunning
			}
			clitest.WriteJobs(w, []storage.ReviewJob{
				{ID: id, Status: status, Agent: "test"},
			})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		Build()
}

func TestRunFixWithSeenExplicitAbortsOnError(t *testing.T) {
	// Explicit job IDs (seen == nil): failure should return an error
	// so the CLI exits non-zero for scripting/CI reliability.
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	var processedJobs []int64
	var mu sync.Mutex
	setupFixErrorMockDaemon(t, &processedJobs, &mu)

	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		return runFixWithSeen(cmd, []int64{10, 20, 30}, fixOptions{
			agentName: "test",
			reasoning: "fast",
		}, nil, tracker)
	})
	require.Error(t, err, "expected error for explicit job IDs")
	assert.Contains(t, err.Error(), "error fixing job 20")

	// Job 30 should NOT be processed (abort on explicit failure)
	mu.Lock()
	jobs := processedJobs
	mu.Unlock()
	assert.False(t, slices.Contains(jobs, int64(30)))
}

func TestRunFixWithSeenDiscoveryContinuesOnError(t *testing.T) {
	// Discovery mode (seen != nil): failure should warn and continue
	// best-effort so the re-query loop processes remaining jobs.
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	var processedJobs []int64
	var mu sync.Mutex
	setupFixErrorMockDaemon(t, &processedJobs, &mu)

	seen := make(map[int64]bool)
	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		return runFixWithSeen(cmd, []int64{10, 20, 30}, fixOptions{
			agentName: "test",
			reasoning: "fast",
		}, seen, tracker)
	})

	require.NoError(t, err, "runFixWithSeen")

	assert.Contains(t, out, "Warning: error fixing job 20")

	// All three jobs should be attempted
	mu.Lock()
	jobs := processedJobs
	mu.Unlock()
	assert.True(t, slices.Contains(jobs, int64(30)))

	// Failed job should be marked as seen
	assert.True(t, seen[20])
}

func TestRunFixWithSeenDiscoveryAbortsOnConnectionError(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	patchFixDaemonRetryForTest(t, func() error {
		return nil
	})

	deadURL := "http://127.0.0.1:1"
	var daemonDead atomic.Bool
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if daemonDead.Load() {
				// Simulate dead daemon: hijack connection and close it
				hj, ok := w.(http.Hijacker)
				if ok {
					conn, _, _ := hj.Hijack()
					if conn != nil {
						conn.Close()
					}
				}
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 10, Status: storage.JobStatusDone, Agent: "test"}})
			// Simulate daemon death after responding
			daemonDead.Store(true)
			clitest.RemoveAllDaemonFiles(t)
			lifecycle.ServerAddr = deadURL
			lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
				return nil, os.ErrNotExist
			}
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			// Daemon is dead — hijack and close connection
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, _ := hj.Hijack()
				if conn != nil {
					conn.Close()
				}
			}
		}).
		Build()

	seen := make(map[int64]bool)
	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
		return runFixWithSeen(cmd, []int64{10, 20}, fixOptions{
			agentName: "test",
			reasoning: "fast",
		}, seen, tracker)
	})

	require.Error(t, err, "expected connection error in discovery mode")
	if !strings.Contains(err.Error(), "daemon connection lost") {
		require.NoError(t, err)
	}
	assert.Empty(t, seen)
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

func TestRunFixOpenFiltersUnreachableJobs(t *testing.T) {
	repo, worktreeDir := clitest.SetupWorktree(t)

	// Detect the default branch name
	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	// Create a commit only on the main branch (not reachable from worktree)
	repo.Run("checkout", defaultBranch)
	mainOnlySHA := repo.CommitFile(
		"main-only.txt", "content", "main-only commit",
	)

	// The worktree is on wt-branch; commit there.
	wtSHA := (&clitest.GitRepo{Dir: worktreeDir, T: t}).CommitFile("wt-file.txt", "wt", "worktree commit")

	failVerdict := "F"
	// Return jobs for both branches
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 100, Status: storage.JobStatusDone, Agent: "test", GitRef: mainOnlySHA, Branch: "main", JobType: storage.JobTypeReview, Verdict: &failVerdict},
		{ID: 200, Status: storage.JobStatusDone, Agent: "test", GitRef: wtSHA, Branch: "wt-branch", JobType: storage.JobTypeReview, Verdict: &failVerdict},
	}}}

	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		Build()

	// Pass the worktree's branch for API query filtering, matching what
	// the CLI does when neither --all-branches nor --branch is set
	// (effectiveBranch is resolved to the current branch). allBranches
	// is false, so review.FilterReachableJobs uses commit-graph reachability.
	_, runErr := runFixOpenIn(t, worktreeDir, "wt-branch", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
	require.NoError(t, runErr, "runFixOpen")

	// Only the worktree-reachable job (200) should be processed
	ids := jobs.fetchedIDs()
	assert.Contains(t, ids, int64(200),
		"worktree-reachable job should be processed")
	assert.NotContains(t, ids, int64(100),
		"main-only job should be filtered out")
}

// TestRunFixOpenExcludesMergedBranchJobs verifies that roborev fix on
// the main branch does NOT process jobs whose commits were originally
// reviewed on a feature branch, even when those commits are reachable
// from HEAD via a merge. Jobs are scoped by their stored Branch field.
func TestRunFixOpenExcludesMergedBranchJobs(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "initial commit")

	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	// Create a feature branch and commit
	repo.Run("checkout", "-b", "feature/widget")
	featureSHA := repo.CommitFile(
		"widget.txt", "code", "add widget",
	)

	// Switch back to main and merge the feature branch
	repo.Run("checkout", defaultBranch)
	repo.Run("merge", "--no-ff", "feature/widget", "-m", "merge feature")

	failVerdict := "F"
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 300, Status: storage.JobStatusDone, Agent: "test", GitRef: featureSHA, Branch: "feature/widget", JobType: storage.JobTypeReview, Verdict: &failVerdict},
	}}}

	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, findingsReview)
		}).
		Build()

	// Run from main with auto-resolved branch (explicitBranch=false).
	_, runErr := runFixOpenIn(t, repo.Dir, defaultBranch, false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
	require.NoError(t, runErr, "runFixOpen")

	// The feature branch job should NOT be processed — branch
	// scoping excludes jobs from other branches even when the
	// commit is reachable via a merge.
	assert.NotContains(t, jobs.fetchedIDs(), int64(300),
		"feature branch job should be excluded on main")
}

// TestFixCmd_BatchSizeAcceptsBranchFlags asserts that --batch-size is
// treated equivalently to --batch in the validation path: it can be
// combined with --branch / --all-branches / --newest-first without
// being rejected before dispatch. Failures here would surface as an
// error containing "mutually exclusive" or "cannot be used", not the
// downstream daemon error these cases produce when validation passes.
func TestFixCmd_BatchSizeAcceptsBranchFlags(t *testing.T) {
	cases := [][]string{
		{"--batch-size", "5", "--branch", "main"},
		{"--batch-size", "5", "--all-branches"},
		{"--batch-size", "5", "--newest-first"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := FixCmd()
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if err != nil {
				assert.NotContains(t, err.Error(), "mutually exclusive")
				assert.NotContains(t, err.Error(), "cannot be used")
			}
		})
	}
}

func TestFixSingleJobAbortsOnSessionLimit(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})

	originalAgent, err := agent.Get("test")
	require.NoError(t, err, "get test agent")
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			return "", errors.New("simulated claude session cap")
		},
	})
	t.Cleanup(func() { agent.Register(originalAgent) })

	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		ReviewOutput: "## Issues\n- Found issue",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	clitest.PatchServerAddr(t, ts.URL)

	cmd, _ := clitest.NewTestCmd(t)

	resetAt := time.Now().Add(2*time.Hour + 13*time.Minute)
	classifyCalls := 0
	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
		classify: func(_, msg string) agent.LimitClassification {
			classifyCalls++
			return agent.LimitClassification{
				Kind:    agent.LimitKindSession,
				Agent:   "claude-code",
				ResetAt: resetAt,
				Message: msg,
			}
		},
	}

	base, err := resolveFixAgent(repo.Dir, opts)
	require.NoError(t, err, "resolveFixAgent")
	tracker := &fixSessionTracker{base: base, out: io.Discard}
	err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
	require.Error(t, err, "expected abort error, got nil")

	var lim *agentLimitError
	require.ErrorAs(t, err, &lim, "expected agentLimitError, got %T: %v", err, err)

	assert := assert.New(t)
	assert.Equal(agent.LimitKindSession, lim.Classification.Kind)
	assert.Equal(1, classifyCalls, "classifier should be called exactly once")
	assert.Contains(err.Error(), "claude-code")
	assert.Contains(err.Error(), "session limit")
}

func TestRunFixBatchAbortsOnQuotaError(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})

	originalAgent, err := agent.Get("test")
	require.NoError(t, err, "get test agent")
	agentCalls := 0
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			agentCalls++
			return "", errors.New("agent failed: you have exhausted your capacity")
		},
	})
	t.Cleanup(func() { agent.Register(originalAgent) })

	var mu sync.Mutex
	var reviewedJobIDs []int64
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			switch id {
			case "10", "20":
				idNum := int64(10)
				if id == "20" {
					idNum = 20
				}
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: idNum, Status: storage.JobStatusDone, Agent: "test"}})
			default:
				clitest.WriteJobs(w, nil)
			}
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			jobID := r.URL.Query().Get("job_id")
			mu.Lock()
			switch jobID {
			case "10":
				reviewedJobIDs = append(reviewedJobIDs, 10)
			case "20":
				reviewedJobIDs = append(reviewedJobIDs, 20)
			}
			mu.Unlock()
			clitest.WriteJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("## Issues\n- Bug"),
				JobID:       10,
				Output:      "## Issues\n- Bug",
			})
		}).
		Build()

	classifyCalls := 0
	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
		classify: func(_, msg string) agent.LimitClassification {
			classifyCalls++
			return agent.LimitClassification{
				Kind:        agent.LimitKindQuota,
				Agent:       "gemini",
				CooldownFor: 30 * time.Minute,
				Message:     msg,
			}
		},
	}

	base, err := resolveFixAgent(repo.Dir, opts)
	require.NoError(t, err, "resolveFixAgent")

	_, err = clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		// batchSize=1 forces one job per agent call. With batchSize=0,
		// runFixBatch may pack both jobs into a single batch, making
		// agentCalls=1 ambiguous between "aborted before second batch"
		// and "both jobs in one batch". batchSize=1 is unambiguous.
		return runFixBatch(
			cmd,
			[]int64{10, 20},
			"",
			false, false, false,
			1,
			opts,
			&fixSessionTracker{base: base, out: io.Discard},
		)
	})
	require.Error(t, err, "expected batch to abort with agentLimitError")

	var lim *agentLimitError
	require.ErrorAs(t, err, &lim, "expected agentLimitError, got %T: %v", err, err)

	assert := assert.New(t)
	assert.Equal(agent.LimitKindQuota, lim.Classification.Kind)
	assert.Equal(1, classifyCalls, "classifier should be called exactly once")
	// agentCalls is the load-bearing assertion: with batchSize=1 and two
	// jobs, two agent invocations would mean the loop continued past the
	// abort. Exactly one means the abort short-circuits the second batch.
	assert.Equal(1, agentCalls, "fix agent should be invoked exactly once before abort")
	assert.Contains(err.Error(), "quota limit", "Gemini KindQuota label should be 'quota limit', not 'session limit'")

	// Note: do NOT assert `reviewedJobIDs` does not contain job 20 —
	// runFixBatch prefetches every job's review at the start of the
	// function (before any agent call), so /api/review fires for all
	// queued jobs regardless of when the loop aborts. The agentCalls
	// counter above is the correct measure of abort behavior.
}

func TestRunFixWithSeenDiscoveryAbortsOnAgentLimit(t *testing.T) {
	// Discovery mode (seen != nil) normally warns-and-continues on
	// per-job errors, but agent quota/session-limit aborts must
	// propagate so the re-query loop doesn't keep invoking the
	// exhausted agent.
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})

	originalAgent, err := agent.Get("test")
	require.NoError(t, err, "get test agent")
	agentCalls := 0
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			agentCalls++
			return "", errors.New("agent failed: you have exhausted your capacity")
		},
	})
	t.Cleanup(func() { agent.Register(originalAgent) })

	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			var idNum int64
			switch id {
			case "10":
				idNum = 10
			case "20":
				idNum = 20
			default:
				clitest.WriteJobs(w, nil)
				return
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: idNum, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("## Issues\n- Bug"), Output: "## Issues\n- Bug",
			})
		}).
		Build()

	classifyCalls := 0
	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
		classify: func(_, msg string) agent.LimitClassification {
			classifyCalls++
			return agent.LimitClassification{
				Kind:        agent.LimitKindQuota,
				Agent:       "gemini",
				CooldownFor: 30 * time.Minute,
				Message:     msg,
			}
		},
	}

	seen := make(map[int64]bool)
	_, err = clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		base, baseErr := resolveFixAgent(repo.Dir, opts)
		require.NoError(t, baseErr, "resolveFixAgent")
		tracker := &fixSessionTracker{base: base, out: io.Discard}
		return runFixWithSeen(cmd, []int64{10, 20}, opts, seen, tracker)
	})
	require.Error(t, err, "expected discovery mode to propagate agentLimitError")

	var lim *agentLimitError
	require.ErrorAs(t, err, &lim, "expected agentLimitError, got %T: %v", err, err)

	assert := assert.New(t)
	assert.Equal(agent.LimitKindQuota, lim.Classification.Kind)
	assert.Equal(1, classifyCalls, "classifier should be called exactly once")
	// Load-bearing: only one agent invocation means the abort short-
	// circuited the loop. Two would mean discovery mode demoted the
	// agentLimitError to a warning and continued.
	assert.Equal(1, agentCalls, "fix agent should be invoked exactly once before abort")
	assert.False(seen[20], "second job must not be marked seen after abort")
}

func TestFixJobDirect_RetryCommitError(t *testing.T) {
	for _, outcome := range []string{"committed", "reverted", "uncommitted"} {
		t.Run(outcome, func(t *testing.T) {
			retryErr := errors.New("connection lost")
			repo := clitest.CreateTestRepo(t, map[string]string{"file": "base"})
			calls := 0
			ag := &agent.FakeAgent{
				NameStr: "test",
				ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
					calls++
					if calls == 1 {
						return "applied fix", os.WriteFile(filepath.Join(repoPath, "file"), []byte("fixed"), 0o644)
					}
					switch outcome {
					case "reverted":
						repo.Run("restore", "file")
					case "committed":
						repo.Run("commit", "-am", "fix: apply change")
					}
					return "", retryErr
				},
			}
			var queued string
			var out bytes.Buffer
			result, err := fixJobDirect(t.Context(), fixJobParams{
				RepoRoot: repo.Dir, Agent: ag, Output: &out,
				Enqueue: func(sha string) { queued = sha },
			}, "fix things")
			assert.Equal(t, outcome == "uncommitted", strings.Contains(out.String(), "Warning: Changes were made but not committed. Please review and commit manually."))
			if outcome != "committed" {
				require.ErrorIs(t, err, retryErr)
				assert.Empty(t, queued)
				return
			}
			require.Equal(t, repo.Run("rev-parse", "HEAD"), queued)
			require.NoError(t, err)
			assert.Equal(t, queued, result.NewCommitSHA)
			assert.Contains(t, out.String(), retryErr.Error())
		})
	}
}

func TestFixJobDirect_RetryClassifiesAgentLimit(t *testing.T) {
	// fixJobDirect runs the agent twice when the first call leaves
	// uncommitted changes: once for the fix, once with commit
	// instructions. A quota or session-limit error on that second
	// call must produce *agentLimitError, not a swallowed warning.
	repo := clitest.NewGitRepo(t)
	repo.Run("commit", "--allow-empty", "-m", "base")
	dir := repo.Dir

	calls := 0
	ag := &agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
			calls++
			if calls == 1 {
				// First call: leave an uncommitted change so the retry
				// path is reached.
				return "applied fix", os.WriteFile(
					filepath.Join(repoPath, "dirty.txt"),
					[]byte("uncommitted"),
					0o644,
				)
			}
			// Second call (commit retry): hit a session limit.
			return "", errors.New("simulated claude session cap")
		},
	}

	classifyCalls := 0
	classify := func(_, msg string) agent.LimitClassification {
		classifyCalls++
		return agent.LimitClassification{
			Kind:    agent.LimitKindSession,
			Agent:   "claude-code",
			Message: msg,
		}
	}

	var buf bytes.Buffer
	_, err := fixJobDirect(t.Context(), fixJobParams{
		RepoRoot: dir,
		Agent:    ag,
		Output:   &buf,
		Classify: classify,
	}, "fix things")
	require.Error(t, err, "expected agentLimitError from retry path")

	var lim *agentLimitError
	require.ErrorAs(t, err, &lim, "expected *agentLimitError, got %T: %v", err, err)

	assert := assert.New(t)
	assert.Equal(agent.LimitKindSession, lim.Classification.Kind)
	assert.Equal(2, calls, "agent must be called twice (fix + retry) before abort")
	assert.Equal(1, classifyCalls, "classifier should run once on the retry error")
	assert.Contains(err.Error(), "claude-code")
	assert.Contains(err.Error(), "session limit")
	// The first call left a dirty tree; the abort must still surface
	// the uncommitted-changes warning so the user knows their tree
	// needs attention before re-running after cooldown.
	assert.Contains(
		buf.String(),
		"Changes were made but not committed",
		"limit-abort retry path should still warn about uncommitted changes",
	)
}

func TestCoreActionFixReadAndCommit(t *testing.T) {
	for _, batch := range []bool{false, true} {
		for _, outcome := range []string{"commit", "stdout commit", "quiet commit", "no change"} {
			t.Run(map[bool]string{false: "single", true: "batch"}[batch]+"/"+outcome, func(t *testing.T) {
				clitest.ResetCLIUse(t)
				session.CLIOutputIsTerminal = func(w io.Writer) bool {
					return outcome == "stdout commit" && w == os.Stdout || outcome != "stdout commit" && w == os.Stderr
				}
				t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
				repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
				before := repo.HeadSHA()
				md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
				md.State.Mu.Lock()
				md.State.Jobs[100] = &storage.ReviewJob{ID: 100, GitRef: "def456", JobType: storage.JobTypeReview, Agent: "test", Status: storage.JobStatusDone}
				md.State.Reviews["def456"] = &storage.Review{ID: 2, JobID: 100, Agent: "test", Output: "Finding"}
				md.State.Jobs[99] = &storage.ReviewJob{ID: 99, GitRef: "abc123", JobType: storage.JobTypeReview, Agent: "test", Status: storage.JobStatusDone}
				md.State.Reviews["abc123"] = &storage.Review{ID: 1, JobID: 99, Agent: "test", Output: "Finding"}
				md.State.Mu.Unlock()
				clitest.PatchServerAddr(t, md.Server.URL)
				ep := clitest.MustParseEndpoint(t, md.Server.URL)
				session.CLIUseEndpoint.Store(&ep)
				fixAgent := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, dir, _, _ string, _ io.Writer) (string, error) {
					if outcome == "no change" {
						return "No change needed", nil
					}
					repo.CommitFile("fixed.txt", repo.Run("rev-parse", "HEAD"), "Fix review finding")
					return "Fixed", nil
				}}
				cmd := &cobra.Command{}
				tracker := &fixSessionTracker{base: fixAgent, out: io.Discard}
				opts := fixOptions{agentName: "test", quiet: outcome == "quiet commit", classify: agent.ClassifyLimit}
				var err error
				output, confirmation := clitest.CaptureStdoutStderr(t, func() {
					if batch {
						roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
						err = processFixBatch(t.Context(), cmd, roots, []int64{99, 100}, 1, opts, tracker)
					} else {
						err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
					}
				})
				require.NoError(t, err)
				if outcome != "no change" {
					assert.NotEqual(t, before, repo.HeadSHA())
				}
				if outcome == "quiet commit" {
					assert.Empty(t, output)
					assert.Empty(t, confirmation)
					clitest.DrainCLIReports()
					assert.Empty(t, rec.TelemetryPosts())
					return
				}
				assert.Contains(t, output, "Finding")
				if outcome != "no change" {
					assert.Contains(t, confirmation, "committed successfully")
				}
				var events []string
				if outcome == "stdout commit" {
					events = append(events, "review_viewed")
					if batch {
						events = append(events, "review_viewed")
					}
				}
				if outcome == "commit" {
					events = append(events, "finding_fixed")
					if batch {
						events = append(events, "finding_fixed")
					}
				}
				if len(events) == 0 {
					clitest.DrainCLIReports()
				} else {
					// Action reports cross the mock daemon socket.
					require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == len(events) }, 5*time.Second, 10*time.Millisecond)
				}
				posts := rec.TelemetryPosts()
				require.Len(t, posts, len(events))
				var actualEvents []string
				for _, post := range posts {
					var body struct {
						Event string `json:"event"`
					}
					require.NoError(t, json.Unmarshal([]byte(post.Body), &body))
					actualEvents = append(actualEvents, body.Event)
					assert.JSONEq(t, `{"event":"`+body.Event+`","properties":{"surface":"cli"}}`, post.Body)
				}
				assert.ElementsMatch(t, events, actualEvents)
			})
		}
	}
}

func TestOutsideRepoEmptyHints(t *testing.T) {
	for _, tc := range []struct{ mode, state string }{
		{"open", "singular"},
		{"open", "outside"},
		{"batch", "outside"},
		{"open", "quiet"},
		{"batch", "quiet"},
		{"compact", "quiet"},
		{"open", "inside"},
		{"open", "empty"},
		{"open", "later"},
		{"batch", "later"},
	} {
		t.Run(tc.mode+"/"+tc.state, func(t *testing.T) {
			dir := t.TempDir()
			if tc.state == "inside" {
				dir = clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"}).Dir
			}
			var calls atomic.Int32
			clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				resp := map[string]any{"jobs": []storage.ReviewJob{}}
				if q.Get("id") != "" {
					clitest.WriteJSON(w, resp)
					return
				}
				switch n := calls.Add(1); {
				case tc.state == "later":
					// The first pass finds a job, so the later empty pass prints nothing.
					if n == 1 {
						resp["jobs"] = []storage.ReviewJob{{ID: 1, RepoPath: dir, JobType: storage.JobTypeReview, Verdict: new("F")}}
					}
				case n == 2:
					assert.Equal(t, "done", q.Get("status"))
					assert.Equal(t, "false", q.Get("closed"))
					assert.Equal(t, "1", q.Get("limit"))
					resp["jobs"] = []storage.ReviewJob{{ID: 1, Status: storage.JobStatusDone}}
					resp["stats"], resp["filtered_stats"] = listing.JobStats{Total: new(8), RepoCount: new(8)}, listing.JobStats{Total: new(3), RepoCount: new(3)}
					if tc.state == "singular" {
						resp["filtered_stats"] = listing.JobStats{Total: new(1), RepoCount: new(1)}
					}
					if tc.state == "empty" {
						resp["jobs"] = []storage.ReviewJob{}
						resp["filtered_stats"] = listing.JobStats{Total: new(0), RepoCount: new(0)}
					}
				}
				clitest.WriteJSON(w, resp)
			}).Build()
			var stderr bytes.Buffer
			out, err := clitest.RunWithOutput(t, dir, func(cmd *cobra.Command) error {
				cwd, err := os.Getwd()
				require.NoError(t, err)
				dir = cwd
				cmd.SetErr(&stderr)
				opts := fixOptions{quiet: tc.state == "quiet"}
				switch tc.mode {
				case "open":
					return runFixOpen(cmd, "", true, false, false, opts, &fixSessionTracker{})
				case "batch":
					return runFixBatch(cmd, nil, "", true, false, false, 5, opts, &fixSessionTracker{})
				default:
					return runCompact(cmd, compactOptions{allBranches: true, quiet: opts.quiet})
				}
			})
			if tc.state != "later" {
				require.NoError(t, err)
			}
			want, wantCalls := "", int32(2)
			switch tc.state {
			case "singular":
				want = "hint: no open jobs for repository path " + dir + "; the daemon has completed, unclosed jobs in 1 repo; see roborev repo list, then roborev job list --repo <path> --all-branches\n"
			case "outside":
				want = "hint: no open jobs for repository path " + dir + "; the daemon has completed, unclosed jobs in 3 repos; see roborev repo list, then roborev job list --repo <path> --all-branches\n"
			case "quiet":
				assert.Empty(t, out)
				wantCalls = 1
			case "inside":
				wantCalls = 1
			}
			assert.Equal(t, want, stderr.String())
			assert.Equal(t, wantCalls, calls.Load())
		})
	}
}

func singleCheckoutRoots(dir string) cli.RepoRoots {
	return cli.RepoRoots{WorktreeRoot: dir, MainRepoRoot: dir}
}

func TestFixJobRepository(t *testing.T) {
	repo, worktree := clitest.SetupWorktree(t)
	other := clitest.CreateTestRepo(t, map[string]string{"file": "other"})
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".roborev-id"), []byte("main-checkout"), 0o600))
	for _, checkout := range []*clitest.GitRepo{repo, other} {
		checkout.Run("remote", "add", "origin", "https://example.com/shared.git")
	}
	t.Chdir(worktree)
	for _, args := range [][]string{{"42"}, {"--batch", "42"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var reviews atomic.Int32
			path := other.Dir
			clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					if q.Get("id") == "42" {
						assert.Empty(t, q.Get("shared_history"))
						clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, RepoPath: path, GitRef: "abc123", Status: storage.JobStatusDone}})
						return
					}
					assert.Equal(t, "true", q.Get("shared_history"))
					assert.Equal(t, "main-checkout", config.ResolveRepoIdentity(q.Get("repo"), nil))
					assert.Equal(t, "abc123", q.Get("search"))
					assert.Equal(t, "0", q.Get("limit"))
					clitest.WriteJobs(w, nil)
				}).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					reviews.Add(1)
					clitest.WriteJSON(w, findingsReview)
				}).Build()
			run := func() error {
				cmd := FixCmd()
				cmd.SetArgs(append([]string{"--agent", "test"}, args...))
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				return cmd.ExecuteContext(t.Context())
			}
			require.ErrorContains(t, run(), other.Dir)
			assert.Zero(t, reviews.Load())
			path = filepath.ToSlash(repo.Dir)
			require.NoError(t, run())
			assert.Equal(t, int32(1), reviews.Load())
		})
	}
}

func TestFixBareSiblingWorktrees(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "test"})
	bare, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	repo.Run("clone", "--bare", repo.Dir, bare)
	for _, dir := range []string{first, second} {
		repo.Run("-C", bare, "worktree", "add", "--detach", dir)
	}
	require.True(t, sharesFixRepo(first, second))
}

func TestFixBatchIncompleteJob(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "test"})
	other := clitest.CreateTestRepo(t, map[string]string{"file": "other"})
	t.Chdir(repo.Dir)
	for _, tc := range []struct {
		name    string
		args    []string
		reviews int
		path    string
	}{
		{"failed", []string{"42"}, 0, ""},
		{"continue", []string{"42", "43"}, 1, ""},
		{"quiet warning", []string{"--quiet", "42", "43"}, 0, other.Dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reviews atomic.Int32
			clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					job := storage.ReviewJob{ID: 42, Status: storage.JobStatusFailed}
					if r.URL.Query().Get("id") == "43" {
						job = storage.ReviewJob{ID: 43, RepoPath: tc.path, Status: storage.JobStatusDone}
					}
					clitest.WriteJobs(w, []storage.ReviewJob{job})
				}).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					reviews.Add(1)
					clitest.WriteJSON(w, findingsReview)
				}).Build()
			cmd := FixCmd()
			cmd.SetArgs(append([]string{"--agent", "test", "--batch"}, tc.args...))
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			require.ErrorContains(t, cmd.ExecuteContext(t.Context()), "job 42 is not complete (status: failed)")
			assert.Equal(t, tc.reviews, int(reviews.Load()))
			if tc.path != "" {
				assert.Contains(t, out.String(), tc.path)
			}
		})
	}
}

func TestFixDiscoveryFailure(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "test"})
	t.Chdir(repo.Dir)
	verdict := "F"
	job := storage.ReviewJob{ID: 10, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, RepoPath: repo.Dir, Verdict: &verdict}
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			next := job
			next.ID = 20
			jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{job}, {next}}}
			clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", jobs.handle).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					clitest.WriteJSON(w, findingsReview)
				}).Build()
			calls := 0
			a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				calls++
				if calls == 1 {
					return "", errors.New("broken agent")
				}
				return "done", nil
			}}
			_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
				tracker := &fixSessionTracker{base: a, out: io.Discard}
				if batch {
					return runFixBatch(cmd, nil, "", true, false, false, 0, fixOptions{}, tracker)
				}
				return runFixOpen(cmd, "", true, false, false, fixOptions{}, tracker)
			})
			assert.Equal(t, 2, calls)
			assert.ErrorContains(t, err, "broken agent")
		})
	}
}

func TestFixInvalidLevelFlags(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "base"})
	t.Chdir(repo.Dir)
	var reads atomic.Int32
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, RepoPath: repo.Dir, GitRef: "abc123", Status: storage.JobStatusDone}})
	}).Build()
	for _, args := range [][]string{{"--min-severity=hgih"}, {"--reasoning=hgih"}, {"--reasoning=hgih", "42"}, {"--reasoning=hgih", "--batch"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := FixCmd()
			cmd.SetArgs(append([]string{"--agent", "test"}, args...))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			clitest.RequireExitCode(t, cmd.ExecuteContext(t.Context()), 4)
			assert.Zero(t, reads.Load())
		})
	}
}

func TestFixReviewByIDAcrossCheckouts(t *testing.T) {
	const origin = "https://example.com/team/widgets.git"
	first := clitest.CreateTestRepo(t, map[string]string{"file": "test"})
	first.Run("remote", "add", "origin", origin)
	second := t.TempDir()
	first.Run("clone", first.Dir, second)
	first.Run("-C", second, "remote", "set-url", "origin", origin)
	sha := first.HeadSHA()
	missing := first.CommitFile("new", "new", "only in first")
	t.Chdir(second)

	db := testutil.OpenTestDB(t)
	owner, err := db.GetOrCreateRepo(first.Dir, origin, "remote")
	require.NoError(t, err)
	remoteJob := testutil.CreateCompletedReview(t, db, owner.ID, missing, "test", "High: fix the bug")
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	clitest.PatchServerAddr(t, ts.URL)

	fix := func(t *testing.T, id int64) error {
		t.Helper()
		cmd := FixCmd()
		cmd.SetArgs([]string{"--agent", "test", strconv.FormatInt(id, 10)})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return cmd.ExecuteContext(t.Context())
	}
	t.Run("missing commit", func(t *testing.T) {
		require.ErrorContains(t, fix(t, remoteJob.ID), fmt.Sprintf("job %d", remoteJob.ID))
		comments, err := db.GetCommentsForJob(remoteJob.ID)
		require.NoError(t, err)
		assert.Empty(t, comments)
	})

	for _, mode := range []string{"explicit", "panel member", "detached"} {
		t.Run(mode, func(t *testing.T) {
			job := testutil.CreateCompletedReview(t, db, owner.ID, sha, "test", "High: fix the bug")
			if mode == "detached" {
				_, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = '(none)' WHERE id = ?", job.ID)
				require.NoError(t, err)
			}
			if mode == "panel member" {
				_, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET panel_role = 'member' WHERE id = ?", job.ID)
				require.NoError(t, err)
			}
			require.NoError(t, fix(t, job.ID))
			comments, err := db.GetCommentsForJob(job.ID)
			require.NoError(t, err)
			assert.NotEmpty(t, comments)
		})
	}
}

func TestOtherCloneJobAppliesRequiresEndpoint(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "text"})
	applies, err := otherCloneJobApplies(t.Context(), repo.Dir, storage.ReviewJob{GitRef: "HEAD..." + repo.HeadSHA()})
	require.NoError(t, err)
	assert.True(t, applies)
	for _, ref := range []string{"", "dirty", "task", "HEAD"} {
		applies, err := otherCloneJobApplies(t.Context(), repo.Dir, storage.ReviewJob{GitRef: ref})
		require.NoError(t, err)
		assert.False(t, applies, ref)
	}
}

func TestOtherCloneJobAppliesSkipsCompact(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "text"})
	job := storage.ReviewJob{GitRef: repo.HeadSHA(), JobType: storage.JobTypeReview}
	applies, err := otherCloneJobApplies(t.Context(), repo.Dir, job)
	require.NoError(t, err)
	assert.True(t, applies)
	job.JobType = storage.JobTypeCompact
	applies, err = otherCloneJobApplies(t.Context(), repo.Dir, job)
	require.NoError(t, err)
	assert.False(t, applies)
}

func TestDropOtherCloneJobsMatchingPath(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "text"})
	local, remote := clitest.UUID("local"), clitest.UUID("remote")
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			clitest.WriteJSON(w, storage.DaemonStatus{MachineID: &local})
			return true
		},
	})
	defer md.Close()
	roots := cli.RepoRoots{MainRepoRoot: repo.Dir, WorktreeRoot: repo.Dir}
	missing := strings.Repeat("a", 40)
	jobs, _, err := dropOtherCloneJobsMissingHere(t.Context(), roots, []storage.ReviewJob{
		{ID: 1, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &remote},
		{ID: 2, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &local},
		{ID: 3, RepoPath: repo.Dir, GitRef: missing},
	})
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, int64(2), jobs[0].ID)
	assert.Equal(t, int64(3), jobs[1].ID)
}

func TestIncompletePanelFix(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	review := storage.Review{JobID: 42, Job: &storage.ReviewJob{ID: 42, Status: storage.JobStatusDone, Verdict: new("F"), Agent: "test", GitRef: repo.HeadSHA()}}
	clitest.MarkIncompletePanel(&review)
	var writes atomic.Int32
	record := func(w http.ResponseWriter, r *http.Request) { writes.Add(1) }
	_ = clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{*review.Job}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) { clitest.WriteJSON(w, review) }).
		WithHandler("/api/review/close", record).WithHandler("/api/comment", record).Build()
	var calls atomic.Int32
	counting := &agent.FakeAgent{NameStr: "test-incomplete", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) { calls.Add(1); return "", nil }}
	opts := fixOptions{agentName: counting.Name()}
	tracker := &fixSessionTracker{base: counting, out: io.Discard}
	command := session.FollowupCommand(lifecycle.GetDaemonEndpoint())
	for _, mode := range []string{"single", "batch", "list", "quiet"} {
		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			switch mode {
			case "single":
				return fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 42, opts, tracker)
			case "batch":
				return runFixBatch(cmd, []int64{42}, "", false, false, false, 0, opts, tracker)
			default:
				return runFixList(cmd, "", true, false, false, mode == "quiet")
			}
		})
		require.NoError(t, err, mode)
		assert.Equal(t, mode != "quiet", strings.Contains(out, fmt.Sprintf("To rerun the panel, press r on it in %s tui. After the rerun, close this one: %s close 42", command, command)), mode+": "+out)
		assert.NotContains(t, out, "Job #42")
	}
	assert.Zero(t, writes.Load())
	assert.Zero(t, calls.Load())
}

func registerTestBackup(t *testing.T, a agent.Agent) {
	t.Helper()
	original, err := agent.Get("test")
	require.NoError(t, err)
	agent.Register(a)
	t.Cleanup(func() { agent.Register(original) })
}

type modelRecordingBackup struct {
	*agent.FakeAgent
	model string
}

func (a *modelRecordingBackup) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *modelRecordingBackup) WithModel(model string) agent.Agent {
	a.model = model
	return a
}

type resumableFixPrimary struct {
	*agent.FakeAgent
	session string
}

func (a *resumableFixPrimary) WithAgentic(bool) agent.Agent { return a }

func (a *resumableFixPrimary) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *resumableFixPrimary) WithSessionID(id string) agent.Agent {
	a.session = id
	return a
}

func TestFixBackupAgent(t *testing.T) {
	for _, mode := range []string{"missing backup", "rewrite config", "primary committed", "batch", "commit retry fails", "partial retry", "partial commit", "both commit", "both fail", "resume session", "cancel", "plan", "dirty plan"} {
		t.Run(mode, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			var queued []string
			ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: "High: missing cancellation", OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
				var req daemonapi.EnqueueRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				queued = append(queued, req.GitRef)
				w.WriteHeader(http.StatusCreated)
			}, OnJobs: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("git_ref") != "" {
					clitest.WriteJobs(w, nil)
					return
				}
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}, {ID: 8, Status: storage.JobStatusDone, Agent: "test"}})
			}})
			clitest.PatchServerAddr(t, ts.URL)
			cfg := `fix_backup_agent = "test"`
			if mode == "missing backup" {
				cfg = "fix_backup_agent = \"codex\"\ncodex_cmd = \"missing-backup\""
			}
			clitest.SetupConfigEnv(t, cfg, "")
			cmd, out := clitest.NewTestCmd(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd.SetContext(ctx)
			cmd.SetErr(out)
			if mode == "primary committed" || mode == "partial retry" {
				repo.WriteFiles(map[string]string{"notes.txt": "personal notes"})
			}
			var primary, backup []string
			var partial string
			a := &agent.FakeAgent{NameStr: "fix-primary", ReviewFn: func(_ context.Context, path, _, prompt string, _ io.Writer) (string, error) {
				primary = append(primary, prompt)
				switch mode {
				case "rewrite config":
					repo.WriteFiles(map[string]string{".roborev.toml": `fix_backup_agent = "missing-backup"`})
				case "primary committed":
					repo.Run("commit", "--allow-empty", "-m", "Completed fix")
				case "partial commit", "both commit":
					repo.Run("commit", "--allow-empty", "-m", "Partial fix")
					partial = repo.HeadSHA()
					repo.WriteFiles(map[string]string{"unfinished": "primary edit"})
				case "commit retry fails", "partial retry":
					if len(primary) == 1 {
						repo.WriteFiles(map[string]string{"pending": "edit"})
						return "edited", nil
					}
					if mode == "partial retry" {
						repo.Run("add", "pending")
						repo.Run("commit", "-m", "Partial fix")
						partial = repo.HeadSHA()
					}
				case "cancel":
					cancel()
				case "dirty plan":
					require.NoError(t, os.WriteFile(filepath.Join(path, "unexpected"), []byte("edit"), 0o600))
					return "invalid plan", nil
				}
				return "", errors.New("quota exceeded")
			}}
			resumed := &resumableFixPrimary{FakeAgent: a}
			if mode == "resume session" {
				agent.RegisterForTest(t, resumed)
			} else {
				agent.RegisterForTest(t, a)
			}
			b := &modelRecordingBackup{FakeAgent: &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				backup = append(backup, prompt)
				if mode == "both fail" {
					return "", errors.New("backup unavailable")
				}
				if mode == "plan" && len(backup) == 1 {
					return "Check cancellation", nil
				}
				if mode == "primary committed" {
					return "already fixed", nil
				}
				if mode == "partial retry" || mode == "partial commit" && len(backup) == 1 {
					repo.WriteFiles(map[string]string{"pending": "backup edit"})
					return "edited", nil
				}
				repo.Run("add", "-A")
				repo.Run("commit", "--allow-empty", "-m", "Fix cancellation")
				return "fixed", nil
			}}}
			registerTestBackup(t, b)
			tracker := &fixSessionTracker{last: "primary-session"}
			opts := fixOptions{agentName: a.Name(), plan: mode == "plan" || mode == "dirty plan"}
			if mode == "rewrite config" {
				opts.model = "primary-only"
			}
			if mode == "resume session" {
				opts.resumeSession = "primary-session"
				tracker.enabled, tracker.initial = true, true
				tracker.last = opts.resumeSession
			}
			before := repo.HeadSHA()
			if mode == "batch" {
				roots := cli.RepoRoots{WorktreeRoot: repo.Dir, MainRepoRoot: repo.Dir}
				require.NoError(t, processFixBatch(ctx, cmd, roots, []int64{7, 8}, 1, opts, tracker))
				assert.Len(t, primary, 1)
				assert.Len(t, backup, 2)
				return
			}
			err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 7, opts, tracker)
			switch mode {
			case "missing backup":
				require.ErrorContains(t, err, "quota exceeded")
				assert.Contains(t, out.String(), "backup agent codex unavailable")
			case "both fail":
				require.ErrorContains(t, err, "backup unavailable")
				assert.Contains(t, out.String(), "from test")
			case "resume session":
				require.ErrorContains(t, err, "quota exceeded")
				assert.Equal(t, opts.resumeSession, resumed.session)
				assert.Empty(t, backup)
			case "cancel", "dirty plan":
				require.Error(t, err)
				assert.Empty(t, backup)
			default:
				require.NoError(t, err)
				require.NotEmpty(t, backup)
				assert.Equal(t, primary[len(primary)-1], backup[0])
				assert.NotEqual(t, before, repo.HeadSHA())
				assert.EqualValues(t, 1, state.Closes())
				assert.Empty(t, tracker.last)
				assert.Contains(t, out.String(), "switching to backup agent test")
				if mode == "rewrite config" {
					assert.Empty(t, b.model)
				}
				if mode == "primary committed" {
					require.Len(t, backup, 1)
					assert.Equal(t, "?? notes.txt", repo.Run("status", "--porcelain"))
				}
				if mode == "partial retry" {
					assert.Equal(t, []string{partial}, queued)
					assert.Contains(t, out.String(), "Changes were made but not committed")
					assert.Contains(t, repo.Run("status", "--porcelain"), "?? notes.txt")
				}
				if mode == "partial commit" || mode == "both commit" {
					assert.Empty(t, repo.Run("status", "--porcelain"))
					assert.Equal(t, []string{partial, repo.HeadSHA()}, queued)
				}
				if mode == "partial commit" || mode == "plan" {
					require.Len(t, backup, 2)
				}
				if mode == "plan" {
					assert.Contains(t, backup[1], "## Plan\n\nCheck cancellation")
				}
			}
		})
	}
}

func TestDefaultBranchReviewLists(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	base := repo.HeadSHA()
	head := repo.CommitFile("f.txt", "y", "Update file")
	job := storage.ReviewJob{
		ID: 42, RepoPath: repo.Dir, Branch: currentBranch(t, repo), GitRef: base + ".." + head,
		Status: storage.JobStatusDone, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCIBranch, Verdict: new("F"),
	}
	unpulled := job
	unpulled.ID = 44
	unpulled.GitRef = head + ".." + repo.Run("commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "fetched")
	clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{job, unpulled}).WithReview(42, "Missing validation").WithReview(44, "Missing bounds check").Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runFixList(cmd, "", false, false, false, false)
	})
	require.NoError(t, err)
	assert.Contains(t, out, base[:7]+".."+head[:7])
	assert.Contains(t, out, "Skipped 1 default-branch review")
	assert.Contains(t, strings.ToLower(out), "pull")
	assert.NotContains(t, out, "Missing bounds check")

	var stderr bytes.Buffer
	out, err = clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		cmd.SetErr(&stderr)
		return runRefineList(cmd, refineOptions{})
	})
	require.NoError(t, err)
	assert.Contains(t, out, base[:7]+".."+head[:7])
	assert.Contains(t, stderr.String(), "Skipped 1 default-branch review")
	assert.Contains(t, stderr.String(), "pull the default branch, then run `roborev refine --since <commit>^` there")
	assert.NotContains(t, out, "Missing bounds check")
}

func TestFixLeftOpenReviewFails(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "test"})
	t.Chdir(repo.Dir)
	for _, tc := range []struct{ name, output, failing, guidelines, want string }{
		{"passing close", "No issues found.", "/api/review/close", "", "could not close job 42"},
		{"fixed close", "findings", "/api/review/close", "", "could not close job 42"},
		{"comment under guidelines", "findings", "/api/comment", `fix_guidelines = "Verify first"`, "could not add response to job 42"},
	} {
		for _, batch := range []bool{false, true} {
			if batch && tc.guidelines != "" {
				continue
			}
			t.Run(fmt.Sprintf("%s batch=%t", tc.name, batch), func(t *testing.T) {
				var attempts atomic.Int32
				handle := func(path string, body any) http.HandlerFunc {
					return func(w http.ResponseWriter, _ *http.Request) {
						if path == tc.failing {
							attempts.Add(1)
							http.Error(w, "unavailable", http.StatusInternalServerError)
							return
						}
						clitest.WriteJSON(w, body)
					}
				}
				clitest.NewMockDaemonBuilder(t).
					WithHandler("/api/jobs", (&fixJobsAPI{}).handle).
					WithHandler("/api/review", handle("/api/review", storage.Review{VerdictBool: testutil.ReviewFixtureVerdict(tc.output), Output: tc.output})).
					WithHandler("/api/comments", handle("/api/comments", map[string]any{})).
					WithHandler("/api/comment", handle("/api/comment", map[string]any{})).
					WithHandler("/api/review/close", handle("/api/review/close", map[string]any{})).
					Build()
				// Set after Build, which points the data directory elsewhere.
				dataDir := t.TempDir()
				t.Setenv("ROBOREV_DATA_DIR", dataDir)
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(tc.guidelines), 0o600))
				registerTestBackup(t, &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
					return config.SeverityThresholdMarker, nil
				}})
				args := []string{"--agent", "test", "--min-severity", "high", "42"}
				if batch {
					args = append(args, "43", "--batch")
				}
				cmd := FixCmd()
				cmd.SetArgs(args)
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				require.ErrorContains(t, cmd.ExecuteContext(t.Context()), tc.want)
				// A batch still tries to close the other job.
				want := int32(1)
				if batch {
					want = 2
				}
				assert.Equal(t, want, attempts.Load())
			})
		}
	}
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

func TestFixPanelCommitComment(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	failed := "F"
	clitest.NewMockDaemonBuilder(t).
		WithReview(99, "Finding").
		WithJobs([]storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed, JobType: storage.JobTypeSynthesis, GitRef: "abc1234", CommitID: new(int64(42))}}).
		WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			var responses []storage.Response
			if r.URL.Query().Get("commit_id") == "42" {
				responses = append(responses, storage.Response{Responder: "alice", Response: "Keep the helper intact"})
			}
			clitest.WriteJSON(w, map[string]any{"responses": responses})
		}).Build()
	var prompt string
	fixAgent := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, input string, _ io.Writer) (string, error) {
		prompt = input
		return "No changes", nil
	}}
	cmd, _ := clitest.NewTestCmd(t)
	require.NoError(t, fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, fixOptions{agentName: "test"}, &fixSessionTracker{base: fixAgent, out: io.Discard}))
	assert.Contains(t, prompt, "Keep the helper intact")
}

func TestListReviewRange(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	ref := "e5a4145" + strings.Repeat("a", 33) + ".." + repo.HeadSHA()
	clitest.NewMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{{
			ID: 42, RepoPath: repo.Dir, GitRef: ref, Status: storage.JobStatusDone,
			JobType: storage.JobTypeReview, Verdict: new("F"),
		}}).
		WithReview(42, "Missing error handling").
		Build()

	for name, list := range map[string]func(*cobra.Command) error{
		"fix":    func(cmd *cobra.Command) error { return runFixList(cmd, "", true, false, false, false) },
		"refine": func(cmd *cobra.Command) error { return runRefineList(cmd, refineOptions{allBranches: true}) },
	} {
		t.Run(name, func(t *testing.T) {
			out, err := clitest.RunWithOutput(t, repo.Dir, list)
			require.NoError(t, err)
			assert.Contains(t, out, "Git Ref:  e5a4145.."+repo.HeadSHA()[:7])
		})
	}
}

func TestFixMovedRepoNamesStoredRepo(t *testing.T) {
	for _, name := range []string{"moved", "nested"} {
		t.Run(name, func(t *testing.T) {
			repo := clitest.CreateTestRepo(t, map[string]string{"file": "base"})
			stored := repo.Dir
			if name == "nested" {
				stored = filepath.Join(repo.Dir, "nested")
				repo.Run("init", stored)
			}
			moved := filepath.Join(t.TempDir(), "moved")
			require.NoError(t, os.Rename(stored, moved))
			if name == "nested" {
				require.NoError(t, os.Mkdir(stored, 0o755))
				t.Chdir(repo.Dir)
			} else {
				t.Chdir(moved)
			}
			clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("id") == "42" {
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 42, RepoName: "widgets", RepoPath: stored, GitRef: "abc123", Status: storage.JobStatusDone}})
					return
				}
				clitest.WriteJobs(w, nil)
			}).Build()
			cmd := FixCmd()
			cmd.SetArgs([]string{"--agent", "test", "42"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			require.ErrorContains(t, cmd.ExecuteContext(t.Context()), fmt.Sprintf("belongs to repository widgets (%s)", stored))
		})
	}
}

func TestFixOpenSkipsNewlyClosedReview(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	job := storage.ReviewJob{ID: 10, Branch: repo.Run("branch", "--show-current"), RepoPath: repo.Dir, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")}
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{job}}}
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
		review := findingsReview
		review.Closed = true
		clitest.WriteJSON(w, review)
	}).Build()
	out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test"})
	require.NoError(t, err)
	assert.Contains(t, out, "Skipping job 10 (review closed)")
}

func TestFixBatchSkipsReviewClosedDuringEarlierBatch(t *testing.T) {
	testFixBatchRefresh(t, false)
}

func TestFixBatchReturnsRefreshErrorWhenQuiet(t *testing.T) {
	testFixBatchRefresh(t, true)
}

func testFixBatchRefresh(t *testing.T, failRefresh bool) {
	t.Helper()
	repo := clitest.CreateTestRepo(t, map[string]string{"f": "x"})
	tester := agent.NewTestAgent()
	var reads atomic.Int32
	branch := repo.Run("branch", "--show-current")
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 20, RepoPath: repo.Dir, Branch: branch, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
		{ID: 10, RepoPath: repo.Dir, Branch: branch, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
	}}}
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			review := findingsReview
			if reads.Add(1) <= 2 {
				review.Output = "original batch findings"
			}
			if r.URL.Query().Get("job_id") == "20" && len(tester.Calls()) > 0 {
				if failRefresh {
					http.Error(w, "review unavailable", http.StatusNotFound)
					return
				}
				review.Closed = true
			}
			clitest.WriteJSON(w, review)
		}).Build()
	run := func(ids ...int64) string {
		t.Helper()
		out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			tracker := &fixSessionTracker{base: tester, out: io.Discard}
			return runFixBatch(cmd, ids, "", false, false, false, 1, fixOptions{agentName: "test", quiet: failRefresh}, tracker)
		})
		if failRefresh {
			require.ErrorContains(t, err, "fetch review 20:")
		} else {
			require.NoError(t, err)
		}
		return out
	}
	out := run()
	require.Len(t, tester.Calls(), 1)
	assert.Contains(t, tester.Calls()[0].Prompt, "original batch findings")
	if failRefresh {
		return
	}
	assert.Contains(t, out, "Skipping job 20 (review closed)")
	assert.NotContains(t, out, "Batch 2/2")

	assert.Contains(t, run(20), "Batch 1/1 (jobs 20)")
	assert.Len(t, tester.Calls(), 2)
}

func TestFixBatchKeepsGoingAfterRefreshError(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f": "x"})
	tester := agent.NewTestAgent()
	var reads atomic.Int32
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
		{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
	}}}
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			// Job 10's second read is the one just before its batch.
			if r.URL.Query().Get("job_id") == "10" && reads.Add(1) > 1 {
				http.Error(w, "review unavailable", http.StatusNotFound)
				return
			}
			clitest.WriteJSON(w, findingsReview)
		}).Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: tester, out: io.Discard}
		return runFixBatch(cmd, []int64{10, 20}, "", false, false, false, 1, fixOptions{agentName: "test", openOnly: true}, tracker)
	})

	require.ErrorContains(t, err, "fetch review 10:")
	assert.Contains(t, out, "Batch 2/2 (jobs 20)")
	assert.Len(t, tester.Calls(), 1)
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
