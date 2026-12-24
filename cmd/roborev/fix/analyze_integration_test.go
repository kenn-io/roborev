//go:build integration

package fix

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestWaitForAnalysisJob(t *testing.T) {
	setupFastPolling(t)
	const testJobID = 42
	tests := []struct {
		name       string
		setupOpts  clitest.MockServerOpts
		wantErr    bool
		wantErrMsg string
		wantReview string
	}{
		{
			name: "immediate success",
			setupOpts: clitest.MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusDone},
				ReviewOutput:      "Analysis complete: found 3 issues",
			},
			wantReview: "Analysis complete: found 3 issues",
		},
		{
			name: "queued then done",
			setupOpts: clitest.MockServerOpts{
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
			setupOpts: clitest.MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusFailed},
				JobError:          "agent crashed",
			},
			wantErr:    true,
			wantErrMsg: "agent crashed",
		},
		{
			name: "job canceled",
			setupOpts: clitest.MockServerOpts{
				JobIDStart:        testJobID + 1,
				JobStatusSequence: []storage.JobStatus{storage.JobStatusCanceled},
			},
			wantErr:    true,
			wantErrMsg: "canceled",
		},
		{
			name: "job not found",
			setupOpts: clitest.MockServerOpts{
				JobIDStart:  testJobID + 1,
				JobNotFound: true,
			},
			wantErr:    true,
			wantErrMsg: "not found",
		},
		{
			name: "empty responses",
			setupOpts: clitest.MockServerOpts{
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
			ts, _ := clitest.NewMockServer(t, tt.setupOpts)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			review, err := waitForAnalysisJob(ctx, clitest.MustParseEndpoint(t, ts.URL), testJobID, nil)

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
	for _, outcome := range []string{"other commit", "no change", "quiet no change", "unborn no change", "restaged", "first commit", "retry", "snapshot error", "comparison error", "restored", "commit", "quiet commit"} {
		t.Run(outcome, func(t *testing.T) {
			unborn := outcome == "unborn no change" || outcome == "first commit"
			committed := outcome == "first commit" || outcome == "commit" || outcome == "quiet commit"
			noChange := outcome == "unborn no change" || outcome == "no change" || outcome == "quiet no change" || outcome == "restaged"
			quiet := outcome == "quiet commit" || outcome == "quiet no change"
			clitest.ResetCLIUse(t)
			session.CLIOutputIsTerminal = func(w io.Writer) bool {
				return w == os.Stderr
			}
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := clitest.NewGitRepo(t)
			var before string
			if !unborn {
				before = repo.CommitFile("main.go", "package main\n", "initial")
			}
			const report = "No edits.\nNO_CHANGES_MADE"
			var comments []string
			if outcome == "restored" {
				repo.WriteFile("main.go", "edited")
			}
			if noChange || outcome == "retry" {
				repo.WriteFile("private-notes.py", "notes")
			}
			if outcome == "restaged" {
				repo.WriteFile("main.go", "staged")
				repo.Run("add", "main.go")
				repo.Run("restore", "--source=HEAD", "main.go")
			}
			if outcome == "comparison error" {
				repo.WriteFile("notes/draft", "draft")
			}
			calls := 0
			ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{
				JobIDStart:     99,
				ReviewOutput:   "## CODE SMELLS\n- Found duplicated code in main.go",
				DoneAfterPolls: 2,
			})
			bodies := make(chan string, 1)
			handler := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if outcome == "other commit" && r.URL.Path == "/api/jobs" && !r.URL.Query().Has("id") {
					clitest.WriteJobs(w, nil)
					return
				}
				if r.URL.Path == "/api/comment" {
					var req daemonapi.AddCommentRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					comments = append(comments, req.Comment)
					w.WriteHeader(http.StatusCreated)
					return
				}
				if r.URL.Path == daemonapi.TelemetryEventsPath {
					body, _ := io.ReadAll(r.Body)
					bodies <- string(body)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				handler.ServeHTTP(w, r)
			})
			clitest.PatchServerAddr(t, ts.URL)
			ep := clitest.MustParseEndpoint(t, ts.URL)
			session.CLIUseEndpoint.Store(&ep)
			name := "analyze-fix-commit-test"
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				calls++
				if outcome == "other commit" {
					assert.Contains(t, prompt, "NO_CHANGES_MADE")
					repo.Run("commit", "--allow-empty", "-m", "unrelated")
					return report, nil
				}
				if outcome == "restaged" {
					repo.Run("add", "main.go")
				}
				if outcome == "retry" {
					if calls == 1 {
						repo.WriteFile("main.go", "package main\n// fixed\n")
					} else {
						assert.Contains(t, prompt, `- "main.go"`)
						assert.NotContains(t, prompt, "private-notes.py")
						return report, nil
					}
				}
				if outcome == "restored" {
					repo.Run("restore", "main.go")
				}
				if outcome == "comparison error" {
					// Hide the path from git status, then replace the old file with a
					// repository whose corrupt index makes the content comparison fail.
					// A symlink loop can look like a missing file on Windows instead.
					repo.WriteFile(".git/info/exclude", "/notes\n")
					path := filepath.Join(repo.Dir, "notes", "draft")
					require.NoError(t, os.Remove(path))
					nested := testutil.InitTestGitRepo(t, path)
					nested.WriteFile(".git/index", "invalid")
					require.Empty(t, repo.Run("status", "--porcelain"))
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
			output, confirmation := clitest.CaptureStdoutStderr(t, func() {
				err = runAnalyzeAndFix(cmd, clitest.MustParseEndpoint(t, ts.URL), repo.Dir, 99, analyze.GetType("refactor"), opts)
			})
			if outcome == "retry" {
				require.ErrorContains(t, err, "no fix commit was created")
				require.Equal(t, 2, calls)
				assert.Equal(t, 1, strings.Count(confirmation, "Running fix agent"))
				assert.Zero(t, state.Closes())
				return
			}
			if outcome == "snapshot error" || outcome == "comparison error" {
				require.ErrorContains(t, err, "snapshot after fix:")
				assert.ErrorContains(t, err, "analysis job 99 stays open")
				assert.Zero(t, state.Closes())
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			if outcome == "other commit" {
				assert.Zero(t, state.Closes())
				assert.Zero(t, atomic.LoadInt32(&state.EnqueueCount))
				require.Len(t, comments, 1)
				comment := comments[0]
				assert.Contains(t, comment, report)
				assert.Contains(t, comment, "No changes applied")
				assert.Contains(t, comment, "HEAD moved to "+repo.HeadSHA()[:7])
				assert.Contains(t, confirmation, "wasn't counted as the fix.")
				return
			}
			if outcome == "restored" {
				assert.Contains(t, confirmation, "working tree is clean")
				assert.NotContains(t, confirmation, "not committed")
				assert.NotContains(t, confirmation, "No changes")
			}
			if !committed {
				assert.Equal(t, before, repo.Run("log", "-1", "--format=%H", "--all"))
			} else {
				assert.NotEqual(t, before, repo.HeadSHA())
			}
			assert.GreaterOrEqual(t, atomic.LoadInt32(&state.JobsCount), int32(2))
			assert.NotZero(t, atomic.LoadInt32(&state.ReviewCount))
			if noChange {
				assert.Zero(t, atomic.LoadInt32(&state.CloseCount))
			} else {
				assert.Equal(t, int32(1), atomic.LoadInt32(&state.CloseCount))
			}
			if quiet {
				assert.Empty(t, output)
				assert.Empty(t, confirmation)
			} else {
				assert.Contains(t, output, "CODE SMELLS")
				if noChange {
					assert.NotContains(t, confirmation, "Changes committed successfully.")
					assert.Contains(t, confirmation, "No changes were made by the fix agent.\nAnalysis job 99 left open")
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
				clitest.DrainCLIReports()
				assert.Empty(t, bodies)
			}
		})
	}
}

func TestAnalyzeFixUncommitted(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
	t.Chdir(repo.Dir)
	ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: "Remove duplicate code", DoneAfterPolls: 1})
	clitest.DaemonFromHandler(t, ts.Config.Handler)
	calls := 0
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "edit-only", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		calls++
		repo.WriteFiles(map[string]string{"main.go": "package main\n// fixed\n"})
		return "Done", nil
	}})
	cmd := AnalyzeCmd()
	cmd.SetArgs([]string{"refactor", "--fix", "--agent", "test", "--fix-agent", "edit-only", "--quiet", "--per-file", "main.go"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Regexp(t, `no fix commit was created; review the uncommitted changes \(analysis job \d+ stays open\)$`, err.Error())
	assert.Equal(t, 2, calls)
	assert.Zero(t, state.Closes())
}

func TestAnalyzeFixReviewEnqueue(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	for _, status := range []int{http.StatusBadRequest, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			var queued atomic.Pointer[daemonapi.EnqueueRequest]
			ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{
				ReviewOutput: "Remove duplicate code",
				OnJobs: func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("id") {
						clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone}})
					} else {
						clitest.WriteJobs(w, nil)
					}
				},
				OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
					var req daemonapi.EnqueueRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					queued.Store(&req)
					if status == http.StatusOK {
						w.WriteHeader(http.StatusOK)
						return
					}
					http.Error(w, "review rejected", status)
				},
			})
			var comment atomic.Pointer[daemonapi.AddCommentRequest]
			handler := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/comment" {
					var req daemonapi.AddCommentRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					comment.Store(&req)
				}
				handler.ServeHTTP(w, r)
			})
			clitest.PatchServerAddr(t, ts.URL)
			first := true
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "commit-fix", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				if first && status == http.StatusBadRequest {
					first = false
					repo.WriteFile("main.go", "package main\n// fixed\n")
					return "Edited", nil
				}
				repo.CommitFile("main.go", "package main\n// fixed\n", "Apply fix")
				return "Done", nil
			}})
			cmd, output := clitest.NewTestCmd(t)
			cmd.SetErr(output)
			opts := analyzeOptions{fixAgent: "commit-fix", quiet: true, reasoning: "fast"}
			require.NoError(t, runAnalyzeAndFix(cmd, clitest.MustParseEndpoint(t, ts.URL), repo.Dir, 99, analyze.GetType("refactor"), opts))
			require.NotNil(t, queued.Load())
			assert.Equal(t, repo.HeadSHA(), queued.Load().GitRef)
			if status == http.StatusOK {
				assert.EqualValues(t, 1, state.Closes())
				assert.Zero(t, state.Comments())
				assert.Empty(t, output.String())
				return
			}
			sha := repo.HeadSHA()[:7]
			assert.Zero(t, state.Closes())
			assert.Contains(t, output.String(), sha)
			assert.Contains(t, output.String(), "job 99 left open")
			require.EqualValues(t, 1, state.Comments())
			req := comment.Load()
			require.NotNil(t, req)
			assert.EqualValues(t, 99, req.JobID)
			assert.Contains(t, req.Comment, sha)
		})
	}
}
