//go:build integration

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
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
	for _, outcome := range []string{"no change", "quiet no change", "unborn no change", "restaged", "first commit", "retry", "snapshot error", "restored", "commit", "quiet commit"} {
		t.Run(outcome, func(t *testing.T) {
			unborn := outcome == "unborn no change" || outcome == "first commit"
			committed := outcome == "first commit" || outcome == "commit" || outcome == "quiet commit"
			noChange := outcome == "unborn no change" || outcome == "no change" || outcome == "quiet no change" || outcome == "restaged"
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
			if outcome == "restaged" {
				repo.WriteFile("main.go", "staged")
				repo.Run("add", "main.go")
				repo.Run("restore", "--source=HEAD", "main.go")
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
				if outcome == "restaged" {
					repo.Run("add", "main.go")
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
			if outcome == "retry" {
				require.ErrorContains(t, err, "no fix commit was created")
				require.Equal(t, 2, calls)
				assert.Zero(t, state.Closes())
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, calls)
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

func TestAnalyzeFixBranchSwitchDuringWait(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := setupBranchTestRepo(t)
	t.Chdir(repo.Dir)
	ts, state := newMockServer(t, MockServerOpts{
		ReviewOutput: "Remove duplicate code",
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			if !r.URL.Query().Has("id") {
				writeJobs(w, nil)
				return
			}
			repo.Run("checkout", "main")
			writeJobs(w, []storage.ReviewJob{{ID: 1, Branch: "feature", Status: storage.JobStatusDone}})
		},
	})
	daemonFromHandler(t, ts.Config.Handler)
	calls := 0
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "branch-fix", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		calls++
		repo.CommitFile("base.go", "package main\n// fixed\n", "Apply fix")
		return "Done", nil
	}})
	cmd := analyzeCmd()
	cmd.SetArgs([]string{"refactor", "--fix", "--branch=feature", "--base", "main", "--agent", "test", "--fix-agent", "branch-fix"})
	err := cmd.ExecuteContext(t.Context())
	require.Equal(t, "main", repo.Run("branch", "--show-current"))
	assert.Error(t, err)
	assert.Zero(t, calls, "fix agent ran on main")
	assert.Zero(t, state.Closes(), "analysis job was closed")
}

func TestAnalyzeFixBranchSwitchDuringEnqueue(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := setupBranchTestRepo(t)
	repo.CommitFile("other.go", "package main\n", "add another go file")
	t.Chdir(repo.Dir)
	var jobs []storage.ReviewJob
	ts, state := newMockServer(t, MockServerOpts{
		ReviewOutput: "Remove duplicate code",
		OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			var req daemon.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			job := storage.ReviewJob{ID: int64(len(jobs) + 1), Agent: "test", Branch: req.Branch, Status: storage.JobStatusDone}
			jobs = append(jobs, job)
			repo.Run("checkout", "main")
			w.WriteHeader(http.StatusCreated)
			assert.NoError(t, json.NewEncoder(w).Encode(job))
		},
		OnJobs: func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.Atoi(r.URL.Query().Get("id"))
			if err != nil {
				writeJobs(w, nil)
				return
			}
			writeJobs(w, jobs[id-1:id])
		},
	})
	daemonFromHandler(t, ts.Config.Handler)
	calls := 0
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "branch-fix", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		calls++
		repo.CommitFile("base.go", "package main\n// fixed\n", "Apply fix")
		return "Done", nil
	}})
	cmd := analyzeCmd()
	cmd.SetArgs([]string{"refactor", "--fix", "--per-file", "--branch", "--base", "main", "--agent", "test", "--fix-agent", "branch-fix"})
	err := cmd.ExecuteContext(t.Context())
	require.GreaterOrEqual(t, len(jobs), 2)
	assert.Equal(t, "feature", jobs[1].Branch)
	assert.Error(t, err)
	assert.Zero(t, calls, "fix agent ran on main")
	assert.Zero(t, state.Closes(), "analysis job was closed")
}

func TestAnalyzeFixUncommitted(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	t.Chdir(repo.Dir)
	ts, state := newMockServer(t, MockServerOpts{ReviewOutput: "Remove duplicate code", DoneAfterPolls: 1})
	daemonFromHandler(t, ts.Config.Handler)
	calls := 0
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "edit-only", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		calls++
		repo.WriteFiles(map[string]string{"main.go": "package main\n// fixed\n"})
		return "Done", nil
	}})
	cmd := analyzeCmd()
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
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			ts, state := newMockServer(t, MockServerOpts{
				ReviewOutput: "Remove duplicate code",
				OnJobs: func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("id") {
						writeJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone}})
					} else {
						writeJobs(w, nil)
					}
				},
				OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
					if status == http.StatusOK {
						w.WriteHeader(http.StatusOK)
						return
					}
					http.Error(w, "review rejected", status)
				},
			})
			var comment atomic.Pointer[daemon.AddCommentRequest]
			handler := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/comment" {
					var req daemon.AddCommentRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					comment.Store(&req)
				}
				handler.ServeHTTP(w, r)
			})
			patchServerAddr(t, ts.URL)
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "commit-fix", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				repo.CommitFile("main.go", "package main\n// fixed\n", "Apply fix")
				return "Done", nil
			}})
			cmd, output := newTestCmd(t)
			cmd.SetErr(output)
			opts := analyzeOptions{fixAgent: "commit-fix", quiet: true, reasoning: "fast"}
			require.NoError(t, runAnalyzeAndFix(cmd, mustParseEndpoint(t, ts.URL), repo.Dir, 99, analyze.GetType("refactor"), opts))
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
