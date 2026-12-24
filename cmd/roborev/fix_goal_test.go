package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestFixGoalReviewClosure(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		mode       string
		args       []string
		wantCalls  []string
		wantErr    string
		startDirty bool
		wantDirty  bool
		wantClosed []int64
	}{
		{name: "completed", mode: "commit", args: []string{"1"}, wantCalls: []string{"thread/start"}, wantClosed: []int64{1}},
		{name: "already passing", mode: "complete", args: []string{"2"}},
		{
			name: "completed mixed batch", mode: "commit", args: []string{"--batch", "1", "2", "3"},
			wantClosed: []int64{1, 3}, wantCalls: []string{"thread/start"},
		},
		{
			name: "resumed fix uses the fix objective", mode: "resume", args: []string{"--resume", "1", "3"},
			wantCalls: []string{"thread/start", "thread/resume"},
		},
		{
			name: "failed turn", mode: "failed", args: []string{"1"},
			wantCalls: []string{"thread/start"}, wantErr: "turn failed",
		},
		{
			name: "blocked initial goal leaves edits and review open", mode: "edit-blocked", args: []string{"1"},
			wantCalls: []string{"thread/start"}, wantErr: "goal stopped with status blocked", wantDirty: true,
		},
		{
			name: "unsupported goal leaves existing edits and review open", mode: "unsupported", args: []string{"1"},
			wantCalls: []string{"thread/start"}, wantErr: "requires a Codex CLI with Goal mode",
			startDirty: true, wantDirty: true,
		},
		{
			name: "blocked batch stops before next batch", mode: "blocked",
			args:      []string{"--batch-size", "2", "1", "2", "3", "4"},
			wantCalls: []string{"thread/start"}, wantErr: "error in batch 1",
		},
		{
			name: "quota warning for a single fix", mode: "limited", args: []string{"1"},
			wantCalls: []string{"thread/start"}, wantErr: "agent codex hit a quota limit",
		},
		{
			name: "quota warning for a batch", mode: "limited", args: []string{"--batch", "1", "3"},
			wantCalls: []string{"thread/start"}, wantErr: "agent codex hit a quota limit",
		},
		{
			name: "blocked commit retry leaves edits and review open", mode: "retry", args: []string{"1"},
			wantCalls: []string{"thread/start", "thread/resume"}, wantErr: "commit goal failed", wantDirty: true,
		},
		{
			name: "quota warning for a commit retry", mode: "retry-limited", args: []string{"1"},
			wantCalls: []string{"thread/start", "thread/resume"}, wantErr: "agent codex hit a quota limit", wantDirty: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			data := t.TempDir()
			t.Setenv("ROBOREV_TEST_CODEX_FIX_GOAL", tc.mode)
			logPath := filepath.Join(data, "threads.log")
			t.Setenv("ROBOREV_TEST_CODEX_FIX_GOAL_LOG", logPath)
			require.NoError(t, os.WriteFile(logPath, nil, 0o600))
			repo := clitest.NewGitRepo(t)
			ref := repo.CommitFile("calculator.txt", "incorrect\n", "Add calculator fixture")
			if tc.startDirty {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "calculator.txt"), []byte("existing edit\n"), 0o600))
			}
			jobs := make([]storage.ReviewJob, 4)
			for i := range jobs {
				jobs[i] = storage.ReviewJob{ID: int64(i + 1), Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: ref}
			}
			closed := make(chan int64, len(jobs))
			clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					if sha := r.URL.Query().Get("git_ref"); sha != "" {
						// The post-commit hook already queued the fix review.
						clitest.WriteJobs(w, []storage.ReviewJob{{ID: 5, GitRef: sha, Status: storage.JobStatusQueued}})
						return
					}
					id, err := strconv.Atoi(r.URL.Query().Get("id"))
					if err != nil || id < 1 || id > len(jobs) {
						http.Error(w, "unexpected job query", http.StatusBadRequest)
						return
					}
					clitest.WriteJSON(w, map[string]any{"jobs": jobs[id-1 : id]})
				}).
				WithReview(1, "F1: incorrect result").
				WithReview(2, "No issues found.").
				WithReview(3, "F2: missing test").
				WithReview(4, "F3: wrong input").
				WithHandler("/api/review/close", func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						JobID  int64 `json:"job_id"`
						Closed bool  `json:"closed"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					assert.True(req.Closed)
					closed <- req.JobID
					w.WriteHeader(http.StatusOK)
				}).Build()
			// The mock daemon sets the CLI's isolated data directory.
			cfg := "codex_cmd = " + strconv.Quote(executable) + "\n"
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(cfg), 0o600))

			out, err := clitest.RunWithOutput(t, repo.Dir, func(parent *cobra.Command) error {
				cmd := fixCmd()
				cmd.SetContext(parent.Context())
				cmd.SetOut(parent.OutOrStdout())
				cmd.SetErr(parent.OutOrStdout())
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				cmd.SetArgs(append([]string{"--agent", "codex", "--goal"}, tc.args...))
				return cmd.Execute()
			})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			close(closed)
			var closedJobs []int64
			for id := range closed {
				closedJobs = append(closedJobs, id)
			}
			assert.Equal(tc.wantClosed, closedJobs)
			calls, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.Equal(strings.Join(tc.wantCalls, "\n"), strings.TrimSpace(string(calls)))
			assert.Equal(tc.wantDirty, strings.Contains(out, "The working tree has uncommitted changes"))
			assert.NotContains(out, "Changes were made but not committed")
			assert.Equal(tc.wantDirty, repo.Run("status", "--porcelain") != "")
		})
	}
}

func TestFixAgentLimitRetainsDiagnostics(t *testing.T) {
	providerResult := agent.LimitClassification{Kind: agent.LimitKindQuota, Agent: "codex"}
	failure := agent.WithLimitClassification(errors.New("Codex reported that the account is out of credits"), providerResult)
	got := classifyFixAgentError(agent.NewCodexAgent(""), failure, agent.ClassifyLimit)
	providerResult.Message = failure.Error()
	assert.Equal(t, providerResult, got)
}

// fakeCodexFixGoal runs as a child process of the fix command tests and
// implements the App Server requests required by a fresh or resumed goal.
func fakeCodexFixGoal(mode string) error {
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	notify := func(method string, params map[string]any) error {
		params["threadId"] = "fixture-thread"
		return encoder.Encode(map[string]any{"method": method, "params": params})
	}
	goal := func(status string) map[string]any {
		return map[string]any{"goal": map[string]string{"status": status}}
	}
	var resuming bool
	for {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Status    string `json:"status"`
				Objective string `json:"objective"`
			} `json:"params"`
		}
		if err := decoder.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var result any = struct{}{}
		switch req.Method {
		case "initialized":
			continue
		case "initialize", "thread/goal/clear":
		case "thread/start", "thread/resume":
			resuming = req.Method == "thread/resume"
			log, err := os.OpenFile(os.Getenv("ROBOREV_TEST_CODEX_FIX_GOAL_LOG"), os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(log, req.Method)
			if err := errors.Join(err, log.Close()); err != nil {
				return err
			}
			result = map[string]any{"thread": map[string]string{"id": "fixture-thread"}}
		case "thread/goal/get":
			result = goal("complete")
		case "thread/goal/set":
			if req.Params.Status == "paused" {
				if mode == "unsupported" {
					if err := encoder.Encode(map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32601, "message": "unknown method"},
					}); err != nil {
						return err
					}
					continue
				}
				want := fixGoalObjective
				if resuming && (mode == "retry" || mode == "retry-limited") {
					want = commitGoalObjective
				}
				if req.Params.Objective != want {
					return fmt.Errorf("unexpected goal objective for resume=%t: %q", resuming, req.Params.Objective)
				}
			}
			result = goal(req.Params.Status)
		case "turn/start":
			if mode == "commit" || mode == "edit-blocked" || (mode == "retry" || mode == "retry-limited") && !resuming {
				if err := os.WriteFile("calculator.txt", []byte("corrected\n"), 0o600); err != nil {
					return err
				}
			}
			if mode == "commit" {
				if err := exec.CommandContext(context.Background(), "git", "commit", "-am", "Correct calculator").Run(); err != nil {
					return err
				}
			}
			result = map[string]any{"turn": map[string]string{"status": "inProgress"}}
		default:
			return fmt.Errorf("unexpected request %s", req.Method)
		}
		if err := encoder.Encode(map[string]any{"id": req.ID, "result": result}); err != nil {
			return err
		}
		if req.Method == "thread/goal/set" && req.Params.Status == "active" {
			goalStatus, turnStatus := "complete", "completed"
			switch {
			case mode == "failed":
				goalStatus, turnStatus = "active", "failed"
			case mode == "blocked", mode == "edit-blocked", mode == "retry" && resuming:
				goalStatus = "blocked"
			case mode == "limited", mode == "retry-limited" && resuming:
				goalStatus = "usageLimited"
			}
			if err := notify("thread/goal/updated", goal(goalStatus)); err != nil {
				return err
			}
			if err := notify("turn/completed", map[string]any{"turn": map[string]string{"status": turnStatus}}); err != nil {
				return err
			}
		}
	}
}
