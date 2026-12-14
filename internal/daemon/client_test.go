package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func createTestGitRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	tmpDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmpDir); err == nil {
		tmpDir = resolved
	}
	repoDir := filepath.Join(tmpDir, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v\n%s", args, out)
	}
	run("init")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "Test")
	testFile := filepath.Join(repoDir, "test.txt")
	require.NoError(t, os.WriteFile(testFile, []byte("test"), 0o644))
	run("add", ".")
	run("commit", "-m", "initial")
	return repoDir, run
}

func mockAPI(t *testing.T, handler http.HandlerFunc) *HTTPClient {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	ep, err := ParseEndpoint(s.URL)
	require.NoError(t, err, "ParseEndpoint")
	return NewHTTPClient(ep)
}

func assertRequest(t *testing.T, r *http.Request, method, path string) {
	t.Helper()
	assert.Equal(t, method, r.Method)
	assert.Equal(t, path, r.URL.Path)
}

func assertQuery(t *testing.T, r *http.Request, key, expected string) {
	t.Helper()
	assert.Equal(t, expected, r.URL.Query().Get(key), "query param %s", key)
}

func decodeJSON(t *testing.T, r *http.Request, v any) {
	t.Helper()
	require.NoError(t, json.NewDecoder(r.Body).Decode(v), "decode request")
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	require.NoError(t, json.NewEncoder(w).Encode(v), "encode response")
}

func TestHTTPClientGetReviewBySHAScopesLocalRepo(t *testing.T) {
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodGet, "/api/review")
		assertQuery(t, r, "sha", "abc123")
		assertQuery(t, r, "repo", "/tmp/repo")
		writeTestJSON(t, w, storage.Review{JobID: 1})
	})

	_, err := client.GetReviewBySHA(t.Context(), "/tmp/repo", "abc123")
	require.NoError(t, err)
}

func TestHTTPClientGetReviewBySHADoesNotSendLocalRepoToRemote(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodGet, "/api/review")
		assertQuery(t, r, "sha", "abc123")
		assertQuery(t, r, "repo", "")
		writeTestJSON(t, w, storage.Review{JobID: 1})
	}))
	t.Cleanup(server.Close)
	client := &HTTPClient{baseURL: server.URL, httpClient: server.Client(), remote: true}

	_, err := client.GetReviewBySHA(t.Context(), "/private/repo", "abc123")
	require.NoError(t, err)
}

func TestHTTPClientGetReviewBySHAFallsBackToMovedRepoJob(t *testing.T) {
	repoPath := t.TempDir()
	const sha = "abc123"
	var calls []string
	var callsMu sync.Mutex
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			if r.URL.Query().Has("job_id") {
				assert.Equal(t, "42", r.URL.Query().Get("job_id"))
				writeTestJSON(t, w, storage.Review{JobID: 42, Output: "moved review"})
				return
			}
			assert.Equal(t, sha, r.URL.Query().Get("sha"))
			assert.Equal(t, repoPath, r.URL.Query().Get("repo"))
			w.WriteHeader(http.StatusNotFound)
		case "/api/jobs":
			assert.Equal(t, "0", r.URL.Query().Get("limit"))
			assert.Equal(t, "true", r.URL.Query().Get("omit_prompt"))
			if r.URL.Query().Has("repo") {
				callsMu.Lock()
				calls = append(calls, "scoped")
				callsMu.Unlock()
				writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{}})
				return
			}
			callsMu.Lock()
			calls = append(calls, "fallback")
			callsMu.Unlock()
			writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{{
				ID: 42, GitRef: sha, RepoPath: repoPath, JobType: storage.JobTypeReview, Status: storage.JobStatusDone,
			}}})
		default:
			assert.Fail(t, "unexpected request", r.URL.Path)
		}
	})

	review, err := client.GetReviewBySHA(t.Context(), repoPath, sha)
	require.NoError(t, err)
	require.NotNil(t, review)
	assert.Equal(t, int64(42), review.JobID)
	callsMu.Lock()
	defer callsMu.Unlock()
	assert.Equal(t, []string{"scoped", "fallback"}, calls)
}

func TestHTTPClientGetReviewBySHADoesNotUsePendingMovedRepoJob(t *testing.T) {
	repoPath := t.TempDir()
	const sha = "abc123"
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			assert.False(t, r.URL.Query().Has("job_id"), "pending fallback must not fetch a review")
			w.WriteHeader(http.StatusNotFound)
		case "/api/jobs":
			assert.Equal(t, "true", r.URL.Query().Get("omit_prompt"))
			if r.URL.Query().Has("repo") {
				writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{}})
				return
			}
			writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{{
				ID: 42, GitRef: sha, RepoPath: repoPath, JobType: storage.JobTypeReview, Status: storage.JobStatusRunning,
			}}})
		default:
			assert.Fail(t, "unexpected request", r.URL.Path)
		}
	})

	review, err := client.GetReviewBySHA(t.Context(), repoPath, sha)
	require.NoError(t, err)
	assert.Nil(t, review)
}

func TestHTTPClientGetReviewBySHADoesNotFallbackForRemote(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/api/review", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	client := &HTTPClient{baseURL: server.URL, httpClient: server.Client(), remote: true}

	review, err := client.GetReviewBySHA(t.Context(), "/private/repo", "abc123")
	require.NoError(t, err)
	assert.Nil(t, review)
	assert.Equal(t, int32(1), requests.Load())
}

func TestHTTPClientAddComment(t *testing.T) {
	assert := assert.New(t)

	var received struct {
		JobID     int    `json:"job_id"`
		Commenter string `json:"commenter"`
		Comment   string `json:"comment"`
	}

	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodPost, "/api/comment")
		decodeJSON(t, r, &received)
		w.WriteHeader(http.StatusCreated)
	})
	require.NoError(t, client.AddComment(t.Context(), 42, "test-agent", "Fixed the issue"), "AddComment failed")
	assert.Equal(42, received.JobID)
	assert.Equal("test-agent", received.Commenter)
	assert.Equal("Fixed the issue", received.Comment)
}

func TestHTTPClientGetAllCommentsForJobSkipsLegacyLookupForDirtyJob(t *testing.T) {
	assert := assert.New(t)
	var sawLegacy bool
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodGet, "/api/comments")
		switch r.URL.RawQuery {
		case "job_id=11":
			writeTestJSON(t, w, struct {
				Responses []storage.Response `json:"responses"`
			}{
				Responses: []storage.Response{{Responder: "alice", Response: "job comment"}},
			})
		case "commit_id=42":
			sawLegacy = true
			writeTestJSON(t, w, struct {
				Responses []storage.Response `json:"responses"`
			}{
				Responses: []storage.Response{{Responder: "bob", Response: "base commit comment"}},
			})
		default:
			http.Error(w, "unexpected query: "+r.URL.RawQuery, http.StatusBadRequest)
		}
	})

	got, err := client.GetAllCommentsForJob(t.Context(), 11, 42, "dirty")
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal("alice", got[0].Responder)
	assert.False(sawLegacy, "dirty jobs must not fetch legacy comments for the base commit")
}

func TestHTTPClientMarkReviewClosed(t *testing.T) {
	assert := assert.New(t)

	var received struct {
		JobID  int  `json:"job_id"`
		Closed bool `json:"closed"`
	}

	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodPost, "/api/review/close")
		decodeJSON(t, r, &received)
		w.WriteHeader(http.StatusOK)
	})
	require.NoError(t, client.MarkReviewClosed(t.Context(), 99), "MarkReviewClosed failed")
	assert.Equal(99, received.JobID)
	assert.True(received.Closed)
}

func TestHTTPClientWaitForReviewUsesJobID(t *testing.T) {
	assert := assert.New(t)

	var reviewCalls atomic.Int32

	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/jobs" && r.Method == http.MethodGet:
			writeTestJSON(t, w, map[string]any{
				"jobs": []storage.ReviewJob{{ID: 1, Status: storage.JobStatusDone, GitRef: "commit1"}},
			})
			return
		case r.URL.Path == "/api/review" && r.Method == http.MethodGet:
			assertQuery(t, r, "job_id", "1")
			assertQuery(t, r, "sha", "")
			if reviewCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeTestJSON(t, w, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Review complete"), ID: 1, JobID: 1, Output: "Review complete",
			})
			return
		default:
			assert.Empty(t, fmt.Sprintf("%s %s", r.Method, r.URL.Path), "unexpected request")
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client.SetPollInterval(1 * time.Millisecond)
	review, err := client.WaitForReview(t.Context(), 1)
	require.NoError(t, err, "WaitForReview failed")
	assert.Equal("Review complete", review.Output)
	assert.GreaterOrEqual(reviewCalls.Load(), int32(2), "expected review to be retried after 404")
}

func TestHTTPClientWaitForReviewStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var polls atomic.Int32
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodGet, "/api/jobs")
		polls.Add(1)
		// The caller gives up while the job is still running.
		cancel()
		writeTestJSON(t, w, map[string]any{
			"jobs": []storage.ReviewJob{{ID: 1, Status: storage.JobStatusRunning}},
		})
	})
	client.SetPollInterval(time.Hour)

	review, err := client.WaitForReview(ctx, 1)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, review)
	assert.Equal(t, int32(1), polls.Load())
}

// A skipped job has no review to wait for. WaitForReview ends with the skip
// reason instead of polling until the caller gives up.
func TestHTTPClientWaitForReviewReturnsSkip(t *testing.T) {
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodGet, "/api/jobs")
		writeTestJSON(t, w, map[string]any{
			"jobs": []storage.ReviewJob{{ID: 1, Status: storage.JobStatusSkipped, SkipReason: "nothing to review in abc1234: the diff is empty"}},
		})
	})
	client.SetPollInterval(time.Hour)

	review, err := client.WaitForReview(t.Context(), 1)

	var skipped *ReviewSkippedError
	require.ErrorAs(t, err, &skipped)
	assert.Equal(t, "nothing to review in abc1234: the diff is empty", skipped.Reason)
	assert.Nil(t, review)
}

func TestFindJobForCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	mainRepo, runGit := createTestGitRepo(t)
	worktreeDir := filepath.Join(filepath.Dir(mainRepo), "worktree")
	runGit("worktree", "add", worktreeDir, "HEAD")

	sha := "abc123"

	tests := []struct {
		name           string
		queryRepo      string
		setupMock      func(t *testing.T) func(t *testing.T, w http.ResponseWriter, r *http.Request)
		expectedJobID  int64
		expectNotFound bool
	}{
		{
			name:      "worktree path normalized to main repo",
			queryRepo: worktreeDir,
			setupMock: func(t *testing.T) func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				return func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					assertRequest(t, r, http.MethodGet, "/api/jobs")

					repo := r.URL.Query().Get("repo")
					assert.NotEmpty(t, repo, "expected server to receive a repo path")
					assert.NotEqual(t, worktreeDir, repo, "expected server to NOT receive worktree path")

					normalizedReceived := repo
					if resolved, err := filepath.EvalSymlinks(repo); err == nil {
						normalizedReceived = resolved
					}

					if normalizedReceived == mainRepo {
						writeTestJSON(t, w, map[string]any{
							"jobs": []storage.ReviewJob{
								{ID: 1, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
							},
						})
						return
					}
					writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{}})
				}
			},
			expectedJobID: 1,
		},
		{
			name:      "main repo path works directly",
			queryRepo: mainRepo,
			setupMock: func(t *testing.T) func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				return func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					assertRequest(t, r, http.MethodGet, "/api/jobs")

					repo := r.URL.Query().Get("repo")
					normalizedReceived := repo
					if resolved, err := filepath.EvalSymlinks(repo); err == nil {
						normalizedReceived = resolved
					}

					if normalizedReceived == mainRepo {
						writeTestJSON(t, w, map[string]any{
							"jobs": []storage.ReviewJob{
								{ID: 1, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
							},
						})
						return
					}
					writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{}})
				}
			},
			expectedJobID: 1,
		},
		{
			name:      "fallback when primary query returns no results",
			queryRepo: mainRepo,
			setupMock: func(t *testing.T) func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				var calls int
				t.Cleanup(func() {
					assert.Equal(t, 2, calls, "expected 2 calls")
				})
				return func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					assertRequest(t, r, http.MethodGet, "/api/jobs")
					calls++

					repo := r.URL.Query().Get("repo")
					if calls == 1 {
						assert.NotEmpty(t, repo, "expected first call to have non-empty repo")

						writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{}})
						return
					}

					if calls == 2 {
						assert.Empty(t, repo, "expected second call to have empty repo")

						writeTestJSON(t, w, map[string]any{
							"jobs": []storage.ReviewJob{
								{ID: 1, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
							},
						})
						return
					}
					assert.Equal(t, 0, calls, "unexpected call")
				}
			},
			expectedJobID: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			handler := tc.setupMock(t)
			client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("true", r.URL.Query().Get("omit_stats"))
				assert.Equal("true", r.URL.Query().Get("omit_prompt"))
				handler(t, w, r)
			})
			job, err := client.FindJobForCommit(t.Context(), tc.queryRepo, sha)
			require.NoError(err, "FindJobForCommit failed")

			if tc.expectNotFound {
				assert.Nil(job)
			} else {
				require.NotNil(job, "expected to find job")
				assert.Equal(tc.expectedJobID, job.ID)
			}
		})
	}
}

func TestFindPendingJobForRef(t *testing.T) {
	tests := []struct {
		name                 string
		mockResponses        map[string][]storage.ReviewJob
		expectJobID          int64
		expectStatus         storage.JobStatus
		expectNotFound       bool
		expectedRequestOrder []string
	}{
		{
			name: "returns running job",
			mockResponses: map[string][]storage.ReviewJob{
				"running": {{ID: 1, GitRef: "abc123..def456", Status: storage.JobStatusRunning}},
			},
			expectJobID:          1,
			expectStatus:         storage.JobStatusRunning,
			expectedRequestOrder: []string{"queued", "running"},
		},
		{
			name:                 "returns nil when no pending jobs",
			mockResponses:        map[string][]storage.ReviewJob{},
			expectNotFound:       true,
			expectedRequestOrder: []string{"queued", "running"},
		},
		{
			name: "returns queued job before checking running",
			mockResponses: map[string][]storage.ReviewJob{
				"queued": {{ID: 1, GitRef: "abc123..def456", Status: storage.JobStatusQueued}},
			},
			expectJobID:          1,
			expectStatus:         storage.JobStatusQueued,
			expectedRequestOrder: []string{"queued"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			var requestedStatuses []string
			var mu sync.Mutex

			client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequest(t, r, http.MethodGet, "/api/jobs")

				assertQuery(t, r, "git_ref", "abc123..def456")
				assertQuery(t, r, "omit_stats", "true")

				expectedRepo, err := filepath.Abs("/test/repo")
				assert.NoError(err, "filepath.Abs failed: %v", err)

				assertQuery(t, r, "repo", expectedRepo)

				status := r.URL.Query().Get("status")
				mu.Lock()
				requestedStatuses = append(requestedStatuses, status)
				mu.Unlock()

				jobs, ok := tc.mockResponses[status]
				if !ok {
					jobs = []storage.ReviewJob{}
				}
				writeTestJSON(t, w, map[string]any{"jobs": jobs})
			})

			job, err := client.FindPendingJobForRef(t.Context(), "/test/repo", "abc123..def456")
			require.NoError(err, "FindPendingJobForRef failed")

			if tc.expectNotFound {
				assert.Nil(job)
			} else {
				require.NotNil(job, "expected to find job")
				assert.Equal(tc.expectJobID, job.ID)
				assert.Equal(tc.expectStatus, job.Status)

			}

			if assert.Len(requestedStatuses, len(tc.expectedRequestOrder), "request count") {
				for i, want := range tc.expectedRequestOrder {
					assert.Equal(want, requestedStatuses[i], "request %d status", i)
				}
			}
		})
	}
}
