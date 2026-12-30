package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPanelCommentRendersFinishedPanel(t *testing.T) {
	testenv.SetDataDir(t)
	assert := assert.New(t)
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("file.txt", "before\n", "base")
	head := repo.CommitFile("file.txt", "after\n", "target")
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "comment-member", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return `{"schema_version":4,"summary":"Two problems","verdict":"fail","findings":[` +
			`{"severity":"high","kind":"defect","confidence":0.9,"problem":"Data loss.","fix":"Keep it.","file":"file.txt","start_line":1,"end_line":1},` +
			`{"severity":"low","kind":"defect","confidence":0.9,"problem":"Slow path.","fix":"Speed it up.","file":null,"start_line":null,"end_line":null}]}`, nil
	}})
	get := func(run uuid.UUID) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/panel/comment?panel_run="+run.String(), nil))
		return w
	}
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/panel/enqueue", map[string]any{
		"repo_path": repo.Path(), "git_ref": base + ".." + head,
		"members":   []any{map[string]any{"name": "reviewer", "agent": "comment-member", "review_prompt": "Review.", "review_settings": map[string]any{}}},
		"synthesis": map[string]any{"agent": "test", "min_severity": "medium"},
	}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var panel daemonapi.PanelEnqueueResponse
	testutil.DecodeJSON(t, w, &panel)

	assert.Equal(http.StatusNotFound, get(uuid.New()).Code)
	assert.Equal(http.StatusConflict, get(panel.PanelRunUUID).Code, "an unfinished panel has no comment")
	for range 2 {
		job, err := db.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, job)
		server.workerPool.ProcessJob(jobtest.TestWorkerID, job)
	}

	w = get(panel.PanelRunUUID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Comment string `json:"comment"`
	}
	testutil.DecodeJSON(t, w, &body)
	assert.Contains(body.Comment, "## roborev: Combined Review (`"+head[:7]+"`)")
	assert.Contains(body.Comment, "**Verdict:** Changes require fixes before merge.")
	assert.Contains(body.Comment, "- `file.txt:1`: Data loss.")
	assert.NotContains(body.Comment, "Slow path.", "findings below min_severity stay out of the comment")
	assert.Contains(body.Comment, "Reviewers: comment-member |")
}
