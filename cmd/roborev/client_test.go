package main

// Tests for daemon client functions (getCommentsForJob, waitForReview, findJobForCommit)

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// writeJSON encodes data as JSON to the response writer.
func writeJSON(w http.ResponseWriter, data any) {
	json.NewEncoder(w).Encode(data)
}

// writeJobs writes the daemon's job list response.
func writeJobs(w http.ResponseWriter, jobs []storage.ReviewJob) {
	writeJSON(w, map[string]any{"jobs": append([]storage.ReviewJob{}, jobs...), "has_more": false})
}

// newMockHandler creates a handler that asserts method and path, then writes a response.
// response can be a byte slice (for raw output) or any other type (encoded as JSON).
func newMockHandler(t *testing.T, method, path string, response any, status int) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, r.Method, method)
		assert.Equal(t, r.URL.Path, path)
		if status != 0 {
			w.WriteHeader(status)
		}
		if response != nil {
			if b, ok := response.([]byte); ok {
				_, _ = w.Write(b)
			} else {
				writeJSON(w, response)
			}
		}
	}
}

// MockStep defines a single expected request/response in a sequence.
type MockStep struct {
	Jobs          []storage.ReviewJob
	ExpectedQuery map[string]string
}

// mockSequenceHandler returns different responses for sequential calls to /api/jobs.
// This allows testing fallback logic where multiple calls are made.
func mockSequenceHandler(t *testing.T, steps ...MockStep) http.HandlerFunc {
	t.Helper()
	var (
		mu   sync.Mutex
		call int
	)

	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		assert.False(t, !t.Failed() && call != len(steps))
	})

	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		assert.False(t, r.URL.Path != "/api/jobs" || r.Method != "GET")

		assert.Less(t, call, len(steps))

		step := steps[call]
		call++

		query := r.URL.Query()
		for k, v := range step.ExpectedQuery {
			got := query.Get(k)
			assert.Equal(t, v, got)
		}

		writeJobs(w, step.Jobs)
	}
}

func TestGetCommentsForJob(t *testing.T) {
	t.Run("returns responses for job", func(t *testing.T) {
		mockResp := map[string]any{
			"responses": []storage.Response{
				{ID: 1, Responder: "user", Response: "Fixed it"},
				{ID: 2, Responder: "agent", Response: "Verified"},
			},
		}

		// Wrap newMockHandler to verify query params
		baseHandler := newMockHandler(t, "GET", "/api/comments", mockResp, http.StatusOK)
		handler := func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "42", r.URL.Query().Get("job_id"))
			baseHandler(w, r)
		}

		daemonFromHandler(t, http.HandlerFunc(handler))

		responses, err := getCommentsForJob(42)
		require.NoError(t, err)

		assert.Len(t, responses, 2)
	})

	t.Run("returns error on non-200", func(t *testing.T) {
		handler := newMockHandler(t, "GET", "/api/comments", nil, http.StatusInternalServerError)
		daemonFromHandler(t, handler)

		_, err := getCommentsForJob(42)
		require.Error(t, err)
	})
}

// normalizeTestPath resolves symlinks and returns the absolute path
func normalizeTestPath(t *testing.T, path string) string {
	t.Helper()
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return path
}

func TestFindJobForCommit(t *testing.T) {
	tests := []struct {
		name        string
		setupTest   func(t *testing.T) (string, []MockStep)                    // Returns the repo path and mock steps
		mockHandler func(t *testing.T, w http.ResponseWriter, r *http.Request) // Optional custom handler override
		commitSHA   string
		expectedID  int64
		expectFound bool
		expectError string
	}{
		{
			name:      "finds matching job",
			commitSHA: "def456",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				return repoDir, []MockStep{
					{
						Jobs:          []storage.ReviewJob{{ID: 2, GitRef: "def456", RepoPath: repoDir}},
						ExpectedQuery: map[string]string{"git_ref": "def456", "repo": repoDir, "limit": "0"},
					},
				}
			},
			expectedID:  2,
			expectFound: true,
		},
		{
			name:      "skips newer fix and task jobs that share the commit ref",
			commitSHA: "def456",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				return repoDir, []MockStep{
					{
						Jobs: []storage.ReviewJob{
							{ID: 4, GitRef: "def456", RepoPath: repoDir, JobType: storage.JobTypeTask, Source: storage.JobSourceRebuttal},
							{ID: 3, GitRef: "def456", RepoPath: repoDir, JobType: storage.JobTypeFix},
							{ID: 2, GitRef: "def456", RepoPath: repoDir, JobType: storage.JobTypeReview},
						},
						ExpectedQuery: map[string]string{"git_ref": "def456", "repo": repoDir, "limit": "0"},
					},
				}
			},
			expectedID:  2,
			expectFound: true,
		},
		{
			name:      "ignores a finished automatic design review in the fallback lookup",
			commitSHA: "def456",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				jobs := []storage.ReviewJob{{ID: 2, GitRef: "def456", RepoPath: repoDir, JobType: storage.JobTypeReview, Source: storage.JobSourceAutoDesign, Status: "done"}}
				return repoDir, []MockStep{
					{Jobs: []storage.ReviewJob{}, ExpectedQuery: map[string]string{"git_ref": "def456", "repo": repoDir, "limit": "0"}},
					{Jobs: jobs, ExpectedQuery: map[string]string{"git_ref": "def456", "limit": "100", "hide_classify_jobs": "true"}},
				}
			},
			expectFound: false,
		},
		{
			name:      "returns nil when not found",
			commitSHA: "notfound",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				return repoDir, []MockStep{
					{
						Jobs:          []storage.ReviewJob{},
						ExpectedQuery: map[string]string{"git_ref": "notfound", "repo": repoDir, "limit": "0"},
					},
					{
						Jobs:          []storage.ReviewJob{},
						ExpectedQuery: map[string]string{"git_ref": "notfound", "limit": "100", "hide_classify_jobs": "true"},
					},
				}
			},
			expectFound: false,
		},
		{
			name:      "fallback skips jobs from different repo",
			commitSHA: "abc123",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				return repoDir, []MockStep{
					{
						Jobs:          []storage.ReviewJob{},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "repo": repoDir, "limit": "0"},
					},
					{
						Jobs: []storage.ReviewJob{
							{ID: 1, GitRef: "abc123", RepoPath: "/other/repo"},
							{ID: 2, GitRef: "abc123", RepoPath: "/another/repo"},
						},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "limit": "100"},
					},
				}
			},
			expectFound: false,
		},
		{
			name:      "fallback matches job with same normalized path",
			commitSHA: "abc123",
			setupTest: func(t *testing.T) (string, []MockStep) {
				tmpDir := normalizeTestPath(t, t.TempDir())
				repoPath := filepath.Join(tmpDir, "repo")
				require.NoError(t, os.MkdirAll(repoPath, 0o755))
				return repoPath, []MockStep{
					{
						Jobs:          []storage.ReviewJob{},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "repo": repoPath, "limit": "0"},
					},
					{
						Jobs: []storage.ReviewJob{
							{ID: 1, GitRef: "abc123", RepoPath: repoPath},
						},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "limit": "100"},
					},
				}
			},
			expectedID:  1,
			expectFound: true,
		},
		{
			name:      "returns error on non-200 response",
			commitSHA: "abc123",
			setupTest: func(t *testing.T) (string, []MockStep) {
				return normalizeTestPath(t, "/test/repo"), nil
			},
			mockHandler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			expectError: "500",
		},
		{
			name:      "returns error on invalid JSON",
			commitSHA: "abc123",
			setupTest: func(t *testing.T) (string, []MockStep) {
				return normalizeTestPath(t, t.TempDir()), nil
			},
			mockHandler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("not json"))
			},
			expectError: "decode",
		},
		{
			name:      "fallback skips jobs with empty or relative paths",
			commitSHA: "abc123",
			setupTest: func(t *testing.T) (string, []MockStep) {
				repoDir := normalizeTestPath(t, t.TempDir())
				return repoDir, []MockStep{
					{
						Jobs:          []storage.ReviewJob{},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "repo": repoDir, "limit": "0"},
					},
					{
						Jobs: []storage.ReviewJob{
							{ID: 1, GitRef: "abc123", RepoPath: ""},
							{ID: 2, GitRef: "abc123", RepoPath: "relative/path"},
							{ID: 3, GitRef: "abc123", RepoPath: repoDir},
						},
						ExpectedQuery: map[string]string{"git_ref": "abc123", "limit": "100"},
					},
				}
			},
			expectedID:  3,
			expectFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir, steps := tt.setupTest(t)

			var handler http.HandlerFunc
			if tt.mockHandler != nil {
				handler = func(w http.ResponseWriter, r *http.Request) {
					tt.mockHandler(t, w, r)
				}
			} else {
				handler = mockSequenceHandler(t, steps...)
			}

			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "true", r.URL.Query().Get("omit_stats"))
				handler(w, r)
			}))

			job, err := findJobForCommit(t.Context(), repoDir, tt.commitSHA)

			if tt.expectError != "" {
				require.Error(t, err)

				require.Contains(t, err.Error(), tt.expectError, "expected error to contain %q, got: %v", tt.expectError, err)
				return
			}

			require.NoError(t, err)

			if tt.expectFound {
				require.NotNil(t, job, "expected to find job")
				assert.Equal(t, tt.expectedID, job.ID)
			} else {
				assert.Nil(t, job)
			}
		})
	}
}
