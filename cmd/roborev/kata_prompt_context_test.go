package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

const kataCLIRefutation = "Refuted: the handler already checks the input."

func TestKataShowSelectors(t *testing.T) {
	var queries []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/ping" {
			fmt.Fprint(w, `{"ok":true,"service":"roborev","version":"test"}`)
			return
		}
		queries = append(queries, r.URL.Query())
		fmt.Fprint(w, `{"review_uuid":"","document_hash":"","state":"complete","expired":false,"roots":[],"comments":[]}`)
	}))
	t.Cleanup(server.Close)
	oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
	t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint })
	reviewID := uuid.New().String()
	run := func(args ...string) error {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs(append([]string{"--server", server.URL, "kata", "show"}, args...))
		return root.Execute()
	}
	for _, tc := range []struct {
		args []string
		want url.Values
	}{
		{[]string{reviewID}, url.Values{"review_uuid": {reviewID}}},
		{[]string{"abc1"}, url.Values{"issue": {"abc1"}}},
		{[]string{"reviews#abc1"}, url.Values{"issue": {"reviews#abc1"}}},
		{[]string{"12", "--issue", "--project", "reviews"}, url.Values{"issue": {"12"}, "project": {"reviews"}}},
	} {
		queries = nil
		require.NoError(t, run(tc.args...), tc.args)
		require.Len(t, queries, 1, tc.args)
		assert.Equal(t, tc.want, queries[0], tc.args)
	}
	for _, args := range [][]string{{reviewID, "--project", "reviews"}, {"0"}} {
		queries = nil
		err := run(args...)
		var exit *exitError
		require.ErrorAs(t, err, &exit, args)
		assert.Equal(t, 4, exit.code, args)
		assert.Empty(t, queries, args)
	}
}

var kataPromptJob = storage.ReviewJob{ID: 99, Status: storage.JobStatusDone, Agent: "test", JobType: storage.JobTypeReview, GitRef: "abc123"}

// kataPromptDaemon serves job 99's failing review and its Kata discussion. mode
// selects the Kata behavior: enabled; no-route, a daemon without the
// publication route; disabled, a daemon whose Kata connection is off; error;
// missing-error, a failed search reported as a missing publication; or
// older-daemon, which ignores review_uuid and so returns the job's current
// review after a rerun replaced the selected one.
func kataPromptDaemon(t *testing.T, mode string, job storage.ReviewJob, reads *int) {
	t.Helper()
	reviewID := uuid.New()
	const output = "## Issues\n- High: missing input check"
	newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{job}})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, storage.Review{JobID: 99, UUID: &reviewID, Agent: "test", Output: output, VerdictBool: testutil.ReviewFixtureVerdict(output)})
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/kata/publication", func(w http.ResponseWriter, r *http.Request) {
			*reads++
			assert.Equal(t, "99", r.URL.Query().Get("job_id"))
			assert.Equal(t, reviewID.String(), r.URL.Query().Get("review_uuid"))
			returned, state, message := reviewID, "complete", ""
			switch mode {
			case "no-route":
				http.NotFound(w, r)
				return
			case "disabled":
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]any{"title": "Conflict", "status": http.StatusConflict, "detail": daemon.KataConnectionDisabledDetail})
				return
			case "error":
				http.Error(w, "kata unreachable", http.StatusBadGateway)
				return
			case "missing-error":
				state, message = "missing", "publication search failed"
			case "older-daemon":
				returned = uuid.New()
			}
			writeJSON(w, map[string]any{
				"review_uuid": returned.String(), "document_hash": "hash", "state": state, "message": message, "expired": false, "roots": []any{},
				"comments": []any{map[string]any{"uid": "reply-uid", "author": "teammate", "reply_kind": "refute", "body": kataCLIRefutation}},
			})
		}).Build()
}

func TestFixPromptsIncludeKataDiscussion(t *testing.T) {
	for _, tc := range []struct {
		mode        string
		reads       int
		refutation  bool
		unavailable bool
	}{
		{"enabled", 1, true, false},
		{"no-route", 1, false, false},
		{"disabled", 1, false, false},
		{"error", 1, false, true},
		{"missing-error", 1, false, true},
		{"older-daemon", 1, false, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			assert := assert.New(t)
			var reads int
			kataPromptDaemon(t, tc.mode, kataPromptJob, &reads)
			repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
			tester := agent.NewTestAgent()
			cmd, output := newTestCmd(t)
			require.NoError(t, fixSingleJob(cmd, repo.Dir, 99, fixOptions{agentName: "test", reasoning: "fast"}, &fixSessionTracker{base: tester, out: io.Discard}))
			calls := tester.Calls()
			require.NotEmpty(t, calls)
			assert.Contains(calls[0].Prompt, "missing input check")
			assert.Equal(tc.refutation, strings.Contains(calls[0].Prompt, kataCLIRefutation))
			assert.Equal(tc.unavailable, strings.Contains(calls[0].Prompt, "Kata discussion unavailable"))
			assert.NotContains(output.String(), kataCLIRefutation, "the terminal shows the stored findings")
			assert.Equal(tc.reads, reads)
		})
	}

	t.Run("batch", func(t *testing.T) {
		var reads int
		kataPromptDaemon(t, "enabled", kataPromptJob, &reads)
		repo := createTestRepo(t, map[string]string{"main.go": "package main\n"})
		tester := agent.NewTestAgent()
		cmd, output := newTestCmd(t)
		roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
		require.NoError(t, processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, fixOptions{agentName: "test", reasoning: "fast"}, &fixSessionTracker{base: tester, out: io.Discard}))
		calls := tester.Calls()
		require.NotEmpty(t, calls)
		assert.Contains(t, calls[0].Prompt, kataCLIRefutation)
		assert.Contains(t, output.String(), "missing input check")
		assert.NotContains(t, output.String(), kataCLIRefutation, "the terminal shows the stored findings")
		assert.Equal(t, 1, reads)
	})
}

func TestRefinePlanPromptIncludesKataDiscussion(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	head := repo.CommitFile("next.go", "package source\n", "Add next source")
	verdict := "F"
	job := kataPromptJob
	job.GitRef, job.Branch, job.Verdict = head, strings.TrimSpace(repo.Run("branch", "--show-current")), &verdict
	var reads int
	kataPromptDaemon(t, "enabled", job, &reads)
	var prompt string
	name := "refine-plan-kata-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		prompt = p
		return "Plan", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })
	_, err := runWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		return runRefinePlanOnly(cmd, refineOptions{planOnly: true, quiet: true, since: base, agentName: name})
	})
	require.NoError(t, err)
	assert.Contains(t, prompt, "missing input check")
	assert.Contains(t, prompt, kataCLIRefutation)
	assert.Equal(t, 1, reads)
}
