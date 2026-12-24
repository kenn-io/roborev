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
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

func patchFixDaemonRetryForTest(t *testing.T, ensure func() error) {
	t.Helper()

	oldServerAddr := serverAddr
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
		fixDaemonEnsure = ensureDaemon
	}
	fixDaemonSleep = time.Sleep
	enqueueIfNeededProbeAttempts = 1
	enqueueIfNeededProbeDelay = 5 * time.Millisecond

	t.Cleanup(func() {
		serverAddr = oldServerAddr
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
	return runWithOutput(t, dir, func(cmd *cobra.Command) error {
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
		writeJobs(w, page)
		return
	}
	var id int64
	_, _ = fmt.Sscan(q.Get("id"), &id)
	a.fetched = append(a.fetched, id)
	writeJobs(w, []storage.ReviewJob{{ID: id, Status: storage.JobStatusDone, Agent: "test"}})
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

func TestBuildGenericFixPrompt(t *testing.T) {
	ts := func(hour int) time.Time { return time.Date(2026, 3, 15, hour, 0, 0, 0, time.UTC) }
	tests := []struct {
		name        string
		output      string
		minSeverity string
		responses   []storage.Response
		metadata    config.FixCommitMetadata
		reviewedRef string
		contains    []string
		notContains []string
	}{
		{
			name:   "analysis output with fix and commit instructions",
			output: "## Issues Found\n- Long function in main.go:50\n- Missing error handling",
			contains: []string{
				"Issues Found", "Long function", "apply the suggested changes", "git commit",
				"inspect the relevant repository history", "Preserve established identifiers",
			},
			notContains: []string{"Reviewed git ref:", "## Commit Metadata", "Severity filter"},
		},
		{
			name:        "reviewed ref",
			output:      "Restore the removed constraint",
			reviewedRef: "abc123def456",
			contains:    []string{"Reviewed git ref: \"abc123def456\".", "apply the fix to the current checkout"},
		},
		{
			name:      "user comments",
			output:    "Found bug in foo.go",
			responses: []storage.Response{{Responder: "dev", Response: "Don't touch the helper function", CreatedAt: ts(10)}},
			contains:  []string{"User Comments", "Don't touch the helper function", "Found bug in foo.go"},
		},
		{
			name:   "tool attempts split from user comments",
			output: "Found bug in foo.go",
			responses: []storage.Response{
				{Responder: "roborev-fix", Response: "Fix applied (commit: abc123)", CreatedAt: ts(9)},
				{Responder: "alice", Response: "This is a false positive", CreatedAt: ts(10)},
			},
			contains: []string{"Previous Addressing Attempts", "roborev-fix", "User Comments", "false positive", "alice"},
		},
		{
			name:   "commit metadata",
			output: "Found bug in foo.go",
			metadata: config.FixCommitMetadata{
				Author:    "Fix Author <fix-author@example.com>",
				CoAuthors: []string{"Reviewer One <one@example.com>", "Reviewer Two <two@example.com>"},
			},
			contains: []string{
				"## Commit Metadata",
				"Use this commit author: `Fix Author <fix-author@example.com>`",
				"Co-authored-by: Reviewer One <one@example.com>",
				"Co-authored-by: Reviewer Two <two@example.com>",
			},
		},
		{
			name:        "high severity filter",
			output:      "Found bug in foo.go",
			minSeverity: "high",
			contains:    []string{"Severity filter", "High and Critical", "Found bug in foo.go"},
		},
		{
			name:        "low severity filter is a no-op",
			output:      "Found bug in foo.go",
			minSeverity: "low",
			notContains: []string{"Severity filter"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := buildGenericFixPromptWithMetadataForRef(tt.output, tt.minSeverity, tt.responses, "", tt.metadata, "", tt.reviewedRef)
			for _, want := range tt.contains {
				assert.Contains(t, p, want)
			}
			for _, unwanted := range tt.notContains {
				assert.NotContains(t, p, unwanted)
			}
		})
	}
}

func TestBuildBatchFixPromptSplitsMixedResponses(t *testing.T) {
	entries := []batchEntry{
		{
			jobID: 1,
			job:   &storage.ReviewJob{GitRef: "abc123"},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Found HIGH bug in foo.go"),
				Output:      "Found HIGH bug in foo.go",
			},
			comments: []storage.Response{
				{Responder: "roborev-refine", Response: "Created commit def456", CreatedAt: time.Date(2026, 3, 15, 9, 0, 0, 0, time.UTC)},
				{Responder: "alice", Response: "The foo.go finding is a false positive", CreatedAt: time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)},
			},
		},
	}
	p := buildBatchFixPromptWithMetadata(entries, "", config.FixCommitMetadata{}, "")

	// Tool attempts should appear under "Previous Addressing Attempts"
	assert.Contains(t, p, "Previous Addressing Attempts")
	assert.Contains(t, p, "roborev-refine")

	// User comments should appear under "User Comments"
	assert.Contains(t, p, "User Comments")
	assert.Contains(t, p, "false positive")
	assert.Contains(t, p, "alice")

	// Review output should be present
	assert.Contains(t, p, "Found HIGH bug in foo.go")
}

func TestBuildBatchFixPromptWithCommitMetadata(t *testing.T) {
	entries := []batchEntry{{
		jobID: 1,
		job:   &storage.ReviewJob{GitRef: "abc123"},
		review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("Found bug in foo.go"),
			Output:      "Found bug in foo.go",
		},
	}}
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	p := buildBatchFixPromptWithMetadata(entries, "", metadata, "")

	assert.Contains(t, p, "## Commit Metadata")
	assert.Contains(t, p, "Use this commit author: `Fix Author <fix-author@example.com>`")
	assert.Contains(t, p, "Co-authored-by: Reviewer One <one@example.com>")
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
	patchServerAddr(t, server.URL)

	got, err := fetchComments(t.Context(), server.URL, 11, 42, "dirty")
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal("alice", got[0].Responder)
	assert.False(sawLegacy, "dirty jobs must not fetch legacy comments for the base commit")
}

func TestBuildGenericCommitPromptWithCommitMetadata(t *testing.T) {
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	prompt := buildGenericCommitPromptWithMetadata(metadata, "", "")

	assert.Contains(t, prompt, "## Commit Metadata")
	assert.Contains(t, prompt, "Use this commit author: `Fix Author <fix-author@example.com>`")
	assert.Contains(t, prompt, "Co-authored-by: Reviewer One <one@example.com>")
}

// If policy-aware framing is lost, direct fix agents return to blindly applying
// every review suggestion.
func TestBuildGenericFixPromptWithFixGuidelines(t *testing.T) {
	policy := "Verify the premise before changing code."
	got := buildGenericFixPromptWithMetadataForRef(
		"Finding text", "", nil, "", config.FixCommitMetadata{}, policy, "",
	)

	assert.Contains(t, got, "Evaluate each finding against the autofix guidelines")
	assert.Contains(t, got, "record any finding intentionally not applied")
	assert.NotContains(t, got, "Please apply the suggested changes")
	assert.Equal(t, 1, strings.Count(got, policy))
	assert.True(t, strings.HasSuffix(strings.TrimSpace(got), policy))
}

// If batch prompt assembly emits policy before review output or more than once,
// untrusted findings can follow trusted policy or waste the size budget.
func TestBuildBatchFixPromptWithFixGuidelines(t *testing.T) {
	policy := "Verify the premise before changing code."
	entries := []batchEntry{{
		jobID: 1,
		job:   &storage.ReviewJob{GitRef: "abc123"},
		review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("Finding text"),
			Output:      "Finding text",
		},
	}}
	got := buildBatchFixPromptWithMetadata(entries, "", config.FixCommitMetadata{}, policy)

	assert.Contains(t, got, "Evaluate each finding against the autofix guidelines")
	assert.NotContains(t, got, "Address all findings across all reviews")
	assert.Equal(t, 1, strings.Count(got, policy))
	assert.True(t, strings.HasSuffix(strings.TrimSpace(got), policy))
}

// If a batch agent does not identify each job in its final disposition, the
// shared report cannot tell users which review was fixed or skipped.
func TestBuildBatchFixPromptRequestsPerJobDispositionWithGuidelines(t *testing.T) {
	entries := []batchEntry{
		{
			jobID: 41,
			job:   &storage.ReviewJob{GitRef: "abc123"},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("First finding"),
				Output:      "First finding",
			},
		},
		{
			jobID: 42,
			job:   &storage.ReviewJob{GitRef: "def456"},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Second finding"),
				Output:      "Second finding",
			},
		},
	}

	got := buildBatchFixPromptWithMetadata(
		entries, "", config.FixCommitMetadata{}, "Verify each finding.",
	)

	assert.Contains(t, got, "For each job ID, state whether it was fixed or skipped")
	assert.Contains(t, got, "Job 41")
	assert.Contains(t, got, "Job 42")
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
					writeJobs(w, tt.jobs)
				}
			}))
			defer ts.Close()
			patchServerAddr(t, ts.URL)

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
					writeJSON(w, tt.review)
				}
			}))
			defer ts.Close()
			patchServerAddr(t, ts.URL)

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
	patchServerAddr(t, ts.URL)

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
		{name: "missing runtime starts the daemon", discovery: os.ErrNotExist, wantErr: ErrDaemonNotRunning, wantEnsures: 1},
		{name: "discovery failure is returned", discovery: discoveryErr, wantErr: discoveryErr, wantEnsures: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDaemonSelection(t)
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, tc.discovery }
			var ensureCalls atomic.Int32
			patchFixDaemonRetryForTest(t, func() error {
				ensureCalls.Add(1)
				return nil
			})

			_, err := withFixDaemonRetryContext(t.Context(), getDaemonEndpoint().BaseURL(), func(addr string) (struct{}, error) {
				getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, addr+"/api/jobs", nil)
				require.NoError(t, err)
				resp, err := getDaemonHTTPClientForURL(addr, time.Second).Do(getRequest)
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
	patchServerAddr(t, ts.URL)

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
					writeJobs(w, nil)
				case r.Method == http.MethodPost && r.URL.Path == endpoint:
					deniedPosts.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					writeJSON(w, map[string]string{"error": "unauthorized"})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			patchServerAddr(t, server.URL)

			var err error
			if endpoint == "/api/comment" {
				err = addJobResponse(t.Context(), server.URL, 42, "roborev-fix", "Fix applied")
			} else {
				repo := createTestRepo(t, map[string]string{"f.txt": "x"})
				err = enqueueIfNeeded(t.Context(), server.URL, repo.Dir, repo.Run("rev-parse", "HEAD"))
			}

			require.ErrorIs(t, err, daemon.ErrDaemonAccessDenied)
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
			writeJSON(w, map[string]any{"responses": responsesCopy})
		case "/api/comment":
			recoveryPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		serverAddr = recoveryServer.URL
		return nil
	})
	serverAddr = startServer.URL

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
	patchServerAddr(t, ts.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	err := addJobResponse(ctx, ts.URL, 123, "roborev-fix", "Fix applied")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, recoveryAttempted.Load(), "unexpected daemon recovery attempt")
}

func TestFixSingleJob(t *testing.T) {
	repo := createTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	patchServerAddr(t, ts.URL)

	cmd, output := newTestCmd(t)

	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
	}

	tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
	err := fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	patchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := newTestCmd(t)
	require.NoError(t, fixSingleJob(cmd, repo.Dir, 99, fixOptions{agentName: "test", reasoning: "fast"}, tracker))

	calls := tester.Calls()
	require.NotEmpty(t, calls)
	assert.Contains(t, calls[0].Prompt, "Direct policy sentinel")
}

func TestFixSingleJobPassesReviewedRefToAgent(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "## Issues\n- Restore removed behavior",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, GitRef: "abc123def456"}})
		},
	})
	patchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := newTestCmd(t)
	require.NoError(t, fixSingleJob(
		cmd, repo.Dir, 99,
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "## Issues\n- Found minor issue",
		OnJobs: func(w http.ResponseWriter, _ *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	patchServerAddr(t, ts.URL)

	tester := agent.NewTestAgent()
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	cmd, _ := newTestCmd(t)
	roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
	require.NoError(t, processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, fixOptions{agentName: "test", reasoning: "fast"}, tracker))

	calls := tester.Calls()
	require.NotEmpty(t, calls)
	assert.Contains(t, calls[0].Prompt, "Batch policy sentinel")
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
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			failed := "F"
			var operations []string
			var commentBody []byte
			_ = newMockDaemonBuilder(t).
				WithReview(99, "Finding").
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("git_ref") {
						writeJobs(w, nil)
						return
					}
					writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed, Closed: &tc.closed}})
				}).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
					operations = append(operations, "enqueue")
					w.WriteHeader(tc.enqueueStatus)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"responses": []storage.Response{}})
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
			cmd, output := newTestCmd(t)
			opts := fixOptions{agentName: "test", minSeverity: tc.minSeverity, quiet: tc.quiet}
			tracker := &fixSessionTracker{base: fixAgent, out: io.Discard}
			var err error
			if tc.batch {
				roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
				err = processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, opts, tracker)
			} else {
				err = fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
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
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			failed := "F"
			var commentCalls atomic.Int32
			var closeCalls atomic.Int32
			_ = newMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed}}).
				WithReview(99, "Finding").
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"responses": []storage.Response{}})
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
			cmd, _ := newTestCmd(t)
			roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	failed := "F"
	comments := make(map[int64]string)
	var decodeErr error
	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{
			{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed},
			{ID: 100, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed},
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			jobID := int64(99)
			if r.URL.Query().Get("job_id") == "100" {
				jobID = 100
			}
			writeJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Finding"), JobID: jobID, Output: "Finding",
			})
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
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
	cmd, _ := newTestCmd(t)
	roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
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
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			ts, _ := newMockServer(t, MockServerOpts{
				ReviewOutput: "## Issues\n- Found minor issue",
				OnJobs: func(w http.ResponseWriter, _ *http.Request) {
					writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
				},
			})
			patchServerAddr(t, ts.URL)

			tester := agent.NewTestAgent()
			tracker := &fixSessionTracker{base: tester, out: io.Discard}
			cmd, _ := newTestCmd(t)
			var err error
			if mode == "direct" {
				err = fixSingleJob(cmd, repo.Dir, 99, fixOptions{agentName: "test"}, tracker)
			} else {
				roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
				err = processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, fixOptions{agentName: "test"}, tracker)
			}

			require.ErrorContains(t, err, configPath)
			assert.Empty(t, tester.Calls())
		})
	}
}

func TestFixSingleJobRecoversPostFixDaemonCalls(t *testing.T) {
	repo := createTestRepo(t, map[string]string{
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
			writeJobs(w, nil)
		case "/api/enqueue":
			enqueueCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		case "/api/comment":
			commentCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		case "/api/comments":
			writeJSON(w, map[string]any{"responses": []any{}})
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
		serverAddr = recoveryServer.URL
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
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if daemonDead.Load() {
				hijackAndClose(w)
				return
			}
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("## Issues\n- Found minor issue"), Output: "## Issues\n- Found minor issue",
			})
			// Simulate daemon death after responding
			daemonDead.Store(true)
			removeAllDaemonFiles(t)
			serverAddr = deadURL
		}).
		WithHandler("/api/enqueue", deadHandler).
		WithHandler("/api/comment", deadHandler).
		WithHandler("/api/comments", deadHandler).
		WithHandler("/api/review/close", deadHandler).
		Build()

	cmd, output := newTestCmd(t)

	opts := fixOptions{
		agentName: "test",
		reasoning: "fast",
	}

	base, err := resolveFixAgent(repo.Dir, opts)
	require.NoError(t, err, "resolveFixAgent")
	tracker := &fixSessionTracker{base: base, out: io.Discard}
	err = fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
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
	ts, _ := newMockServer(t, MockServerOpts{
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{
				"jobs": []storage.ReviewJob{{
					ID:     99,
					Status: storage.JobStatusRunning, // Not complete
					Agent:  "test",
				}},
			})
		},
	})
	patchServerAddr(t, ts.URL)

	cmd, _ := newTestCmd(t)

	tracker := &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard}
	err := fixSingleJob(cmd, t.TempDir(), 99, fixOptions{agentName: "test"}, tracker)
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
			cmd := fixCmd()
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
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJobs(w, nil)
	}))

	cmd := fixCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"--all-branches"})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestRunFixOpen(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	t.Run("no open jobs", func(t *testing.T) {
		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				assert.Equal(t, "done", q.Get("status"))
				assert.Equal(t, "false", q.Get("closed"))
				writeJobs(w, nil)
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

		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				writeJSON(w, findingsReview)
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
		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("closed") == "false" {
					gotBranch = r.URL.Query().Get("branch")
				}
				writeJobs(w, nil)
			}).
			Build()

		_, err := runFixOpenIn(t, repo.Dir, "feature-branch", false, true, false, fixOptions{agentName: "test"})
		require.NoError(t, err, "runFixOpen")
		assert.Equal(t, "feature-branch", gotBranch)
	})

	t.Run("server error", func(t *testing.T) {
		_ = newMockDaemonBuilder(t).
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
		// (all-branches mode) — filterReachableJobs must be skipped.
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

		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				writeJSON(w, findingsReview)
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
		// should survive filterReachableJobs (branchOnly path).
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

		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				reviewCalls.Add(1)
				writeJSON(w, findingsReview)
			}).
			Build()

		out, err := runFixOpenIn(t, repo.Dir, "target-branch", false, true, false, fixOptions{agentName: "test", reasoning: "fast"})
		require.NoError(t, err, "runFixOpen with explicit branch")
		// Only job 40 matches; job 41 has wrong branch
		assert.Contains(t, out, "Found 1 open job(s)")
		assert.Equal(t, int32(1), reviewCalls.Load())
	})
}

func TestFilterFixCandidateJobsRequiresFailedActionableReviews(t *testing.T) {
	failed := "F"
	failedSpaced := " f "
	passed := "P"
	empty := ""
	commitID := int64(42)

	jobs := []storage.ReviewJob{
		{ID: 10, JobType: storage.JobTypeReview, Verdict: &failed},
		{ID: 11, JobType: storage.JobTypeRange, Verdict: &failed},
		{ID: 12, JobType: storage.JobTypeDirty, Verdict: &failed},
		{ID: 13, JobType: storage.JobTypeCompact, Verdict: &failed},
		{ID: 14, JobType: storage.JobTypeSynthesis, Verdict: &failed},
		{ID: 15, JobType: "", CommitID: &commitID, Verdict: &failedSpaced},
		{ID: 16, JobType: storage.JobTypeTask, GitRef: "refactor", OutputPrefix: analyze.BuildOutputPrefix("refactor", []string{"main.go"})},
		{ID: 20, JobType: storage.JobTypeReview, Verdict: &passed},
		{ID: 21, JobType: storage.JobTypeReview, Verdict: nil},
		{ID: 22, JobType: storage.JobTypeReview, Verdict: &empty},
		{ID: 23, JobType: storage.JobTypeFix, Verdict: &failed},
		{ID: 24, JobType: storage.JobTypeTask, GitRef: "run:lint", Verdict: &failed},
		{ID: 25, JobType: storage.JobTypeInsights, Verdict: &failed},
		{ID: 26, JobType: storage.JobTypeClassify, Verdict: &failed},
		{ID: 27, JobType: storage.JobTypeTask, GitRef: "refactor"},
		{ID: 28, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCI, Verdict: &failed},
	}

	filtered := filterFixCandidateJobs(jobs)
	gotIDs := make([]int64, 0, len(filtered))
	for _, job := range filtered {
		gotIDs = append(gotIDs, job.ID)
	}

	assert.Equal(t, []int64{10, 11, 12, 13, 14, 15, 16}, gotIDs)
}

func TestRunFixOpenOrdering(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	repoBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	failVerdict := "F"

	build := func() {
		// Return newest first (as the API does)
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
		}}}
		newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, findingsReview)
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
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
		}).
		Build()

	out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test", reasoning: "fast"})
	require.NoError(t, err)

	assert.Contains(t, out, "Found 1 open job(s)")
	assert.Contains(t, out, "Found 1 new open job(s)")
	assert.Equal(t, 3, jobs.queryCount())
}

func TestRunFixOpenRecoversFromDaemonRestartOnRequery(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
					writeJobs(w, []storage.ReviewJob{
						{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
						{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
					})
					return
				}
				writeJobs(w, nil)
				return
			}
			writeJobs(w, []storage.ReviewJob{
				{ID: 20, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch},
			})
		case "/api/review":
			writeJSON(w, findingsReview)
		case "/api/comment":
			w.WriteHeader(http.StatusCreated)
		case "/api/review/close":
			w.WriteHeader(http.StatusOK)
		case "/api/ping":
			writeJSON(w, daemon.PingInfo{OK: true, Service: "roborev", Version: version.Version})
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	var ensureCalls atomic.Int32
	patchFixDaemonRetryForTest(t, func() error {
		ensureCalls.Add(1)
		serverAddr = recoveryServer.URL
		return nil
	})

	var openQueryCount atomic.Int32
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("closed") == "false" && q.Get("limit") == "0" {
				openQueryCount.Add(1)
				writeJobs(w, []storage.ReviewJob{
					{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch, JobType: storage.JobTypeReview, Verdict: &failVerdict},
				})
				return
			}
			writeJobs(w, []storage.ReviewJob{
				{ID: 10, Status: storage.JobStatusDone, Agent: "test", Branch: repoBranch},
			})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			// Simulate daemon death: remove runtime file so
			// getDaemonEndpoint falls back to serverAddr, then
			// point serverAddr at a dead address.
			removeAllDaemonFiles(t)
			serverAddr = deadURL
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
		dir := newTestGitRepo(t).Dir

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
		repo := newTestGitRepo(t)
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
			repo := newTestGitRepo(t)
			repo.CommitFile("file.txt", "original", "base")
			if tc.editPath == "sub/file.txt" {
				sub := newTestGitRepo(t)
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
			repo := createTestRepo(t, map[string]string{"file": "base"})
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
			ts, _ := newMockServer(t, MockServerOpts{})
			patchServerAddr(t, ts.URL)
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
					assert.NotContains(buildFixOutcomeResponse(result, "fix", "guidelines"), "left uncommitted")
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
			repo := createTestRepo(t, map[string]string{"file": "base"})
			repo.WriteFile("private-notes.py", "notes")
			if tc.name == "stage nested repo" {
				sub := createTestRepo(t, map[string]string{"a": "base"})
				repo.Run("clone", sub.Dir, tc.path)
			} else if tc.path == "sub" {
				sub := createTestRepo(t, map[string]string{"a": "base"})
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
				if len(prompts) == 1 {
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
	repo := newTestGitRepo(t)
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
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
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

func TestBuildBatchFixPrompt(t *testing.T) {
	entries := []batchEntry{
		{
			jobID: 123,
			job:   &storage.ReviewJob{GitRef: "abc123def456", JobType: storage.JobTypeReview},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Found bug in foo.go"), Output: "Found bug in foo.go",
			},
		},
		{
			jobID: 456,
			job:   &storage.ReviewJob{GitRef: "deadbeef1234", JobType: storage.JobTypeReview},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Missing error check in bar.go"), Output: "Missing error check in bar.go",
			},
		},
	}

	prompt := buildBatchFixPromptWithMetadata(entries, "", config.FixCommitMetadata{}, "")

	// Header
	assert.Contains(t, prompt, "# Batch Fix Request")
	assert.Contains(t, prompt, "Address all findings across all reviews in a single pass")

	// Per-review sections with numbered headers
	assert.Contains(t, prompt, "## Review 1 (Job 123 — abc123d)")
	assert.Contains(t, prompt, "Reviewed git ref: \"abc123def456\".")
	assert.Contains(t, prompt, "Found bug in foo.go")
	assert.Contains(t, prompt, "## Review 2 (Job 456 — deadbee)")
	assert.Contains(t, prompt, "Reviewed git ref: \"deadbeef1234\".")
	assert.Contains(t, prompt, "Missing error check in bar.go")
	assert.Contains(t, prompt, "inspect the relevant repository history")

	// Instructions footer
	assert.Contains(t, prompt, "## Instructions")
	assert.Contains(t, prompt, "git commit")
}

func TestSplitIntoBatches(t *testing.T) {
	makeEntry := func(id int64, outputSize int) batchEntry {
		return batchEntry{
			jobID: id,
			job:   &storage.ReviewJob{GitRef: fmt.Sprintf("sha%d", id)},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict(strings.Repeat("x", outputSize)), Output: strings.Repeat("x", outputSize),
			},
		}
	}

	t.Run("all fit in one batch", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{MaxSize: 100000})
		assert.Len(t, batches, 1)
		assert.Len(t, batches[0], 3)
	})

	t.Run("splits when exceeding limit", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 500),
			makeEntry(2, 500),
			makeEntry(3, 500),
		}
		// Set limit small enough that not all fit (overhead ~300 bytes + entry ~530 each)
		maxSize := 1000
		batches := splitIntoBatches(entries, batchSplitOptions{MaxSize: maxSize})
		assert.GreaterOrEqual(t, len(batches), 2)
		// All entries should be present across batches
		total := 0
		for _, b := range batches {
			total += len(b)
		}
		assert.Equal(t, 3, total)
	})

	t.Run("oversized single review gets own batch", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 100),
			makeEntry(2, 5000), // oversized
			makeEntry(3, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{MaxSize: 1000})
		assert.GreaterOrEqual(t, len(batches), 2)
		// The oversized entry should be alone in its batch
		found := false
		for _, b := range batches {
			for _, e := range b {
				if e.jobID == 2 && len(b) == 1 {
					found = true
				}
			}
		}
		assert.True(t, found)
	})

	t.Run("empty input", func(t *testing.T) {
		batches := splitIntoBatches(nil, batchSplitOptions{MaxSize: 100000})
		assert.Empty(t, batches)
	})

	t.Run("built prompt respects size estimate", func(t *testing.T) {
		// Verify that splitIntoBatches size accounting matches buildBatchFixPrompt output.
		entries := []batchEntry{
			makeEntry(1, 200),
			makeEntry(2, 200),
			makeEntry(3, 200),
			makeEntry(4, 200),
			makeEntry(5, 200),
		}
		maxSize := 1000
		batches := splitIntoBatches(entries, batchSplitOptions{MaxSize: maxSize})
		for _, batch := range batches {
			prompt := buildBatchFixPromptWithMetadata(batch, "", config.FixCommitMetadata{}, "")
			// Single-entry batches that are inherently oversized are allowed to exceed.
			assert.False(t, len(batch) > 1 && len(prompt) > maxSize)
		}
	})

	t.Run("preserves order", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(10, 100),
			makeEntry(20, 100),
			makeEntry(30, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{MaxSize: 100000})
		assert.Len(t, batches, 1)
		for i, want := range []int64{10, 20, 30} {
			assert.Equal(t, want, batches[0][i].jobID)
		}
	})

	t.Run("severity filter adds overhead", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 200),
			makeEntry(2, 200),
			makeEntry(3, 200),
		}
		// With severity, the overhead is larger so entries may split
		// into more batches than without severity.
		batchesNoSev := splitIntoBatches(entries, batchSplitOptions{MaxSize: 1200})
		batchesWithSev := splitIntoBatches(entries, batchSplitOptions{MaxSize: 1200, MinSeverity: "high"})
		assert.GreaterOrEqual(t, len(batchesWithSev), len(batchesNoSev), "severity filter should not reduce batch count: "+
			"without=%d, with=%d", len(batchesNoSev), len(batchesWithSev))
		// Verify the prompt respects the size estimate
		for i, batch := range batchesWithSev {
			p := buildBatchFixPromptWithMetadata(batch, "high", config.FixCommitMetadata{}, "")
			assert.False(t, len(batch) > 1 && len(p) > 1200, "batch %d prompt size %d exceeds limit 1200", i, len(p))
		}
	})

	t.Run("configured policy uses exact real-prompt boundary", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 120),
			makeEntry(2, 120),
			makeEntry(3, 120),
		}
		policy := "Verify each premise before editing."
		metadata := config.FixCommitMetadata{Author: "Fixer <fixer@example.com>"}
		maxSize := len(buildBatchFixPromptWithMetadata(entries[:2], "high", metadata, policy))
		opts := batchSplitOptions{
			MaxSize:       maxSize,
			MinSeverity:   "high",
			Metadata:      metadata,
			FixGuidelines: policy,
		}

		exact := splitIntoBatches(entries, opts)
		require.Len(t, exact, 2)
		assert.Len(t, exact[0], 2)
		assert.LessOrEqual(t, len(buildBatchFixPromptWithMetadata(exact[0], "high", metadata, policy)), maxSize)

		opts.MaxSize--
		split := splitIntoBatches(entries, opts)
		assert.Greater(t, len(split), len(exact))
	})

	t.Run("count cap forces multiple batches when size would allow one", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
			makeEntry(4, 100),
			makeEntry(5, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{
			MaxSize:  100000,
			MaxCount: 2,
		})
		require.Len(t, batches, 3)
		assert.Len(t, batches[0], 2)
		assert.Len(t, batches[1], 2)
		assert.Len(t, batches[2], 1)
	})

	t.Run("count cap and size cap, count cap dominates", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{
			MaxSize:  100000,
			MaxCount: 1,
		})
		require.Len(t, batches, 3)
		for _, b := range batches {
			assert.Len(t, b, 1)
		}
	})

	t.Run("size cap and count cap, size cap dominates", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 500),
			makeEntry(2, 500),
			makeEntry(3, 500),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{
			MaxSize:  1000,
			MaxCount: 100,
		})
		assert.GreaterOrEqual(t, len(batches), 2,
			"size cap forces a split even though count cap is far higher")
	})

	t.Run("count cap = 0 means unbounded", func(t *testing.T) {
		entries := []batchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
			makeEntry(4, 100),
		}
		batches := splitIntoBatches(entries, batchSplitOptions{
			MaxSize:  100000,
			MaxCount: 0,
		})
		require.Len(t, batches, 1)
		assert.Len(t, batches[0], 4)
	})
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
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
	patchServerAddr(t, ts.URL)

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

	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
	serverAddr = ts.URL

	err := enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha)
	require.ErrorIs(t, err, daemon.ErrDaemonAccessDenied)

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
	patchServerAddr(t, ts.URL)

	_, err := hasJobForSHAContext(t.Context(), ts.URL, "synthetic-sha")
	require.ErrorIs(t, err, daemon.ErrDaemonAccessDenied)
}

func TestHasJobResponseContextReturnsAccessDeniedOnUnauthorized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	patchServerAddr(t, ts.URL)

	_, err := hasJobResponseContext(t.Context(), ts.URL, 123, "roborev-fix", "Fix applied")
	require.ErrorIs(t, err, daemon.ErrDaemonAccessDenied)
}

func TestEnqueueIfNeededAvoidsDuplicatePostAfterConnectionDrop(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	var firstPostCount atomic.Int32
	var recoveryPostCount atomic.Int32
	var jobExists atomic.Bool

	startServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			writeJobs(w, nil)
		case "/api/enqueue":
			firstPostCount.Add(1)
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
			writeJobs(w, jobs)
		case "/api/enqueue":
			recoveryPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer recoveryServer.Close()

	patchFixDaemonRetryForTest(t, func() error {
		serverAddr = recoveryServer.URL
		return nil
	})
	serverAddr = startServer.URL

	err := enqueueIfNeeded(t.Context(), startServer.URL, repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.EqualValues(t, 1, firstPostCount.Load())
	assert.EqualValues(t, 0, recoveryPostCount.Load())
}

func TestEnqueueIfNeededSkipsEnqueueAfterTransientProbeFailure(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
			writeJobs(w, []storage.ReviewJob{{ID: 42, GitRef: sha}})
		case "/api/enqueue":
			enqueueCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	serverAddr = ts.URL

	err := enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha)
	require.NoError(t, err, "enqueueIfNeeded: %v")

	assert.EqualValues(t, 0, enqueueCalls.Load())
	assert.GreaterOrEqual(t, jobsCalls.Load(), int32(2))
}

func TestEnqueueIfNeededVerificationFailureReturnsErrorWithoutDuplicatePost(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	sha := repo.Run("rev-parse", "HEAD")

	var firstPostCount atomic.Int32
	var recoveryPostCount atomic.Int32

	startServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			writeJobs(w, nil)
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
		serverAddr = recoveryServer.URL
		return nil
	})
	serverAddr = startServer.URL

	err := enqueueIfNeeded(t.Context(), startServer.URL, repo.Dir, sha)
	require.Error(t, err)

	require.Contains(t, err.Error(), "verify enqueue after retryable failure")
	assert.EqualValues(t, 1, firstPostCount.Load())
	assert.EqualValues(t, 0, recoveryPostCount.Load())
}

func TestEnqueueIfNeededDeadlineExceededCancelsProbeRequest(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
	serverAddr = ts.URL

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	err := enqueueIfNeeded(ctx, ts.URL, repo.Dir, sha)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualValues(t, 0, enqueueCalls.Load())
}

func TestEnqueueIfNeededRefreshesProbeAddressAfterConnectionError(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
			writeJobs(w, []storage.ReviewJob{{ID: 42, GitRef: sha}})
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
		serverAddr = recoveryServer.URL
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

	oldServerAddr := serverAddr
	serverAddr = ts.URL
	t.Cleanup(func() { serverAddr = oldServerAddr })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks until the request context ends
	defer cancel()

	_, err := queryOpenJobs(ctx, "/tmp/repo", "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRunFixList(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})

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
		newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(49, "Missing validation").
			WithReview(42, "Missing error handling").
			Build()

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
		newMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).Build()

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
		newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(46, "Missing error handling").
			Build()

		_, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{46}, jobs.fetchedIDs())
	})

	t.Run("keeps this clone's reviews of commits that are gone", func(t *testing.T) {
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 45, RepoPath: repo.Dir + "/", GitRef: strings.Repeat("a", 40), Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
		}}}
		newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(45, "Missing error handling").
			Build()

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Job #45")
	})

	t.Run("lists open jobs with details", func(t *testing.T) {
		finishedAt := time.Date(2024, 6, 15, 10, 30, 0, 0, time.UTC)
		verdict := "F"

		_ = newMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{{
				ID:            42,
				RepoPath:      repo.Dir,
				GitRef:        repo.HeadSHA(),
				Branch:        "feature-branch",
				CommitSubject: "Fix the widget",
				Agent:         "claude-code",
				Model:         "claude-3-opus",
				Status:        storage.JobStatusDone,
				JobType:       storage.JobTypeReview,
				FinishedAt:    &finishedAt,
				Verdict:       &verdict,
			}}).
			WithReview(42, "Found 3 issues:\n- Missing error handling\n- Unused variable").
			Build()
			// serverAddr is patched by daemonFromHandler called inside Build()

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err, "runFixList")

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
		_ = newMockDaemonBuilder(t).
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

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
		_ = newMockDaemonBuilder(t).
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

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
				_ = newMockDaemonBuilder(t).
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

				out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
					return runFixList(cmd, "", true, false, false, false)
				})
				require.NoError(t, err)

				assert.Contains(t, out, "Files:    "+tc.want+"\n")
			})
		}
	})

	t.Run("no open jobs", func(t *testing.T) {
		_ = newMockDaemonBuilder(t).
			WithJobs([]storage.ReviewJob{}).
			Build()

		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, false, false)
		})
		require.NoError(t, err, "runFixList")

		assert.Contains(t, out, "No open jobs found")
	})

	t.Run("respects newest-first flag", func(t *testing.T) {
		failVerdict := "F"
		// API returns newest first
		jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
			{ID: 30, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 20, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
			{ID: 10, RepoPath: repo.Dir, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, Verdict: &failVerdict},
		}}}
		_ = newMockDaemonBuilder(t).
			WithHandler("/api/jobs", jobs.handle).
			WithReview(30, "findings").
			WithReview(20, "findings").
			WithReview(10, "findings").
			Build()

		_, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			return runFixList(cmd, "", true, false, true, false)
		})
		require.NoError(t, err, "runFixList: %v")

		assert.Equal(t, []int64{30, 20, 10}, jobs.fetchedIDs())
	})
}

func TestTruncateString(t *testing.T) {
	tests := []struct {
		s      string
		maxLen int
		want   string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello world", 8, "hello..."},
		{"hello world", 5, "he..."},
		{"hi", 3, "hi"},
		{"hello", 3, "hel"},
		{"", 10, ""},
		// Edge cases for maxLen <= 0
		{"hello", 0, ""},
		{"hello", -1, ""},
		// Unicode handling: ensure multi-byte characters aren't split
		{"こんにちは世界", 5, "こん..."},      // Japanese: maxLen=5, output is 2 chars + "..." = 5 runes
		{"こんにちは", 10, "こんにちは"},       // Japanese: fits within limit
		{"Hello 世界!", 8, "Hello..."}, // Mixed ASCII and Unicode
		{"🎉🎊🎁🎄🎅", 3, "🎉🎊🎁"},          // Emoji: exactly 3 runes
		{"🎉🎊🎁🎄🎅", 4, "🎉..."},         // Emoji: truncate with ellipsis
	}

	for _, tt := range tests {
		got := truncateString(tt.s, tt.maxLen)
		assert.Equal(t, tt.want, got)
	}
}

// setupWorktree creates a main repo with a commit and a worktree, returning
// the main repo and the worktree directory path.
func setupWorktree(t *testing.T) (mainRepo *TestGitRepo, worktreeDir string) {
	t.Helper()
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")

	wtDir := t.TempDir()
	os.Remove(wtDir)
	repo.Run("worktree", "add", "-b", "wt-branch", wtDir)
	return repo, wtDir
}

// setupWorktreeMockDaemon sets up a mock daemon that captures the repo query
// param from /api/jobs requests, returning empty results.
func setupWorktreeMockDaemon(t *testing.T) (receivedRepo *string) {
	t.Helper()
	var repo string
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			repo = r.URL.Query().Get("repo")
			assert.Empty(t, r.URL.Query().Get("include_findings"))
			writeJobs(w, nil)
		}).
		Build()
	return &repo
}

func TestFixWorktreeRepoResolution(t *testing.T) {
	t.Run("runFixList sends main repo path", func(t *testing.T) {
		receivedRepo := setupWorktreeMockDaemon(t)
		repo, worktreeDir := setupWorktree(t)
		chdir(t, worktreeDir)

		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		require.NoError(t, runFixList(cmd, "", true, false, false, false))

		require.NotEmpty(t, *receivedRepo, "expected repo param to be sent")
		assert.Equal(t, *receivedRepo, repo.Dir)
	})

	t.Run("runFixOpen sends main repo path", func(t *testing.T) {
		receivedRepo := setupWorktreeMockDaemon(t)
		repo, worktreeDir := setupWorktree(t)
		chdir(t, worktreeDir)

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
		repo, worktreeDir := setupWorktree(t)
		chdir(t, worktreeDir)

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
	repo, worktreeDir := setupWorktree(t)
	chdir(t, worktreeDir)

	resolvedWorktreeDir, err := filepath.EvalSymlinks(worktreeDir)
	require.NoError(t, err)

	roots, err := resolveCurrentRepoRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, resolvedWorktreeDir, roots.worktreeRoot)
	assert.Equal(t, repo.Dir, roots.mainRepoRoot)
}

func TestResolveCurrentBranchFilter(t *testing.T) {
	t.Run("uses worktree branch when branch omitted", func(t *testing.T) {
		_, worktreeDir := setupWorktree(t)
		assert.Equal(t, "wt-branch", resolveCurrentBranchFilter(t.Context(), worktreeDir, "", false))
	})

	t.Run("returns explicit branch", func(t *testing.T) {
		repo := newTestGitRepo(t)
		repo.CommitFile("a.txt", "a", "initial")
		assert.Equal(t, "feature/custom", resolveCurrentBranchFilter(t.Context(), repo.Dir, "feature/custom", false))
	})

	t.Run("returns empty string for all branches", func(t *testing.T) {
		repo := newTestGitRepo(t)
		repo.CommitFile("a.txt", "a", "initial")
		assert.Empty(t, resolveCurrentBranchFilter(t.Context(), repo.Dir, "", true))
	})
}

func TestFixSingleJobSkipsPassVerdict(t *testing.T) {
	repo := createTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	var closeCalls atomic.Int32
	var agentCalled atomic.Int32

	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "No issues found.",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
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
	patchServerAddr(t, wrapper.URL)

	cmd, output := newTestCmd(t)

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
	err := fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
	require.NoError(t, err, "fixSingleJob")

	outputStr := output.String()
	assert.Contains(t, outputStr, "review passed, skipping fix")
	assert.EqualValues(t, 0, agentCalled.Load())
	assert.EqualValues(t, 1, closeCalls.Load())
}

func TestFixBatchSkipsPassVerdict(t *testing.T) {
	repo := createTestRepo(t, map[string]string{
		"main.go": "package main\n",
	})

	var mu sync.Mutex
	var closedJobIDs []int64

	passVerdict := "P"

	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("id") == "10" {
				writeJobs(w, []storage.ReviewJob{{ID: 10, Status: storage.JobStatusDone, Agent: "test", Verdict: &passVerdict}})
			} else if q.Get("id") == "20" {
				writeJobs(w, []storage.ReviewJob{{ID: 20, Status: storage.JobStatusDone, Agent: "test"}})
			} else {
				writeJobs(w, nil)
			}
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			jobID := r.URL.Query().Get("job_id")
			if jobID == "10" {
				writeJSON(w, storage.Review{
					VerdictBool: testutil.ReviewFixtureVerdict("No issues found."),
					JobID:       10,
					Output:      "No issues found.",
				})
			} else {
				writeJSON(w, storage.Review{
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

	out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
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
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
		}).
		Build()

	out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			jobIDStr := q.Get("id")
			if jobIDStr == "" {
				writeJobs(w, nil)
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
			writeJobs(w, []storage.ReviewJob{
				{ID: id, Status: status, Agent: "test"},
			})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
		}).
		Build()
}

func TestRunFixWithSeenExplicitAbortsOnError(t *testing.T) {
	// Explicit job IDs (seen == nil): failure should return an error
	// so the CLI exits non-zero for scripting/CI reliability.
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})

	var processedJobs []int64
	var mu sync.Mutex
	setupFixErrorMockDaemon(t, &processedJobs, &mu)

	_, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})

	var processedJobs []int64
	var mu sync.Mutex
	setupFixErrorMockDaemon(t, &processedJobs, &mu)

	seen := make(map[int64]bool)
	out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})

	patchFixDaemonRetryForTest(t, func() error {
		return nil
	})

	deadURL := "http://127.0.0.1:1"
	var daemonDead atomic.Bool
	_ = newMockDaemonBuilder(t).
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
			writeJobs(w, []storage.ReviewJob{{ID: 10, Status: storage.JobStatusDone, Agent: "test"}})
			// Simulate daemon death after responding
			daemonDead.Store(true)
			removeAllDaemonFiles(t)
			serverAddr = deadURL
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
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
	_, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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

func TestBuildBatchFixPromptMinSeverity(t *testing.T) {
	entries := []batchEntry{
		{
			jobID: 1,
			job:   &storage.ReviewJob{GitRef: "abc123"},
			review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("issue found"), Output: "issue found",
			},
		},
	}

	t.Run("no filter", func(t *testing.T) {
		p := buildBatchFixPromptWithMetadata(entries, "", config.FixCommitMetadata{}, "")
		assert.NotContains(t, p, "Severity filter", "empty minSeverity should not inject filter")
	})

	t.Run("critical filter", func(t *testing.T) {
		p := buildBatchFixPromptWithMetadata(entries, "critical", config.FixCommitMetadata{}, "")
		assert.Contains(t, p, "Severity filter", "critical minSeverity should inject filter")
		assert.Contains(t, p, "Only include Critical", "instruction should mention Critical only")
	})
}

// reachableIDs returns the IDs of the jobs filterReachableJobs keeps.
func reachableIDs(t *testing.T, repoDir, branchOverride string, jobs []storage.ReviewJob) []int64 {
	t.Helper()
	var ids []int64
	for _, j := range filterReachableJobs(t.Context(), repoDir, branchOverride, jobs) {
		ids = append(ids, j.ID)
	}
	return ids
}

func TestFilterReachableJobs(t *testing.T) {
	repo := newTestGitRepo(t)
	mainSHA := repo.CommitFile("a.txt", "a", "commit on main")

	// Detect the default branch name (may be "main" or "master")
	defaultBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))

	// Create a divergent branch with its own commit
	repo.Run("checkout", "-b", "other-branch")
	otherSHA := repo.CommitFile("b.txt", "b", "commit on other")
	repo.Run("checkout", defaultBranch)

	tests := []struct {
		name           string
		branchOverride string // non-empty for --list with --branch
		jobs           []storage.ReviewJob
		wantIDs        []int64
	}{
		{
			name:    "branchless compact included on current branch",
			jobs:    []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}, {ID: 31, JobType: storage.JobTypeCompact, GitRef: "compact-other", Branch: "elsewhere"}},
			wantIDs: []int64{30},
		},
		{
			name:           "branch override excludes branchless compact",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}},
			wantIDs:        nil,
		},
		{
			name:    "reachable commit with matching branch included",
			jobs:    []storage.ReviewJob{{ID: 1, GitRef: mainSHA, Branch: defaultBranch}},
			wantIDs: []int64{1},
		},
		{
			name:    "unreachable SHA different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA, Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "unreachable SHA same branch included (rebase)",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA, Branch: defaultBranch}},
			wantIDs: []int64{2},
		},
		{
			name:    "reachable SHA no branch included",
			jobs:    []storage.ReviewJob{{ID: 14, GitRef: mainSHA}},
			wantIDs: []int64{14},
		},
		{
			name:    "unreachable SHA no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA}},
			wantIDs: nil,
		},
		{
			name: "mixed matching and non-matching branches",
			jobs: []storage.ReviewJob{
				{ID: 1, GitRef: mainSHA, Branch: defaultBranch},
				{ID: 2, GitRef: otherSHA, Branch: "other-branch"},
			},
			wantIDs: []int64{1},
		},
		{
			name:    "empty GitRef matching branch included",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: "", Branch: defaultBranch}},
			wantIDs: []int64{3},
		},
		{
			name:    "empty GitRef different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: "", Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "empty GitRef no branch included",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: ""}},
			wantIDs: []int64{3},
		},
		{
			name:    "dirty ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty", Branch: defaultBranch}},
			wantIDs: []int64{4},
		},
		{
			name:    "dirty ref different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty", Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "dirty ref no branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty"}},
			wantIDs: []int64{4},
		},
		{
			name:    "range ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: otherSHA + ".." + mainSHA, Branch: defaultBranch}},
			wantIDs: []int64{5},
		},
		{
			name:    "range ref unreachable end different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: mainSHA + ".." + otherSHA, Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "range ref unreachable end same branch included (rebase)",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: mainSHA + ".." + otherSHA, Branch: defaultBranch}},
			wantIDs: []int64{5},
		},
		{
			name:    "range ref reachable end no branch included",
			jobs:    []storage.ReviewJob{{ID: 15, GitRef: otherSHA + ".." + mainSHA}},
			wantIDs: []int64{15},
		},
		{
			name:    "range ref unreachable end no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: "abc123..def456"}},
			wantIDs: nil,
		},
		{
			name:    "unknown SHA no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 6, GitRef: "0000000000000000000000000000000000000000"}},
			wantIDs: nil,
		},
		{
			name:    "task ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 7, GitRef: "run", Branch: defaultBranch, JobType: storage.JobTypeTask}},
			wantIDs: []int64{7},
		},
		{
			name:    "task ref different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 8, GitRef: "analyze", Branch: "other-branch", JobType: storage.JobTypeTask}},
			wantIDs: nil,
		},
		{
			name:    "task ref no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 9, GitRef: "custom-label", JobType: storage.JobTypeTask}},
			wantIDs: nil,
		},
		{
			name:           "branch override includes matching dirty ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 10, GitRef: "dirty", Branch: "other-branch"}},
			wantIDs:        []int64{10},
		},
		{
			name:           "branch override excludes non-matching dirty ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 11, GitRef: "dirty", Branch: defaultBranch}},
			wantIDs:        nil,
		},
		{
			name:           "branch override includes matching SHA ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 12, GitRef: otherSHA, Branch: "other-branch"}},
			wantIDs:        []int64{12},
		},
		{
			name:           "branch override excludes non-matching SHA ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 13, GitRef: mainSHA, Branch: defaultBranch}},
			wantIDs:        nil,
		},
		{
			name:           "branch override excludes branchless current lineage ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 16, GitRef: mainSHA}},
			wantIDs:        nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Dir, tt.branchOverride, tt.jobs))
		})
	}
}

func TestFilterReachableJobsDetachedHead(t *testing.T) {
	repo := newTestGitRepo(t)
	baseSHA := repo.CommitFile("a.txt", "a", "initial")
	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	repo.Run("checkout", "--detach", baseSHA)
	parentSHA := repo.CommitFile("b.txt", "b", "detached parent")
	headSHA := repo.CommitFile("c.txt", "c", "detached head")

	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name:    "detached head includes branchless compact",
			jobs:    []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}},
			wantIDs: []int64{30},
		},
		{
			name: "detached head includes commits back to first branch commit",
			jobs: []storage.ReviewJob{
				{ID: 1, GitRef: headSHA},
				{ID: 2, GitRef: parentSHA},
				{ID: 3, GitRef: baseSHA, Branch: defaultBranch},
			},
			wantIDs: []int64{1, 2, 3},
		},
		{
			name:    "detached head includes range ending in detached commit",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: baseSHA + "..HEAD"}},
			wantIDs: []int64{4},
		},
		{
			name: "dirty refs stay excluded on detached HEAD",
			jobs: []storage.ReviewJob{
				{ID: 5, GitRef: "dirty", Branch: "some-branch"},
				{ID: 6, GitRef: "dirty"},
			},
			wantIDs: nil,
		},
		{
			name:    "unrelated refs are excluded on detached HEAD",
			jobs:    []storage.ReviewJob{{ID: 7, GitRef: "does-not-resolve"}},
			wantIDs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Dir, "", tt.jobs))
		})
	}
}

func TestFilterReachableJobsDetachedMergeHead(t *testing.T) {
	repo := newTestGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base")

	repo.Run("checkout", "-b", "feature-side")
	featureSHA := repo.CommitFile("feature.txt", "feature", "feature")

	repo.Run("checkout", "--detach", baseSHA)
	repo.Run("merge", "--no-ff", "feature-side", "-m", "detached merge")

	jobs := []storage.ReviewJob{
		{ID: 1, GitRef: featureSHA},
		{ID: 2, GitRef: baseSHA + ".." + featureSHA},
	}
	assert.Equal(t, []int64{1, 2}, reachableIDs(t, repo.Dir, "", jobs))
}

func TestRunFixOpenFiltersUnreachableJobs(t *testing.T) {
	repo, worktreeDir := setupWorktree(t)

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
	wtSHA := (&TestGitRepo{Dir: worktreeDir, t: t}).CommitFile("wt-file.txt", "wt", "worktree commit")

	failVerdict := "F"
	// Return jobs for both branches
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 100, Status: storage.JobStatusDone, Agent: "test", GitRef: mainOnlySHA, Branch: "main", JobType: storage.JobTypeReview, Verdict: &failVerdict},
		{ID: 200, Status: storage.JobStatusDone, Agent: "test", GitRef: wtSHA, Branch: "wt-branch", JobType: storage.JobTypeReview, Verdict: &failVerdict},
	}}}

	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
		}).
		Build()

	// Pass the worktree's branch for API query filtering, matching what
	// the CLI does when neither --all-branches nor --branch is set
	// (effectiveBranch is resolved to the current branch). allBranches
	// is false, so filterReachableJobs uses commit-graph reachability.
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
	repo := newTestGitRepo(t)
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

	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, findingsReview)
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

// TestFilterReachableJobsFeatureBranch verifies that on a feature
// branch, jobs from other branches are excluded even though their
// SHAs are reachable from HEAD. Branchless concrete refs are included only
// when they are outside trunk history.
func TestFilterReachableJobsFeatureBranch(t *testing.T) {
	repo := newTestGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base commit")

	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	mainOnlySHA := repo.CommitFile(
		"main-only.txt", "m", "main-only commit",
	)

	repo.Run("checkout", "-b", "feature-x")
	featureSHA := repo.CommitFile(
		"feature.txt", "f", "feature commit",
	)

	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name:    "feature branch commit included",
			jobs:    []storage.ReviewJob{{ID: 1, GitRef: featureSHA, Branch: "feature-x"}},
			wantIDs: []int64{1},
		},
		{
			name:    "base branch commit with base branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: mainOnlySHA, Branch: defaultBranch}},
			wantIDs: nil,
		},
		{
			name:    "base branch commit with no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: baseSHA}},
			wantIDs: nil,
		},
		{
			name:    "feature branch commit with no branch included",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: featureSHA}},
			wantIDs: []int64{5},
		},
		{
			name:    "base branch commit matching branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: mainOnlySHA, Branch: "feature-x"}},
			wantIDs: []int64{4},
		},
		{
			name: "mixed: matching and branchless survive",
			jobs: []storage.ReviewJob{
				{ID: 10, GitRef: featureSHA, Branch: "feature-x"},
				{ID: 20, GitRef: mainOnlySHA, Branch: defaultBranch},
				{ID: 30, GitRef: baseSHA, Branch: "other"},
			},
			wantIDs: []int64{10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Dir, "", tt.jobs))
		})
	}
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
			cmd := fixCmd()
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})

	originalAgent, err := agent.Get("test")
	require.NoError(t, err, "get test agent")
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			return "", errors.New("simulated claude session cap")
		},
	})
	t.Cleanup(func() { agent.Register(originalAgent) })

	ts, _ := newMockServer(t, MockServerOpts{
		ReviewOutput: "## Issues\n- Found issue",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test"}})
		},
	})
	patchServerAddr(t, ts.URL)

	cmd, _ := newTestCmd(t)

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
	err = fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})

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
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			switch id {
			case "10", "20":
				idNum := int64(10)
				if id == "20" {
					idNum = 20
				}
				writeJobs(w, []storage.ReviewJob{{ID: idNum, Status: storage.JobStatusDone, Agent: "test"}})
			default:
				writeJobs(w, nil)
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
			writeJSON(w, storage.Review{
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

	_, err = runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})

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

	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			var idNum int64
			switch id {
			case "10":
				idNum = 10
			case "20":
				idNum = 20
			default:
				writeJobs(w, nil)
				return
			}
			writeJobs(w, []storage.ReviewJob{{ID: idNum, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, storage.Review{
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
	_, err = runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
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

func TestFixJobDirect_RetryClassifiesAgentLimit(t *testing.T) {
	// fixJobDirect runs the agent twice when the first call leaves
	// uncommitted changes: once for the fix, once with commit
	// instructions. A quota or session-limit error on that second
	// call must produce *agentLimitError, not a swallowed warning.
	repo := newTestGitRepo(t)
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
				resetCLIUse(t)
				cliOutputIsTerminal = func(w io.Writer) bool {
					return outcome == "stdout commit" && w == os.Stdout || outcome != "stdout commit" && w == os.Stderr
				}
				t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
				repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
				before := repo.HeadSHA()
				md, rec := newCLIUseDaemon(t, MockRefineHooks{}, nil)
				md.State.mu.Lock()
				md.State.jobs[100] = &storage.ReviewJob{ID: 100, GitRef: "def456", JobType: storage.JobTypeReview, Agent: "test", Status: storage.JobStatusDone}
				md.State.reviews["def456"] = &storage.Review{ID: 2, JobID: 100, Agent: "test", Output: "Finding"}
				md.State.jobs[99] = &storage.ReviewJob{ID: 99, GitRef: "abc123", JobType: storage.JobTypeReview, Agent: "test", Status: storage.JobStatusDone}
				md.State.reviews["abc123"] = &storage.Review{ID: 1, JobID: 99, Agent: "test", Output: "Finding"}
				md.State.mu.Unlock()
				patchServerAddr(t, md.Server.URL)
				ep := mustParseEndpoint(t, md.Server.URL)
				cliUseEndpoint.Store(&ep)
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
				output, confirmation := captureStdoutStderr(t, func() {
					if batch {
						roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
						err = processFixBatch(t.Context(), cmd, roots, []int64{99, 100}, 1, opts, tracker)
					} else {
						err = fixSingleJob(cmd, repo.Dir, 99, opts, tracker)
					}
				})
				require.NoError(t, err)
				if outcome != "no change" {
					assert.NotEqual(t, before, repo.HeadSHA())
				}
				if outcome == "quiet commit" {
					assert.Empty(t, output)
					assert.Empty(t, confirmation)
					drainCLIReports()
					assert.Empty(t, rec.telemetryPosts())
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
					drainCLIReports()
				} else {
					// Action reports cross the mock daemon socket.
					require.Eventually(t, func() bool { return len(rec.telemetryPosts()) == len(events) }, 5*time.Second, 10*time.Millisecond)
				}
				posts := rec.telemetryPosts()
				require.Len(t, posts, len(events))
				var actualEvents []string
				for _, post := range posts {
					var body struct {
						Event string `json:"event"`
					}
					require.NoError(t, json.Unmarshal([]byte(post.body), &body))
					actualEvents = append(actualEvents, body.Event)
					assert.JSONEq(t, `{"event":"`+body.Event+`","properties":{"surface":"cli"}}`, post.body)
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
				dir = createTestRepo(t, map[string]string{"f.txt": "x"}).Dir
			}
			var calls atomic.Int32
			newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				resp := map[string]any{"jobs": []storage.ReviewJob{}}
				if q.Get("id") != "" {
					writeJSON(w, resp)
					return
				}
				switch n := calls.Add(1); {
				case tc.state == "later":
					// The first pass finds a job, so the later empty pass prints nothing.
					if n == 1 {
						resp["jobs"] = []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeReview, Verdict: new("F")}}
					}
				case n == 2:
					assert.Equal(t, "done", q.Get("status"))
					assert.Equal(t, "false", q.Get("closed"))
					assert.Equal(t, "1", q.Get("limit"))
					resp["jobs"] = []storage.ReviewJob{{ID: 1, Status: storage.JobStatusDone}}
					resp["stats"], resp["filtered_stats"] = storage.JobStats{Total: new(8), RepoCount: new(8)}, storage.JobStats{Total: new(3), RepoCount: new(3)}
					if tc.state == "singular" {
						resp["filtered_stats"] = storage.JobStats{Total: new(1), RepoCount: new(1)}
					}
					if tc.state == "empty" {
						resp["jobs"] = []storage.ReviewJob{}
						resp["filtered_stats"] = storage.JobStats{Total: new(0), RepoCount: new(0)}
					}
				}
				writeJSON(w, resp)
			}).Build()
			var stderr bytes.Buffer
			out, err := runWithOutput(t, dir, func(cmd *cobra.Command) error {
				cwd, err := os.Getwd()
				require.NoError(t, err)
				dir = cwd
				cmd.SetErr(&stderr)
				opts := fixOptions{quiet: tc.state == "quiet"}
				switch tc.mode {
				case "open":
					return runFixOpen(cmd, "", true, false, false, opts, nil)
				case "batch":
					return runFixBatch(cmd, nil, "", true, false, false, 5, opts, nil)
				default:
					return runCompact(cmd, compactOptions{allBranches: true, quiet: opts.quiet})
				}
			})
			require.NoError(t, err)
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

func TestOtherCloneJobAppliesRequiresEndpoint(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"file": "text"})
	applies, err := otherCloneJobApplies(t.Context(), repo.Dir, storage.ReviewJob{GitRef: "HEAD...HEAD"})
	require.NoError(t, err)
	assert.True(t, applies)
	for _, ref := range []string{"", "dirty", "task"} {
		applies, err := otherCloneJobApplies(t.Context(), repo.Dir, storage.ReviewJob{GitRef: ref})
		require.NoError(t, err)
		assert.False(t, applies, ref)
	}
}

func TestOtherCloneJobAppliesSkipsCompact(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"file": "text"})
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
	repo := createTestRepo(t, map[string]string{"file": "text"})
	local, remote := testUUID("local"), testUUID("remote")
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *mockRefineState) bool {
			writeJSON(w, storage.DaemonStatus{MachineID: &local})
			return true
		},
	})
	defer md.Close()
	roots := currentRepoRoots{mainRepoRoot: repo.Dir, worktreeRoot: repo.Dir}
	missing := strings.Repeat("a", 40)
	jobs, err := dropOtherCloneJobsMissingHere(t.Context(), roots, []storage.ReviewJob{
		{ID: 1, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &remote},
		{ID: 2, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &local},
		{ID: 3, RepoPath: repo.Dir, GitRef: missing},
	})
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, int64(2), jobs[0].ID)
	assert.Equal(t, int64(3), jobs[1].ID)
}

func markIncompletePanel(r *storage.Review) {
	r.Job.JobType = storage.JobTypeSynthesis
	r.VerdictBool = new(0)
	r.StructuredOutput = storage.StructuredOutput{"schema_version": 4, "summary": "Incomplete", "verdict": "pass", "findings": []any{}}
}

func TestIncompletePanelFix(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	review := storage.Review{JobID: 42, Job: &storage.ReviewJob{ID: 42, Status: storage.JobStatusDone, Verdict: new("F"), Agent: "test", GitRef: repo.HeadSHA()}}
	markIncompletePanel(&review)
	var writes atomic.Int32
	record := func(w http.ResponseWriter, r *http.Request) { writes.Add(1) }
	_ = newMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{*review.Job}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, review) }).
		WithHandler("/api/review/close", record).WithHandler("/api/comment", record).Build()
	var calls atomic.Int32
	counting := &agent.FakeAgent{NameStr: "test-incomplete", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) { calls.Add(1); return "", nil }}
	opts := fixOptions{agentName: counting.Name()}
	tracker := &fixSessionTracker{base: counting, out: io.Discard}
	command := followupCommand(getDaemonEndpoint())
	for _, mode := range []string{"single", "batch", "list", "quiet"} {
		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			switch mode {
			case "single":
				return fixSingleJob(cmd, repo.Dir, 42, opts, tracker)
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

func (a *resumableFixPrimary) WithAgentic(bool) agent.Agent                   { return a }
func (a *resumableFixPrimary) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }
func (a *resumableFixPrimary) WithSessionID(id string) agent.Agent {
	a.session = id
	return a
}

func TestFixBackupAgent(t *testing.T) {
	for _, mode := range []string{"missing backup", "rewrite config", "primary committed", "batch", "commit retry fails", "partial retry", "partial commit", "both commit", "both fail", "resume session", "cancel", "plan", "dirty plan"} {
		t.Run(mode, func(t *testing.T) {
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			var queued []string
			ts, state := newMockServer(t, MockServerOpts{ReviewOutput: "High: missing cancellation", OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
				var req daemon.EnqueueRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				queued = append(queued, req.GitRef)
				w.WriteHeader(http.StatusCreated)
			}, OnJobs: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("git_ref") != "" {
					writeJobs(w, nil)
					return
				}
				writeJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}, {ID: 8, Status: storage.JobStatusDone, Agent: "test"}})
			}})
			patchServerAddr(t, ts.URL)
			cfg := `fix_backup_agent = "test"`
			if mode == "missing backup" {
				cfg = "fix_backup_agent = \"codex\"\ncodex_cmd = \"missing-backup\""
			}
			setupConfigEnv(t, cfg, "")
			cmd, out := newTestCmd(t)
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
				roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
				require.NoError(t, processFixBatch(ctx, cmd, roots, []int64{7, 8}, 1, opts, tracker))
				assert.Len(t, primary, 1)
				assert.Len(t, backup, 2)
				return
			}
			err := fixSingleJob(cmd, repo.Dir, 7, opts, tracker)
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

func TestFixPanelCommitComment(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	failed := "F"
	newMockDaemonBuilder(t).
		WithReview(99, "Finding").
		WithJobs([]storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed, JobType: storage.JobTypeSynthesis, GitRef: "abc1234", CommitID: new(int64(42))}}).
		WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			var responses []storage.Response
			if r.URL.Query().Get("commit_id") == "42" {
				responses = append(responses, storage.Response{Responder: "alice", Response: "Keep the helper intact"})
			}
			writeJSON(w, map[string]any{"responses": responses})
		}).Build()
	var prompt string
	fixAgent := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, input string, _ io.Writer) (string, error) {
		prompt = input
		return "No changes", nil
	}}
	cmd, _ := newTestCmd(t)
	require.NoError(t, fixSingleJob(cmd, repo.Dir, 99, fixOptions{agentName: "test"}, &fixSessionTracker{base: fixAgent, out: io.Discard}))
	assert.Contains(t, prompt, "Keep the helper intact")
}

func TestFixOpenSkipsNewlyClosedReview(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f.txt": "x"})
	job := storage.ReviewJob{ID: 10, Branch: repo.Run("branch", "--show-current"), RepoPath: repo.Dir, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")}
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{job}}}
	newMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
		review := findingsReview
		review.Closed = true
		writeJSON(w, review)
	}).Build()
	out, err := runFixOpenIn(t, repo.Dir, "", false, false, false, fixOptions{agentName: "test"})
	require.NoError(t, err)
	assert.Contains(t, out, "Skipping job 10 (review closed)")
}

func TestFixBatchSkipsReviewClosedDuringEarlierBatch(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f": "x"})
	tester := agent.NewTestAgent()
	var reads atomic.Int32
	branch := repo.Run("branch", "--show-current")
	jobs := &fixJobsAPI{pages: [][]storage.ReviewJob{{
		{ID: 20, RepoPath: repo.Dir, Branch: branch, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
		{ID: 10, RepoPath: repo.Dir, Branch: branch, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
	}}}
	newMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			review := findingsReview
			if reads.Add(1) <= 2 {
				review.Output = "original batch findings"
			}
			if r.URL.Query().Get("job_id") == "20" && len(tester.Calls()) > 0 {
				review.Closed = true
			}
			writeJSON(w, review)
		}).Build()
	run := func(ids ...int64) string {
		t.Helper()
		out, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
			tracker := &fixSessionTracker{base: tester, out: io.Discard}
			return runFixBatch(cmd, ids, "", false, false, false, 1, fixOptions{agentName: "test"}, tracker)
		})
		require.NoError(t, err)
		return out
	}
	out := run()
	require.Len(t, tester.Calls(), 1)
	assert.Contains(t, tester.Calls()[0].Prompt, "original batch findings")
	assert.Contains(t, out, "Skipping job 20 (review closed)")
	assert.NotContains(t, out, "Batch 2/2")

	assert.Contains(t, run(20), "Batch 1/1 (jobs 20)")
	assert.Len(t, tester.Calls(), 2)
}

func TestFixBatchContinuesAfterMissingReview(t *testing.T) {
	repo := createTestRepo(t, map[string]string{"f": "x"})
	tester := agent.NewTestAgent()
	jobs := &fixJobsAPI{}
	var reads atomic.Int32
	newMockDaemonBuilder(t).WithHandler("/api/jobs", jobs.handle).WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("job_id") == "10" && reads.Add(1) == 2 {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		writeJSON(w, findingsReview)
	}).Build()
	cmd, out := newTestCmd(t)
	roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
	tracker := &fixSessionTracker{base: tester, out: io.Discard}
	require.NoError(t, processFixBatch(t.Context(), cmd, roots, []int64{10, 20}, 1, fixOptions{openOnly: true, agentName: "test"}, tracker))
	assert.Len(t, tester.Calls(), 1)
	assert.Contains(t, out.String(), "Warning: skipping job 10:")
	assert.Contains(t, out.String(), "Batch 2/2 (jobs 20)")
}

func TestEnqueueIfNeededSkipsHookRange(t *testing.T) {
	repo := createTestRepo(t, map[string]string{".roborev.toml": `post_commit_review = "branch"`})
	sha := repo.HeadSHA()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/enqueue" {
			calls.Add(1)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]int{"id": 99})
			return
		}
		q := r.URL.Query()
		if q.Get("job_type") != "" {
			assert.Equal(t, sha, q.Get("search"))
		}
		if q.Get("job_type") == storage.JobTypeRange && q.Get("search") == sha {
			writeJobs(w, []storage.ReviewJob{{ID: 42, JobType: storage.JobTypeRange, GitRef: "base.." + sha, Source: storage.JobSourcePostCommit, Status: storage.JobStatusQueued}})
			return
		}
		writeJobs(w, nil)
	}))
	defer ts.Close()
	patchServerAddr(t, ts.URL)
	require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha))
	assert.Zero(t, calls.Load())
}

func TestEnqueueIfNeededKeepsRangeAfterSynthesisError(t *testing.T) {
	repo := createTestRepo(t, map[string]string{".roborev.toml": `post_commit_review = "branch"`})
	sha := repo.HeadSHA()
	var calls atomic.Int32
	ts := newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("job_type") {
		case storage.JobTypeRange:
			writeJobs(w, []storage.ReviewJob{{ID: 42, JobType: storage.JobTypeRange, GitRef: "base.." + sha, Source: storage.JobSourcePostCommit, Status: storage.JobStatusQueued}})
		case storage.JobTypeSynthesis:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			writeJobs(w, nil)
		}
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]int{"id": 99})
	}).Build()
	require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, sha))
	assert.Zero(t, calls.Load())
}

func TestEnqueueIfNeededRangeLookupError(t *testing.T) {
	repo := createTestRepo(t, map[string]string{".roborev.toml": `post_commit_review = "branch"`})
	var calls atomic.Int32
	ts := newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("job_type") == storage.JobTypeRange {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJobs(w, nil)
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]int{"id": 99})
	}).Build()
	require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Dir, repo.HeadSHA()))
	assert.EqualValues(t, 1, calls.Load())
}
