package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
)

func TestWaitForJobNoticesLongReviewWithinOneSecond(t *testing.T) {
	cases := []struct {
		name string
		wait func(ctx context.Context, ep daemon.DaemonEndpoint) error
	}{
		{
			name: "waitForJob",
			wait: func(_ context.Context, ep daemon.DaemonEndpoint) error {
				return session.WaitForJob(&cobra.Command{}, ep, 7, true, false)
			},
		},
		{
			name: "waitForPromptJob",
			wait: func(_ context.Context, ep daemon.DaemonEndpoint) error {
				return session.WaitForPromptJob(&cobra.Command{}, ep, 7, true, session.PromptPollInterval)
			},
		},
		{
			name: "waitForJobCompletion",
			wait: func(ctx context.Context, ep daemon.DaemonEndpoint) error {
				_, err := session.WaitForJobCompletion(ctx, ep.BaseURL(), 7, nil)
				return err
			},
		},
		{
			name: "waitForAnalysisJob",
			wait: func(ctx context.Context, ep daemon.DaemonEndpoint) error {
				_, err := waitForAnalysisJob(ctx, ep, 7, nil)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var finished atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Close idle connections so the fake clock can advance between polls.
				w.Header().Set("Connection", "close")
				switch r.URL.Path {
				case "/api/jobs":
					status := storage.JobStatusRunning
					if finished.Load() {
						status = storage.JobStatusDone
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: status}})
				case "/api/review":
					clitest.WriteJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			clitest.PatchServerAddr(t, server.URL)
			ep := clitest.MustParseEndpoint(t, server.URL)
			synctest.Test(t, func(t *testing.T) {
				const duration = 10500 * time.Millisecond
				finish := time.Now().Add(duration)
				time.AfterFunc(duration, func() { finished.Store(true) })
				require.NoError(t, tc.wait(t.Context(), ep))
				assert.LessOrEqual(t, time.Since(finish), time.Second)
			})
		})
	}
}

// The daemon restarts mid-wait (an update, a crash, a service restart). Its
// startup requeues the running job, so the review still finishes.
func TestWaitForJobSurvivesOneFailedPoll(t *testing.T) {
	clitest.SetupFastPolling(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			switch polls.Add(1) {
			case 1:
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusRunning}})
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable) // daemon restarting
			default:
				clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}})
			}
		case "/api/review":
			clitest.WriteJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	err := session.WaitForJob(cmd, clitest.MustParseEndpoint(t, server.URL), 7, true, false)
	require.NoError(t, err, "one failed poll should not end the wait")
	assert.GreaterOrEqual(t, int(polls.Load()), 3)
}

func TestWaitForJobCancellationDuringHealthyPoll(t *testing.T) {
	oldStart, oldMax := lifecycle.PollStartInterval, lifecycle.PollMaxInterval
	lifecycle.PollStartInterval, lifecycle.PollMaxInterval = time.Hour, time.Hour
	t.Cleanup(func() { lifecycle.PollStartInterval, lifecycle.PollMaxInterval = oldStart, oldMax })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusRunning}})
		close(served)
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	ep := clitest.MustParseEndpoint(t, server.URL)
	done := make(chan error, 1)
	go func() { done <- session.WaitForJob(cmd, ep, 7, true, false) }()
	<-served
	// Let the response cross the real socket before canceling the poll wait.
	time.Sleep(50 * time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestWaitForJobRecoversReviewFetch(t *testing.T) {
	var reviews atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}})
		case "/api/review":
			if reviews.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
		}
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	require.NoError(t, session.WaitForJob(cmd, clitest.MustParseEndpoint(t, server.URL), 7, true, false))
	assert.EqualValues(t, 2, reviews.Load())
}

func TestWaitForJobReviewFetchOutage(t *testing.T) {
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/jobs" {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	err := session.WaitForJob(&cobra.Command{}, clitest.MustParseEndpoint(t, server.URL), 7, true, false)
	require.ErrorContains(t, err, "fetch the review for job 7")
	assert.NotContains(t, err.Error(), "may still be running")
}

func TestReviewWaitUsesWaitForJob(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	clitest.MockWaitableReview(t, mux, "No issues found.", 1)
	stdout, _, err := executeReviewCmd("--repo", repo.Dir, "--wait")
	require.NoError(t, err)
	assert.Contains(t, stdout, "No issues found.")
}

func TestGoalReviewWaitUsesWaitForJob(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	clitest.MockEnqueueQueued(mux, "abc123")
	var polls atomic.Int32
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		clitest.HandleJobsDone(w, r, storage.JobStatusDone)
	})
	mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
		clitest.RespondJSON(w, http.StatusOK, storage.Review{ID: 1, JobID: 1, Agent: "test", Output: "No issues found.", VerdictBool: new(1)})
	})
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.NoError(t, runGoalReview(cmd, repo.Dir, goalreview.AgentOptions{Agent: "test"}, false, true, true, false, nil, nil))
	assert.EqualValues(t, 1, polls.Load())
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
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}})
				} else {
					clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
				}
			}))
			defer server.Close()
			err := session.WaitForJob(&cobra.Command{}, clitest.MustParseEndpoint(t, server.URL), 7, true, false)
			require.NoError(t, err)
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestWaitUsesSelectedServer(t *testing.T) {
	clitest.ResetCLIUse(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			clitest.WriteJSON(w, map[string]any{"ok": true, "service": "roborev", "version": "test"})
			return
		}
		if r.URL.Path == "/api/jobs" {
			calls.Add(1)
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone}})
		} else {
			clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "No issues found.", VerdictBool: new(1)})
		}
	}))
	defer server.Close()
	run := runCLI(t, "--server", server.URL, "job", "wait", "--job", "7")
	require.NoError(t, run.err)
	assert.EqualValues(t, 1, calls.Load())
}

func TestWaitSelectedServerOutage(t *testing.T) {
	clitest.ResetCLIUse(t)
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			clitest.WriteJSON(w, map[string]any{"ok": true, "service": "roborev", "version": "test"})
			return
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	run := runCLI(t, "--server", server.URL, "job", "wait", "--job", "7")
	require.ErrorContains(t, run.err, "job 7 may still be running")
	require.ErrorContains(t, run.err, "503")
	assert.NotContains(t, run.err.Error(), "roborev job wait")
}

func TestWaitPausedQueue(t *testing.T) {
	for _, mode := range []string{"review", "compact", "analysis", "unpaused", "slow status"} {
		t.Run(mode, func(t *testing.T) {
			var checks atomic.Int32
			setupFastPolling(t)
			var polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/jobs":
					status := storage.JobStatusQueued
					if polls.Add(1) > 2 {
						status = storage.JobStatusDone
						if mode == "analysis" {
							status = storage.JobStatusFailed
						}
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: status}})
				case "/api/status":
					checks.Add(1)
					if mode == "slow status" {
						<-r.Context().Done()
						return
					}
					clitest.WriteJSON(w, storage.DaemonStatus{QueuePaused: mode != "unpaused"})
				case "/api/review":
					clitest.WriteJSON(w, storage.Review{JobID: 7, Agent: "test", Output: "No issues found."})
				}
			}))
			defer server.Close()
			cmd, out := clitest.NewTestCmd(t)
			clitest.PatchServerAddr(t, server.URL)
			ep := clitest.MustParseEndpoint(t, server.URL)
			switch mode {
			case "slow status":
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				_, err := session.WaitForJobCompletion(ctx, server.URL, 7, out)
				require.NoError(t, err)
			case "compact":
				_, err := session.WaitForJobCompletion(t.Context(), server.URL, 7, out)
				require.NoError(t, err)
			case "analysis":
				require.ErrorContains(t, runAnalyzeAndFix(cmd, ep, t.TempDir(), 7, nil, analyzeOptions{}), "job failed")
			default:
				require.NoError(t, session.WaitForJob(cmd, ep, 7, false, false))
			}
			assert.Equal(t, int32(1), checks.Load())
			if mode != "unpaused" && mode != "slow status" {
				assert.Equal(t, 1, strings.Count(out.String(), "daemon resume"))
				assert.Contains(t, out.String(), "roborev --server '"+ep.ConfigAddr()+"'")
			}
		})
	}
}

func TestCompactPauseAfterQueueing(t *testing.T) {
	var checks, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		switch r.URL.Path {
		case "/api/jobs":
			status := storage.JobStatusQueued
			if polls.Add(1) > 2 {
				status = storage.JobStatusDone
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: status}})
		case "/api/status":
			clitest.WriteJSON(w, storage.DaemonStatus{QueuePaused: checks.Add(1) > 1})
		case "/api/review":
			clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "No issues found."})
		}
	}))
	defer server.Close()
	clitest.PatchServerAddr(t, server.URL)
	synctest.Test(t, func(t *testing.T) {
		old := lifecycle.PollStartInterval
		lifecycle.PollStartInterval = 6 * time.Second
		defer func() { lifecycle.PollStartInterval = old }()
		var out strings.Builder
		_, err := session.WaitForJobCompletion(t.Context(), server.URL, 7, &out)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "daemon resume")
	})
}
