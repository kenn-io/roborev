package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSuppliedPanelBuildsOmittedPrompts(t *testing.T) {
	testenv.SetDataDir(t)
	assert := assert.New(t)
	server, db, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewGuidelines = "DAEMON_GUIDELINES"
	cfg.ExcludePatterns = []string{"kept.go"}
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile(".roborev.toml", "review_guidelines = 'REPO_GUIDELINES'\nexclude_patterns = ['kept.go']\n", "policy")
	head := repo.CommitFiles(map[string]string{
		"kept.go": "package kept // KEPT_CHANGE\n", "dropped.go": "package dropped // DROPPED_CHANGE\n",
	}, "COMMIT_SUBJECT")
	prompts := make(map[string][]string)
	for _, name := range []string{"built-security", "built-general"} {
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, text string, _ io.Writer) (string, error) {
			prompts[name] = append(prompts[name], text)
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		}})
	}
	settings := map[string]any{"exclude_patterns": []string{"dropped.go"}}
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/panel/enqueue", map[string]any{
		"repo_path": repo.Path(), "git_ref": base + ".." + head,
		"members": []any{
			map[string]any{"name": "security", "agent": "built-security", "review_type": "security", "instructions": "MEMBER_INSTRUCTIONS", "review_settings": settings},
			map[string]any{"name": "general", "agent": "built-general", "review_settings": settings},
		},
		"context": map[string]any{
			"guidelines":   "CALLER_GUIDELINES",
			"pull_request": map[string]any{"title": "PR_TITLE", "description": "PR_DESCRIPTION"},
			"additional":   "PR_DISCUSSION",
		},
		"synthesis": map[string]any{"agent": "test"},
	}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var panel daemonapi.PanelEnqueueResponse
	testutil.DecodeJSON(t, w, &panel)

	runPanel := func() {
		for range 3 {
			job, err := db.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, job)
			server.workerPool.ProcessJob(jobtest.TestWorkerID, job)
			finished, err := db.GetJobByID(job.ID)
			require.NoError(t, err)
			require.Equal(t, storage.JobStatusDone, finished.Status, finished.Error)
		}
	}
	runPanel()
	security, general := prompts["built-security"][0], prompts["built-general"][0]
	for _, text := range []string{security, general} {
		for _, want := range []string{"CALLER_GUIDELINES", "PR_TITLE", "PR_DESCRIPTION", "PR_DISCUSSION", "COMMIT_SUBJECT", "KEPT_CHANGE"} {
			assert.Contains(text, want)
		}
		for _, unwanted := range []string{"REPO_GUIDELINES", "DAEMON_GUIDELINES", "DROPPED_CHANGE"} {
			assert.NotContains(text, unwanted)
		}
	}
	assert.Contains(security, prompt.GetSystemPrompt("built-security", config.ReviewTypeSecurity))
	assert.NotContains(general, prompt.GetSystemPrompt("built-security", config.ReviewTypeSecurity))
	assert.Equal(1, strings.Count(security, "MEMBER_INSTRUCTIONS"))
	assert.NotContains(general, "MEMBER_INSTRUCTIONS")

	_, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: panel.ID}})
	require.NoError(t, err)
	runPanel()
	assert.Equal([]string{security, security}, prompts["built-security"])
	assert.Equal([]string{general, general}, prompts["built-general"])
}

func TestSuppliedPanelSplitsOnlyBuiltPromptsTooLargeToRead(t *testing.T) {
	for _, built := range []bool{true, false} {
		t.Run(fmt.Sprintf("built=%t", built), func(t *testing.T) {
			testenv.SetDataDir(t)
			assert := assert.New(t)
			server, db, _ := newTestServer(t)
			server.configWatcher.Config().DefaultMaxPromptSize = 1 // Deliver every prompt as a file.
			repo := testutil.NewGitRepo(t)
			base := repo.CommitFile("README.md", "base\n", "base")
			head := repo.CommitFiles(map[string]string{"a.go": "package a\n", "b.go": "package b\n"}, "add files")
			var reviewed []string
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "split-panel-member", ReviewFn: func(_ context.Context, _, _, text string, _ io.Writer) (string, error) {
				path, err := strconv.QuotedPrefix(strings.TrimPrefix(text, "Read the complete task prompt from "))
				if err != nil {
					return "", err
				}
				if path, err = strconv.Unquote(path); err != nil {
					return "", err
				}
				content, err := os.ReadFile(path)
				if err != nil {
					return "", err
				}
				if strings.Count(string(content), "diff --git") > 1 {
					return `{"schema_version":4,"summary":"Too long to read.","verdict":"unable_to_review","findings":[]}`, nil
				}
				reviewed = append(reviewed, string(content))
				return string(testutil.ReviewFixtureJSON("No issues found.")), nil
			}})
			member := map[string]any{"name": "reviewer", "agent": "split-panel-member", "instructions": "MEMBER_INSTRUCTIONS", "review_settings": map[string]any{}}
			if !built {
				member["review_prompt"] = "Review.\n\n```diff\n" + repo.Run("diff", base, head) + "\n```\n"
			}
			request := map[string]any{
				"request_id": "3f0f9c52-55c5-4f0c-9d55-0a3f5f1f7f11",
				"repo_path":  repo.Path(), "git_ref": base + ".." + head,
				"members": []any{member}, "synthesis": map[string]any{"agent": "test"},
			}
			enqueue := func() daemonapi.PanelEnqueueResponse {
				w := httptest.NewRecorder()
				server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/panel/enqueue", request))
				require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
				var panel daemonapi.PanelEnqueueResponse
				testutil.DecodeJSON(t, w, &panel)
				return panel
			}
			panel := enqueue()
			for {
				job, err := db.ClaimJob(jobtest.TestWorkerID)
				require.NoError(t, err)
				if job == nil {
					break
				}
				server.workerPool.ProcessJob(jobtest.TestWorkerID, job)
			}
			original, err := db.GetJobByID(panel.MemberJobIDs[0])
			require.NoError(t, err)
			synthesis, err := db.GetJobByID(panel.ID)
			require.NoError(t, err)
			if !built {
				assert.Equal(storage.JobStatusFailed, original.Status)
				assert.Empty(reviewed)
				return
			}
			assert.Equal(reviewplan.SplitReviewReason, original.SkipReason)
			assert.Equal(storage.JobStatusDone, synthesis.Status, synthesis.Error)
			require.Len(t, reviewed, 2)
			assert.Contains(reviewed[0], "+package a")
			assert.Contains(reviewed[1], "+package b")
			for _, part := range reviewed {
				assert.Equal(1, strings.Count(part, "MEMBER_INSTRUCTIONS"))
			}
			assert.Equal(panel.MemberJobIDs, enqueue().MemberJobIDs, "a retry still returns the submitted members")
		})
	}
}
