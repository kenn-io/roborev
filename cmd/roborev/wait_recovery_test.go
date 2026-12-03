package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
)

// The daemon restarts mid-wait (an update, a crash, a service restart). Its
// startup requeues the running job, so the review still finishes.
func TestWaitForJobSurvivesOneFailedPoll(t *testing.T) {
	setupFastPolling(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			switch polls.Add(1) {
			case 1:
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusRunning}}})
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable) // daemon restarting
			default:
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
			}
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	patchServerAddr(t, server.URL)

	cmd := &cobra.Command{}
	err := waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, true, false)
	require.NoError(t, err, "one failed poll should not end the wait")
	assert.GreaterOrEqual(t, int(polls.Load()), 3)
}

func TestWaitForJobCancellationDuringHealthyPoll(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusRunning}}})
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	err := waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, true, false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWaitForJobRecoversReviewFetch(t *testing.T) {
	var reviews atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
		case "/api/review":
			if reviews.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
		}
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, true, false))
	assert.EqualValues(t, 2, reviews.Load())
}

func TestWaitForJobReviewFetchOutage(t *testing.T) {
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/jobs" {
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	err := waitForJob(&cobra.Command{}, mustParseEndpoint(t, server.URL), 7, true, false)
	require.ErrorContains(t, err, "fetch the review for job 7")
	assert.NotContains(t, err.Error(), "may still be running")
}

func TestReviewWaitRecoversFailedPoll(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		verdict int
	}{
		{"pass", "No issues found.", 1},
		{"fail", "Found a missing check.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFastPolling(t)
			repo, mux := setupTestEnvironment(t)
			repo.CommitFile("file.txt", "content", "initial commit")
			mockEnqueueQueued(mux, "abc123")
			var polls atomic.Int32
			mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				if polls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				handleJobsDone(w, r, storage.JobStatusDone)
			})
			mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, storage.Review{ID: 1, JobID: 1, Agent: "test", Output: tc.output, VerdictBool: new(tc.verdict)})
			})
			stdout, _, err := executeReviewCmd("--repo", repo.Dir, "--wait")
			if tc.verdict == 1 {
				require.NoError(t, err)
			} else {
				requireExitCode(t, err, 1)
			}
			assert.Contains(t, stdout, tc.output)
			assert.EqualValues(t, 2, polls.Load())
		})
	}
}

func TestGoalReviewWaitRecoversFailedPoll(t *testing.T) {
	setupFastPolling(t)
	repo, mux := setupTestEnvironment(t)
	mockEnqueueQueued(mux, "abc123")
	var polls atomic.Int32
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handleJobsDone(w, r, storage.JobStatusDone)
	})
	mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, storage.Review{ID: 1, JobID: 1, Agent: "test", VerdictBool: new(0)})
	})
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	err := runGoalReview(cmd, repo.Dir, goalreview.AgentOptions{Agent: "test"}, false, true, true, false, nil, nil)
	requireExitCode(t, err, 1)
	assert.EqualValues(t, 2, polls.Load())
}

func TestWaitForJobInterruptedResponseBody(t *testing.T) {
	for _, path := range []string{"/api/jobs", "/api/review"} {
		t.Run(path, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path && calls.Add(1) == 1 {
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"partial":`))
					return
				}
				if r.URL.Path == "/api/jobs" {
					writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
				} else {
					writeJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
				}
			}))
			defer server.Close()
			err := waitForJob(&cobra.Command{}, mustParseEndpoint(t, server.URL), 7, true, false)
			require.NoError(t, err)
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestWaitForJobMalformedResponseIsTerminal(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("{"))
	}))
	defer server.Close()
	err := waitForJob(&cobra.Command{}, mustParseEndpoint(t, server.URL), 7, true, false)
	require.ErrorContains(t, err, "parse job")
	assert.EqualValues(t, 1, calls.Load())
}

func TestWaitForJobStalledBody(t *testing.T) {
	for _, path := range []string{"/api/jobs", "/api/review"} {
		t.Run(path, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path && calls.Add(1) == 1 {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/api/jobs" {
					writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
				} else {
					writeJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
				}
			}))
			defer server.Close()
			require.NoError(t, waitForJob(&cobra.Command{}, mustParseEndpoint(t, server.URL), 7, true, false))
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestWaitUsesSelectedServerAfterFailedPoll(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			writeJSON(w, map[string]any{"ok": true, "service": "roborev", "version": "test"})
			return
		}
		if r.URL.Path == "/api/jobs" {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
		} else {
			writeJSON(w, storage.Review{JobID: 7, Output: "No issues found.", VerdictBool: new(1)})
		}
	}))
	defer server.Close()
	run := runCLI(t, "--server", server.URL, "job", "wait", "--job", "7")
	require.NoError(t, run.err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestWaitSelectedServerOutage(t *testing.T) {
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			writeJSON(w, map[string]any{"ok": true, "service": "roborev", "version": "test"})
			return
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	run := runCLI(t, "--server", server.URL, "job", "wait", "--job", "7")
	require.ErrorContains(t, run.err, "job 7 may still be running")
	assert.ErrorContains(t, run.err, "503")
	assert.NotContains(t, run.err.Error(), "roborev job wait")
}

func TestWaitForJobCancelStalledBody(t *testing.T) {
	for _, path := range []string{"/api/jobs", "/api/review"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					calls.Add(1)
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					cancel()
					<-r.Context().Done()
					return
				}
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}}})
			}))
			defer server.Close()
			cmd := &cobra.Command{}
			cmd.SetContext(ctx)
			require.ErrorIs(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, true, false), context.Canceled)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}
