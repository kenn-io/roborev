package fix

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
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

func TestWaitForJobNoticesLongReviewWithinOneSecond(t *testing.T) {
	cases := []struct {
		name string
		wait func(ctx context.Context, ep daemonapi.DaemonEndpoint) error
	}{
		{
			name: "waitForJob",
			wait: func(_ context.Context, ep daemonapi.DaemonEndpoint) error {
				return session.WaitForJob(&cobra.Command{}, ep, 7, true, false)
			},
		},
		{
			name: "waitForPromptJob",
			wait: func(_ context.Context, ep daemonapi.DaemonEndpoint) error {
				return session.WaitForPromptJob(&cobra.Command{}, ep, 7, true, session.PromptPollInterval)
			},
		},
		{
			name: "waitForJobCompletion",
			wait: func(ctx context.Context, ep daemonapi.DaemonEndpoint) error {
				_, err := session.WaitForJobCompletion(ctx, ep.BaseURL(), 7, nil)
				return err
			},
		},
		{
			name: "waitForAnalysisJob",
			wait: func(ctx context.Context, ep daemonapi.DaemonEndpoint) error {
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
