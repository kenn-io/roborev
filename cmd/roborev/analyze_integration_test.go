//go:build integration

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
)

func TestWaitForAnalysisJob(t *testing.T) {
	setupFastPolling(t)
	const testJobID = 42
	tests := []struct {
		name       string
		setupOpts  MockServerOpts
		wantErr    bool
		wantErrMsg string
		wantReview string
	}{
		{
			name: "immediate success",
			setupOpts: MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusDone},
				ReviewOutput:      "Analysis complete: found 3 issues",
			},
			wantReview: "Analysis complete: found 3 issues",
		},
		{
			name: "queued then done",
			setupOpts: MockServerOpts{
				JobIDStart: testJobID + 1,
				JobStatusSequence: []storage.JobStatus{
					storage.JobStatusQueued,
					storage.JobStatusRunning,
					storage.JobStatusDone,
				},
				ReviewOutput: "All good",
			},
			wantReview: "All good",
		},
		{
			name: "job failed",
			setupOpts: MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusFailed},
				JobError:          "agent crashed",
			},
			wantErr:    true,
			wantErrMsg: "agent crashed",
		},
		{
			name: "job canceled",
			setupOpts: MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusCanceled},
			},
			wantErr:    true,
			wantErrMsg: "canceled",
		},
		{
			name: "job not found",
			setupOpts: MockServerOpts{
				JobIDStart:  testJobID + 1,
				JobNotFound: true,
			},
			wantErr:    true,
			wantErrMsg: "not found",
		},
		{
			name: "empty responses",
			setupOpts: MockServerOpts{
				JobIDStart: testJobID + 1,
				OnJobs: func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "no mock responses configured", http.StatusInternalServerError)
				},
			},
			wantErr:    true,
			wantErrMsg: "no mock responses configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := newMockServer(t, tt.setupOpts)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			review, err := waitForAnalysisJob(ctx, mustParseEndpoint(t, ts.URL), testJobID)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrMsg)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, review, "expected review, got nil")
			assert.Equal(t, tt.wantReview, review.Output)
		})
	}
}

func TestRunAnalyzeAndFix_Integration(t *testing.T) {
	setupFastPolling(t)
	for _, outcome := range []string{"no change", "quiet no change", "unborn no change", "transient HEAD failure", "first commit", "retry", "snapshot error", "restored", "commit", "quiet commit"} {
		t.Run(outcome, func(t *testing.T) {
			unborn := outcome == "unborn no change" || outcome == "first commit"
			committed := outcome == "first commit" || outcome == "commit" || outcome == "quiet commit"
			noChange := outcome == "unborn no change" || outcome == "no change" || outcome == "quiet no change" || outcome == "transient HEAD failure"
			quiet := outcome == "quiet commit" || outcome == "quiet no change"
			resetCLIUse(t)
			cliOutputIsTerminal = func(w io.Writer) bool {
				return w == os.Stderr
			}
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := newTestGitRepo(t)
			var before string
			if !unborn {
				before = repo.CommitFile("main.go", "package main\n", "initial")
			}
			if outcome == "restored" {
				repo.WriteFile("main.go", "edited")
			}
			if noChange || outcome == "retry" {
				repo.WriteFile("private-notes.py", "notes")
			}
			if outcome == "transient HEAD failure" {
				if runtime.GOOS == "windows" {
					t.Skip("requires a POSIX shell wrapper")
				}
				realGit, err := exec.LookPath("git")
				require.NoError(t, err)
				bin := t.TempDir()
				require.NoError(t, os.Symlink(realGit, filepath.Join(bin, "git.real")))
				t.Setenv("HEAD_FAILED", filepath.Join(bin, "git.failed"))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
if [ "$*" = "rev-parse HEAD" ] && [ ! -f "$0.failed" ]; then
  : > "$0.failed"
  exit 128
fi
exec "$0.real" "$@"
`), 0o755))
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			calls := 0
			ts, state := newMockServer(t, MockServerOpts{
				JobIDStart:     99,
				ReviewOutput:   "## CODE SMELLS\n- Found duplicated code in main.go",
				DoneAfterPolls: 2,
			})
			bodies := make(chan string, 1)
			handler := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == daemon.TelemetryEventsPath {
					body, _ := io.ReadAll(r.Body)
					bodies <- string(body)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				handler.ServeHTTP(w, r)
			})
			patchServerAddr(t, ts.URL)
			ep := mustParseEndpoint(t, ts.URL)
			cliUseEndpoint.Store(&ep)
			name := "analyze-fix-commit-test"
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				calls++
				if outcome == "transient HEAD failure" {
					assert.FileExists(t, os.Getenv("HEAD_FAILED"))
				}
				if outcome == "retry" {
					if calls == 1 {
						repo.WriteFile("main.go", "package main\n// fixed\n")
					} else {
						assert.Contains(t, prompt, `- "main.go"`)
						assert.NotContains(t, prompt, "private-notes.py")
					}
				}
				if outcome == "restored" {
					repo.Run("restore", "main.go")
				}
				if outcome == "snapshot error" {
					repo.WriteFile(".git/index", "invalid")
				}
				if committed {
					repo.CommitFile("main.go", "package main\n// fixed\n", "Fix duplicate code")
				}
				return "Done", nil
			}})
			cmd := &cobra.Command{}
			opts := analyzeOptions{agentName: name, fix: true, fixAgent: name, reasoning: "fast", quiet: quiet}
			var err error
			output, confirmation := captureStdoutStderr(t, func() {
				err = runAnalyzeAndFix(cmd, mustParseEndpoint(t, ts.URL), repo.Dir, 99, analyze.GetType("refactor"), opts)
			})
			require.NoError(t, err)
			if outcome == "retry" {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if outcome == "restored" {
				assert.Contains(t, confirmation, "working tree is clean")
				assert.NotContains(t, confirmation, "not committed")
				assert.NotContains(t, confirmation, "No changes")
			}
			if outcome == "snapshot error" {
				assert.Contains(t, confirmation, "snapshot after fix:")
			}
			if !committed {
				assert.Equal(t, before, repo.Run("log", "-1", "--format=%H", "--all"))
			} else {
				assert.NotEqual(t, before, repo.HeadSHA())
			}
			assert.GreaterOrEqual(t, atomic.LoadInt32(&state.JobsCount), int32(2))
			assert.NotZero(t, atomic.LoadInt32(&state.ReviewCount))
			if noChange || outcome == "snapshot error" {
				assert.Zero(t, atomic.LoadInt32(&state.CloseCount))
			} else {
				assert.Equal(t, int32(1), atomic.LoadInt32(&state.CloseCount))
			}
			if quiet {
				assert.Empty(t, output)
				assert.Empty(t, confirmation)
			} else {
				assert.Contains(t, confirmation, "CODE SMELLS")
				if noChange {
					assert.NotContains(t, confirmation, "Changes committed successfully.")
					assert.Contains(t, confirmation, "No changes were made by the fix agent.\nAnalysis job 99 left open")
				} else if outcome == "snapshot error" {
					assert.Contains(t, confirmation, "Analysis job 99 left open")
					assert.NotContains(t, confirmation, "No changes")
				} else {
					assert.Contains(t, confirmation, "Analysis job 99 closed")
				}
			}
			if committed && !quiet {
				// The action report crosses the mock daemon socket.
				require.Eventually(t, func() bool { return len(bodies) == 1 }, 5*time.Second, 10*time.Millisecond)
				require.Len(t, bodies, 1)
				assert.JSONEq(t, `{"event":"finding_fixed","properties":{"surface":"cli"}}`, <-bodies)
			} else {
				drainCLIReports()
				assert.Empty(t, bodies)
			}
		})
	}
}
