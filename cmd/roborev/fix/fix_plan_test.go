package fix

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestFixPlanFlags(t *testing.T) {
	for _, args := range [][]string{{"--plan", "--list"}, {"--plan-only", "--list"}, {"--plan-only", "--resume"}} {
		cmd := FixCmd()
		cmd.SetArgs(args)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be used")
		assert.NotContains(t, err.Error(), "unknown flag")
	}
}

func TestFixPlanSingleJob(t *testing.T) {
	for _, only := range []bool{false, true} {
		t.Run(map[bool]string{false: "implement", true: "plan-only"}[only], func(t *testing.T) {
			home := t.TempDir()
			globalConfig := testutil.UseIsolatedGlobalGitConfig(t, home)
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			excludes := filepath.Join(home, "ignore")
			require.NoError(t, os.WriteFile(excludes, []byte("ignored.txt\n"), 0o600))
			repo.Run("config", "--file", globalConfig, "core.excludesFile", excludes)
			repo.WriteFile("ignored.txt", "")
			before := repo.Run("rev-parse", "HEAD")
			ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{
				ReviewOutput: "High: cancellation not checked",
				OnJobs: func(w http.ResponseWriter, r *http.Request) {
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}})
				},
			})
			clitest.PatchServerAddr(t, ts.URL)
			var prompts []string
			a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
				prompts = append(prompts, p)
				return "Check cancellation before claiming work", nil
			}}
			cmd, out := clitest.NewTestCmd(t)
			err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 7, fixOptions{plan: true, planOnly: only, quiet: only}, &fixSessionTracker{base: a, out: io.Discard})
			require.NoError(t, err)
			require.NotEmpty(t, prompts)
			assert.Contains(t, prompts[0], "Fix Plan Request")
			assert.Contains(t, prompts[0], "cancellation not checked")
			if only {
				assert.Len(t, prompts, 1)
				assert.Zero(t, state.Closes())
				assert.EqualValues(t, 1, state.Comments())
				assert.Contains(t, out.String(), "Check cancellation before claiming work")
			} else {
				require.Len(t, prompts, 2)
				assert.Contains(t, prompts[1], "## Plan\n\nCheck cancellation before claiming work")
				assert.Zero(t, state.Closes())
				assert.EqualValues(t, 2, state.Comments())
			}
			assert.Zero(t, state.Enqueues())
			assert.Equal(t, before, repo.Run("rev-parse", "HEAD"))
			assert.True(t, git.IsWorkingTreeClean(repo.Dir))
		})
	}
}

func TestFixPlanDiscoveryAbortsOnPlanningStateError(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("dirty\n"), 0o600))
	jobQueries := 0
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			jobQueries++
			jobID := int64(7)
			if r.URL.Query().Get("id") == "8" {
				jobID = 8
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: jobID, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithReview(7, "High: cancellation not checked").
		WithReview(8, "High: cancellation not checked").
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
		}).Build()
	agentCalls := 0
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		agentCalls++
		return "Add cancellation check", nil
	}}
	seen := make(map[int64]bool)
	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{base: a, out: io.Discard}
		return runFixWithSeen(cmd, []int64{7, 8}, fixOptions{plan: true, quiet: true}, seen, tracker)
	})

	require.Error(t, err)
	var stateErr *planningStateError
	require.ErrorAs(t, err, &stateErr)
	assert := assert.New(t)
	assert.Contains(err.Error(), "clean working tree")
	assert.NotContains(out, "Warning: error fixing job")
	assert.Equal(1, jobQueries)
	assert.Equal(0, agentCalls)
	assert.False(seen[7])
	assert.False(seen[8])
}

func TestFixPlanDiscoveryPropagatesPlanningAgentLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind agent.LimitKind
	}{
		{name: "quota", kind: agent.LimitKindQuota},
		{name: "session", kind: agent.LimitKindSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			var queriedIDs []string
			_ = clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					id := r.URL.Query().Get("id")
					queriedIDs = append(queriedIDs, id)
					jobID := int64(7)
					if id == "8" {
						jobID = 8
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: jobID, Status: storage.JobStatusDone, Agent: "test"}})
				}).
				WithReview(7, "High: cancellation not checked").
				WithReview(8, "High: cancellation not checked").
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
				}).Build()

			agentCalls := 0
			a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				agentCalls++
				return "", fmt.Errorf("quota exceeded")
			}}
			classifyCalls := 0
			var classifiedAgent, classifiedMessage string
			opts := fixOptions{
				plan:  true,
				quiet: true,
				classify: func(name, message string) agent.LimitClassification {
					classifyCalls++
					classifiedAgent, classifiedMessage = name, message
					return agent.LimitClassification{Kind: tc.kind, Agent: name, Message: message}
				},
			}
			seen := make(map[int64]bool)
			out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
				tracker := &fixSessionTracker{base: a, out: io.Discard}
				return runFixWithSeen(cmd, []int64{7, 8}, opts, seen, tracker)
			})

			require.Error(t, err)
			var limitErr *agentLimitError
			require.ErrorAs(t, err, &limitErr)
			assert := assert.New(t)
			assert.Equal(tc.kind, limitErr.Classification.Kind)
			assert.Equal(1, classifyCalls)
			assert.Equal("test", classifiedAgent)
			assert.Contains(classifiedMessage, "planning agent: quota exceeded")
			assert.Equal([]string{"7"}, queriedIDs)
			assert.Equal(1, agentCalls)
			assert.NotContains(out, "Warning: error fixing job")
			assert.False(seen[7])
			assert.False(seen[8])
		})
	}
}

func TestFixPlanOnlyDoesNotClosePassingReview(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	verdict := "P"
	ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: "No issues found.", OnJobs: func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Verdict: &verdict}})
	}})
	clitest.PatchServerAddr(t, ts.URL)
	cmd, _ := clitest.NewTestCmd(t)
	err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 7, fixOptions{planOnly: true}, &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard})
	require.NoError(t, err)
	assert.Zero(t, state.Closes())
	assert.Zero(t, state.Comments())
}

func TestFixPlanOnlyStdout(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "High: missing check"})
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}).Build()
	clitest.Chdir(t, repo.Dir)

	out := clitest.RunForStdout(t, FixCmd(), "--plan-only", "--quiet", "--agent", "test", "7")

	assert.Contains(t, out, "Plan for jobs 7:\n")
}

func TestFixPlanOnlyDiscoveryIsFinite(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	verdict := "F"
	queries := 0
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("id") == "" {
				queries++
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test", Branch: strings.TrimSpace(repo.Run("branch", "--show-current")), Verdict: &verdict}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{JobID: 7, Output: "High: cancellation not checked"})
		}).Build()
	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runFixOpen(cmd, "", false, false, false, fixOptions{planOnly: true, quiet: true}, &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard})
	})
	require.NoError(t, err)
	assert.Equal(t, 1, queries)
}

func TestFixPlanRejectsCallerChanges(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: "High: missing check", OnJobs: func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}})
	}})
	clitest.PatchServerAddr(t, ts.URL)
	calls := 0
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
		calls++
		require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("concurrent change\n"), 0o600))
		return "Add cancellation check", nil
	}}
	cmd, _ := clitest.NewTestCmd(t)
	err := fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 7, fixOptions{plan: true}, &fixSessionTracker{base: a, out: io.Discard})
	require.ErrorContains(t, err, "changed during planning")
	assert.Equal(t, 1, calls)
	assert.Zero(t, state.Closes())
	assert.Zero(t, state.Enqueues())
}

func TestFixBatchContinuesAfterPlanningFailure(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			assert.NoError(t, err)
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: id, Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{Output: "High: missing cancellation"})
		}).Build()
	var prompts []string
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		prompts = append(prompts, p)
		return "", fmt.Errorf("planning failed on call %d", len(prompts))
	}}
	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runFixBatch(cmd, []int64{7, 8}, "", false, false, false, 1, fixOptions{plan: true, quiet: true}, &fixSessionTracker{base: a, out: io.Discard})
	})
	require.ErrorContains(t, err, "planning failed on call 1")
	require.Len(t, prompts, 2)
	assert.Contains(t, prompts[1], "Job 8")
}

func TestFixPlanOnlyBatch(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	refs := map[int64]string{
		7: repo.CommitFile("old.go", "package source\n// historical cancellation path seven\n", "Add first path"),
		8: repo.CommitFile("old.go", "package source\n// historical cancellation path eight\n", "Change path"),
	}
	repo.CommitFile("old.go", "package source\n", "Remove old path")
	var calls []string
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		calls = append(calls, p)
		return "Fix both\ncan\u202ecellation paths", nil
	}}
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id := int64(7)
			if r.URL.Query().Get("id") == "8" {
				id = 8
			}
			clitest.WriteJobs(w, []storage.ReviewJob{{ID: id, GitRef: refs[id], Status: storage.JobStatusDone, Agent: "test"}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, storage.Review{Output: "High: cancellation missing " + r.URL.Query().Get("job_id")})
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{{Responder: "developer", Response: "Scope comment " + r.URL.Query().Get("job_id")}}})
		}).Build()
	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runFixBatch(cmd, []int64{7, 8}, "", false, false, false, 2, fixOptions{planOnly: true, quiet: true}, &fixSessionTracker{base: a, out: io.Discard})
	})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Contains(t, calls[0], "Job 7")
	assert.Contains(t, calls[0], "Job 8")
	assert.Contains(t, calls[0], refs[7])
	assert.Contains(t, calls[0], refs[8])
	assert.Contains(t, calls[0], "historical cancellation path seven")
	assert.Contains(t, calls[0], "historical cancellation path eight")
	assert.Less(t, strings.Index(calls[0], "Job 7"), strings.Index(calls[0], "Scope comment 7"))
	assert.Less(t, strings.Index(calls[0], "Scope comment 7"), strings.Index(calls[0], "Job 8"))
	assert.Contains(t, out, "Fix both\ncancellation paths")
	assert.Empty(t, repo.Run("status", "--porcelain"))
}

func TestFixPlanOnlyBatchPropagatesPlanningAgentLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind agent.LimitKind
	}{
		{name: "quota", kind: agent.LimitKindQuota},
		{name: "session", kind: agent.LimitKindSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			_ = clitest.NewMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}}).
				WithReview(7, "High: cancellation not checked").
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
				}).Build()

			a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				return "", fmt.Errorf("quota exceeded")
			}}
			classifyCalls := 0
			var classifiedAgent, classifiedMessage string
			opts := fixOptions{
				planOnly: true,
				quiet:    true,
				classify: func(name, message string) agent.LimitClassification {
					classifyCalls++
					classifiedAgent, classifiedMessage = name, message
					return agent.LimitClassification{Kind: tc.kind, Agent: name, Message: message}
				},
			}

			_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
				return runFixBatch(
					cmd, []int64{7}, "", false, false, false, 1,
					opts, &fixSessionTracker{base: a, out: io.Discard},
				)
			})

			require.Error(t, err)
			var limitErr *agentLimitError
			require.ErrorAs(t, err, &limitErr)
			assert.Equal(t, tc.kind, limitErr.Classification.Kind)
			assert.Equal(t, 1, classifyCalls)
			assert.Equal(t, "test", classifiedAgent)
			assert.Contains(t, classifiedMessage, "planning agent: quota exceeded")
		})
	}
}

func TestFixPlanOnlyBatchPropagatesFetchErrors(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ids        []int64
		recheck    bool
	}{
		{"job", "fetch job 7", []int64{7, 8}, false},
		{"incomplete", "job 7 is not complete (status: failed)", []int64{7, 8}, false},
		{"review", "fetch review 7", []int64{7}, false},
		{"review recheck", "fetch review 7", []int64{7}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			var reads atomic.Int32
			_ = clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "7", r.URL.Query().Get("id"))
					if tc.name == "job" {
						clitest.WriteJobs(w, nil)
						return
					}
					status := storage.JobStatusDone
					if tc.name == "incomplete" {
						status = storage.JobStatusFailed
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: status, Agent: "test"}})
				}).
				WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) {
					if tc.recheck && reads.Add(1) == 1 {
						clitest.WriteJSON(w, storage.Review{Output: "High: cancellation missing"})
						return
					}
					http.Error(w, "temporary fetch failure", http.StatusBadGateway)
				}).Build()

			_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
				return runFixBatch(cmd, tc.ids, "", false, false, false, 0, fixOptions{planOnly: true, quiet: true, openOnly: tc.recheck}, &fixSessionTracker{base: agent.NewTestAgent(), out: io.Discard})
			})

			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestFixPlanFailureStopsImplementation(t *testing.T) {
	for _, mode := range []string{"empty", "error"} {
		t.Run(mode, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{})
			clitest.PatchServerAddr(t, ts.URL)
			calls := 0
			a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				calls++
				if mode == "empty" {
					return "", nil
				}
				if mode == "error" {
					return "", fmt.Errorf("provider temporarily unavailable")
				}
				return "", nil
			}}
			cfg := config.DefaultConfig()
			cfg.DefaultMaxPromptSize = 1000
			planning, implementation := "Analyze cancellation", "## Review Findings\n\nMissing cancellation check"
			cmd, _ := clitest.NewTestCmd(t)
			_, err := planFix(t.Context(), cmd, repo.Dir, &fixSessionTracker{base: a}, planning, implementation, []int64{7}, fixOptions{plan: true}, cfg)
			require.Error(t, err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, state.Closes())
			assert.Zero(t, state.Enqueues())
			assert.Empty(t, repo.Run("status", "--porcelain"))
		})
	}
}

func TestFixPlanCompletePromptTransport(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".roborev.toml"), []byte("max_prompt_size = 1000\n"), 0o600))
	repo.Run("add", ".roborev.toml")
	repo.Run("commit", "-m", "Set prompt transport threshold")
	findings := "High: cancellation not checked " + strings.Repeat("context ", 500)
	plan := strings.TrimSpace("Check cancellation before claiming work " + strings.Repeat("step ", 500))
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: findings, OnJobs: func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, Agent: "test"}})
	}})
	clitest.PatchServerAddr(t, ts.URL)
	var paths []string
	calls := 0
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, dir, ref, p string, _ io.Writer) (string, error) {
		calls++
		const prefix = "Read the complete task prompt from "
		require.True(t, strings.HasPrefix(p, prefix))
		quoted, _, _ := strings.Cut(strings.TrimPrefix(p, prefix), " and carry out")
		path, err := strconv.Unquote(quoted)
		require.NoError(t, err)
		rel, err := filepath.Rel(dir, path)
		require.NoError(t, err)
		assert.True(t, filepath.IsLocal(rel))
		paths = append(paths, path)
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(body), findings)
		if calls == 1 {
			return plan, nil
		}
		assert.Contains(t, string(body), "## Plan\n\n"+plan)
		return "No changes required", nil
	}}
	cmd, _ := clitest.NewTestCmd(t)
	require.NoError(t, fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 7, fixOptions{plan: true}, &fixSessionTracker{base: a, out: io.Discard}))
	assert.Equal(t, 2, calls)
	for _, path := range paths {
		_, err := os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	assert.Empty(t, repo.Run("status", "--porcelain"))
}
