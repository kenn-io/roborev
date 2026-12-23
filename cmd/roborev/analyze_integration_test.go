//go:build integration

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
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
				ReviewBranch:   repo.Run("branch", "--show-current"),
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
			if outcome == "snapshot error" {
				require.ErrorContains(t, err, "check for uncommitted changes:")
				assert.Zero(t, state.Closes())
				return
			}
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
				assert.Contains(t, confirmation, "CODE SMELLS")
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
				drainCLIReports()
				assert.Empty(t, bodies)
			}
		})
	}
}

func TestAnalyzeFixCheckoutChange(t *testing.T) {
	for _, name := range []string{"single", "per-file", "quiet per-file", "review branch", "detached"} {
		run := runSingleAnalysis
		if strings.HasSuffix(name, "per-file") {
			run = runPerFileAnalysis
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := setupBranchTestRepo(t)
			reviewed := "feature"
			if name == "detached" {
				repo.Run("checkout", "--detach")
				reviewed = ""
			}
			ts, state := newMockServer(t, MockServerOpts{OnJobs: func(w http.ResponseWriter, r *http.Request) {
				repo.SetHeadBranch("main")
				branch := reviewed
				if name == "review branch" {
					branch = "main"
				}
				writeJobs(w, []storage.ReviewJob{{ID: 1, Branch: branch, Status: storage.JobStatusDone}})
			}})
			handler := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/review" {
					json.NewEncoder(w).Encode(storage.Review{JobID: 1, Job: &storage.ReviewJob{ID: 1, Branch: reviewed}, Output: "finished findings"})
					return
				}
				handler.ServeHTTP(w, r)
			})
			patchServerAddr(t, ts.URL)
			cmd, buf := newTestCmd(t)
			opts := analyzeOptions{quiet: name == "quiet per-file", branch: "HEAD", fix: true, fixAgent: "missing-fix-agent", reasoning: "fast"}
			err := run(t.Context(), cmd, mustParseEndpoint(t, ts.URL), repo.Dir, analyze.GetType("refactor"), map[string]string{"new.go": "package main"}, opts, 100000)
			if name == "detached" {
				require.ErrorContains(t, err, "analysis started with a detached HEAD")
			} else if !strings.HasSuffix(name, "per-file") {
				assert.Contains(t, buf.String(), "finished findings")
				assert.ErrorContains(t, err, "not on branch")
			} else {
				assert.ErrorContains(t, err, "job 1 (new.go):")
				assert.ErrorContains(t, err, "not on branch")
				if opts.quiet {
					assert.NotContains(t, buf.String(), "Warning:")
				} else {
					assert.Contains(t, buf.String(), "not on branch")
				}
			}
			assert.Zero(t, atomic.LoadInt32(&state.CloseCount))
		})
	}
}

type checkoutWriter func()

func (switchBranch checkoutWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Branch ") {
		switchBranch()
	}
	return len(p), nil
}

func TestAnalyzeFixQueuedBranch(t *testing.T) {
	for _, branch := range []string{"HEAD", "refs/heads/feature"} {
		t.Run(branch, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := setupBranchTestRepo(t)
			t.Chdir(repo.Dir)
			NewMockDaemon(t, MockRefineHooks{OnEnqueue: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
				var req daemon.EnqueueRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Equal(t, "feature", req.Branch)
				http.Error(w, "stop after enqueue", 400)
				return true
			}})
			cmd, _ := newTestCmd(t)
			cmd.SetContext(t.Context())
			cmd.SetOut(checkoutWriter(func() { repo.SetHeadBranch("main") }))
			err := runAnalysis(cmd, "refactor", nil, analyzeOptions{branch: branch, baseBranch: "main", fix: true, reasoning: "fast"})
			assert.ErrorContains(t, err, "stop after enqueue")
		})
	}
}

func TestAnalyzeFixUncommitted(t *testing.T) {
	for _, mode := range []string{"quiet per-file", "unborn HEAD", "status failure", "hidden untracked file"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			if mode == "unborn HEAD" {
				repo.RunGit("checkout", "--orphan", "empty")
			}
			t.Chdir(repo.Dir)
			ts, state := newMockServer(t, MockServerOpts{ReviewBranch: repo.Run("branch", "--show-current"), ReviewOutput: "Remove duplicate code", DoneAfterPolls: 1})
			daemonFromHandler(t, ts.Config.Handler)
			calls := 0
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "edit-only", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				calls++
				if mode == "hidden untracked file" {
					repo.RunGit("config", "status.showUntrackedFiles", "no")
					repo.WriteFiles(map[string]string{"new.go": "package main\n"})
					return "Done", nil
				}
				if mode == "status failure" && calls == 2 {
					require.NoError(t, os.WriteFile(".git/index", []byte("invalid"), 0600))
				}
				repo.WriteFiles(map[string]string{"main.go": "package main\n// fixed\n"})
				return "Done", nil
			}})
			cmd := analyzeCmd()
			args := []string{"refactor", "--fix", "--agent", "test", "--fix-agent", "edit-only", "main.go"}
			if mode == "quiet per-file" {
				args = append(args, "--quiet", "--per-file")
			}
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(t.Context())
			require.Error(t, err)
			if mode == "status failure" {
				assert.ErrorContains(t, err, "check for uncommitted changes")
			} else {
				assert.Regexp(t, `no fix commit was created; review the uncommitted changes \(analysis job \d+ stays open\)$`, err.Error())
			}
			assert.Equal(t, 2, calls)
			assert.Zero(t, state.Closes())
		})
	}
}

func TestAnalyzeFixOutlastsAnalysisTimeout(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	setupFastPolling(t)
	repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
	t.Chdir(repo.Dir)
	ts, state := newMockServer(t, MockServerOpts{ReviewBranch: repo.Run("branch", "--show-current"), ReviewOutput: "Remove duplicate code", DoneAfterPolls: 1})
	daemonFromHandler(t, ts.Config.Handler)
	original := analyzeJobTimeout
	analyzeJobTimeout = time.Second
	t.Cleanup(func() { analyzeJobTimeout = original })
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "slow-fix", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		repo.WriteFiles(map[string]string{"main.go": "package main\n// fixed\n"})
		repo.RunGit("commit", "-am", "Apply fix")
		// The mock daemon and Git subprocesses need real time.
		time.Sleep(analyzeJobTimeout)
		return "Done", nil
	}})
	cmd := analyzeCmd()
	cmd.SetArgs([]string{"refactor", "--fix", "--agent", "test", "--fix-agent", "slow-fix", "main.go"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	assert.EqualValues(t, 1, state.Closes())
}

func TestAnalyzeFixReviewEnqueue(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	for _, status := range []int{http.StatusBadRequest, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			ts, state := newMockServer(t, MockServerOpts{
				ReviewBranch: repo.Run("branch", "--show-current"),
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
