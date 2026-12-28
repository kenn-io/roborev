package daemonapi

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

func TestHTTPClientWaitForReviewStopsOnTerminalFailure(t *testing.T) {
	for _, tc := range []struct {
		job     storage.ReviewJob
		wantErr string
	}{
		{storage.ReviewJob{ID: 1, Status: storage.JobStatusFailed, Error: "agent crashed"}, "job 1 failed: agent crashed"},
		{storage.ReviewJob{ID: 1, Status: storage.JobStatusCanceled}, "job 1 was canceled"},
	} {
		t.Run(string(tc.job.Status), func(t *testing.T) {
			var polls atomic.Int32
			client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequest(t, r, http.MethodGet, "/api/jobs")
				polls.Add(1)
				writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{tc.job}})
			})
			client.SetPollInterval(time.Hour)

			review, err := client.WaitForReview(t.Context(), 1)

			require.EqualError(t, err, tc.wantErr)
			assert.Nil(t, review)
			assert.Equal(t, int32(1), polls.Load())
		})
	}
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
								{ID: 1, JobType: storage.JobTypeReview, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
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
								{ID: 1, JobType: storage.JobTypeReview, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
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
			name:      "fallback when primary query returns only a fix",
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

						writeTestJSON(t, w, map[string]any{"jobs": []storage.ReviewJob{{ID: 3, JobType: storage.JobTypeFix}}})
						return
					}

					if calls == 2 {
						assert.Empty(t, repo, "expected second call to have empty repo")

						writeTestJSON(t, w, map[string]any{
							"jobs": []storage.ReviewJob{
								{ID: 4, JobType: storage.JobTypeReview, Source: storage.JobSourceAutoDesign, ReviewType: "design", GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
								{ID: 2, JobType: storage.JobTypeTask, RepoPath: mainRepo},
								{ID: 1, JobType: storage.JobTypeReview, GitRef: sha, RepoPath: mainRepo, Status: storage.JobStatusDone},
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
			name: "skips automatic design reviews before a requested design review",
			mockResponses: map[string][]storage.ReviewJob{
				"queued": {
					{ID: 3, Source: storage.JobSourceAutoDesign, GitRef: "abc123..def456", Status: storage.JobStatusQueued},
					{ID: 2, Source: storage.JobSourceAutoDesignDuplicate, GitRef: "abc123..def456", Status: storage.JobStatusQueued},
					{ID: 1, ReviewType: "design", GitRef: "abc123..def456", Status: storage.JobStatusQueued},
				},
			},
			expectJobID:          1,
			expectStatus:         storage.JobStatusQueued,
			expectedRequestOrder: []string{"queued"},
		},
		{
			name: "returns running job",
			mockResponses: map[string][]storage.ReviewJob{
				"queued":  {{ID: 2, JobType: storage.JobTypeGoalReview, Status: storage.JobStatusQueued}},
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

func TestHTTPClientInvalidUTF8(t *testing.T) {
	client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, http.MethodPost, "/api/comment")
		var got AddCommentRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "fixed caf�", got.Comment)
		assert.Equal(t, "Ren�", got.Commenter)
		w.WriteHeader(http.StatusCreated)
	})
	require.NoError(t, client.AddComment(t.Context(), 42, "Ren\xe9", "fixed caf\xe9"))
	for _, tc := range []struct{ path, ref string }{{"/bad\xff", "HEAD"}, {"/repo", "bad\xff"}} {
		_, err := client.EnqueueReview(t.Context(), tc.path, tc.ref, "")
		require.ErrorContains(t, err, "encode enqueue request")
	}
}

func TestHTTPClientBindCheckout(t *testing.T) {
	root, run := createTestGitRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "--detach", linked, "HEAD")
	var client HTTPClient
	client.BindCheckout(t.Context(), linked)
	run("worktree", "remove", linked)
	assert.Equal(t, root, client.reviewRoot(t.Context(), linked))
	assert.Equal(t, linked, new(HTTPClient).reviewRoot(t.Context(), linked))

	other, otherRun := createTestGitRepo(t)
	otherLinked := filepath.Join(t.TempDir(), "other")
	otherRun("worktree", "add", "--detach", otherLinked, "HEAD")
	assert.Equal(t, other, client.reviewRoot(t.Context(), otherLinked))
}

func TestGoalGateClientRetainsRejectionDetails(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"version":1,"status":"error","mode":"block","blocked":true,"findings":[],"error":"Synthetic gate rejection"}`))
			}))
			defer server.Close()
			client := &HTTPClient{baseURL: server.URL, httpClient: server.Client()}
			response, err := client.GoalReview(t.Context(), GoalGateRequest{RepoPath: "/workspace/project"})
			require.ErrorContains(t, err, "Synthetic gate rejection")
			require.NotNil(t, response)
			assert.Equal(t, "error", response.Status)
			assert.True(t, response.Blocked)
		})
	}
}
