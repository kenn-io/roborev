package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func getPanelComment(t *testing.T, server *Server, run uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/panel/comment?panel_run="+run.String(), nil))
	return w
}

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
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/panel/enqueue", map[string]any{
		"repo_path": repo.Path(), "git_ref": base + ".." + head,
		"members":   []any{map[string]any{"name": "reviewer", "agent": "comment-member", "review_prompt": "Review.", "review_settings": map[string]any{}}},
		"synthesis": map[string]any{"agent": "test", "min_severity": "medium"},
	}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var panel daemonapi.PanelEnqueueResponse
	testutil.DecodeJSON(t, w, &panel)

	assert.Equal(http.StatusNotFound, getPanelComment(t, server, uuid.New()).Code)
	assert.Equal(http.StatusConflict, getPanelComment(t, server, panel.PanelRunUUID).Code, "an unfinished panel has no comment")
	for range 2 {
		job, err := db.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, job)
		server.workerPool.ProcessJob(jobtest.TestWorkerID, job)
	}

	w = getPanelComment(t, server, panel.PanelRunUUID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body PanelCommentOutput
	testutil.DecodeJSON(t, w, &body.Body)
	comment := body.Body.Comment
	assert.True(strings.HasPrefix(comment, github.CommentMarker+"\n"), comment)
	assert.Equal(1, strings.Count(comment, github.CommentMarker))
	assert.Contains(comment, "## roborev: Combined Review (`"+head[:7]+"`)")
	assert.Contains(comment, "**Verdict:** Changes require fixes before merge.")
	assert.Contains(comment, "- `file.txt:1`: Data loss.")
	assert.NotContains(comment, "Slow path.", "findings below min_severity stay out of the comment")
	assert.Contains(comment, "Reviewers: comment-member |")
}

func TestPanelCommentEndsForPanelsWithoutSynthesis(t *testing.T) {
	const skipReason = "nothing to review: the diff is empty"
	for _, tc := range []struct {
		name       string
		finish     func(t *testing.T, server *Server, panel daemonapi.PanelEnqueueResponse)
		wantStatus storage.JobStatus
		wantCode   int
		check      func(t *testing.T, comment string)
	}{
		{
			name: "every reviewer skipped",
			finish: func(t *testing.T, server *Server, panel daemonapi.PanelEnqueueResponse) {
				for _, id := range panel.MemberJobIDs {
					_, err := server.db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'skipped', skip_reason = ? WHERE id = ?`, skipReason, id)
					require.NoError(t, err)
				}
				require.NoError(t, server.db.MaybeReleasePanelSynthesis(panel.PanelRunUUID))
				processNextJob(t, server)
			},
			wantStatus: storage.JobStatusSkipped, wantCode: http.StatusOK,
			check: func(t *testing.T, comment string) {
				assert.Equal(t, 2, strings.Count(comment, "Review skipped: "+skipReason), comment)
			},
		},
		{
			name: "synthesis failed after long reviews",
			finish: func(t *testing.T, server *Server, panel daemonapi.PanelEnqueueResponse) {
				for range len(panel.MemberJobIDs) + 1 {
					processNextJob(t, server)
				}
			},
			wantStatus: storage.JobStatusFailed, wantCode: http.StatusOK,
			check: func(t *testing.T, comment string) {
				assert.LessOrEqual(t, len(comment), review.MaxCommentLen)
				assert.True(t, strings.HasSuffix(comment, review.CommentTruncSuffix))
			},
		},
		{
			name: "canceled",
			finish: func(t *testing.T, server *Server, panel daemonapi.PanelEnqueueResponse) {
				require.NoError(t, server.db.CancelJob(panel.ID))
			},
			wantStatus: storage.JobStatusCanceled, wantCode: http.StatusGone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.SetDataDir(t)
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			head := repo.CommitFile("file.txt", "target\n", "target")
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "long-member", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				return `{"schema_version":4,"summary":"One problem","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"` +
					strings.Repeat("long ", review.MaxCommentLen/5) + `","fix":"Fix it.","file":null,"start_line":null,"end_line":null}]}`, nil
			}})
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "failing-synthesis", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				return "", errors.New("context window exceeded")
			}})
			member := func(name string) map[string]any {
				return map[string]any{"name": name, "agent": "long-member", "review_prompt": "Review.", "review_settings": map[string]any{}}
			}
			w := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/panel/enqueue", map[string]any{
				"repo_path": repo.Path(), "git_ref": head,
				"members": []any{member("first"), member("second")}, "synthesis": map[string]any{"agent": "failing-synthesis"},
			}))
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			var panel daemonapi.PanelEnqueueResponse
			testutil.DecodeJSON(t, w, &panel)
			tc.finish(t, server, panel)
			synthesis, err := db.GetJobByID(panel.ID)
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, synthesis.Status, synthesis.Error)

			w = getPanelComment(t, server, panel.PanelRunUUID)
			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.check == nil {
				return
			}
			var body PanelCommentOutput
			testutil.DecodeJSON(t, w, &body.Body)
			assert.True(t, strings.HasPrefix(body.Body.Comment, github.CommentMarker+"\n"))
			tc.check(t, body.Body.Comment)
		})
	}
}

func processNextJob(t *testing.T, server *Server) {
	t.Helper()
	job, err := server.db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	server.workerPool.ProcessJob(jobtest.TestWorkerID, job)
}
