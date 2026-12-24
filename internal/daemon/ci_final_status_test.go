package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func TestCIPanelFinalStatusRecoveryAfterRestart(t *testing.T) {
	for _, scenario := range []string{"review", "suppressed", "no review", "stale claim", "superseded", "removed repository"} {
		t.Run(scenario, func(t *testing.T) {
			assert := assert.New(t)
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.Repos = []string{"acme/api"}
			comments := h.CaptureComments()
			spec := jobtest.JobSpec{Agent: "test", Status: "done", Output: "No issues found."}
			wantFinal := jobtest.CapturedStatus{Repo: "acme/api", SHA: "head-a", State: "success", Desc: "Review complete"}
			wantComments := 1
			if scenario == "suppressed" {
				clean := false
				h.Cfg.CI.CommentWhenClean = &clean
				wantComments = 0
			}
			if scenario == "no review" {
				spec = jobtest.JobSpec{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}
				wantFinal.State, wantFinal.Desc = "error", "No review output"
				wantComments = 0
			}
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a", []jobtest.JobSpec{spec})
			h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			attempts := 0
			h.Poller.SetCommitStatusFn = func(repo, sha, state, desc string) error {
				attempts++
				assert.Equal(wantFinal, jobtest.CapturedStatus{Repo: repo, SHA: sha, State: state, Desc: desc})
				return errors.New("GitHub unavailable")
			}
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
			require.Equal(t, 1, attempts)
			require.Len(t, *comments, wantComments)
			posted, err := cistore.GetCIPanelByRunUUID(h.DB, panel.PanelRunUUID)
			require.NoError(t, err)
			require.NotNil(t, posted.PostedAt, "comment finalization survives status failure")
			if scenario == "stale claim" {
				h.backdatePanelPostClaim(t, panel.ID)
			}
			if scenario == "superseded" {
				server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
				_, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
				require.NoError(t, err, "a failed status write releases ownership for a successor")
				require.NoError(t, server.Close())
			}

			var dbPath string
			require.NoError(t, h.DB.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&dbPath))
			require.NoError(t, h.DB.Close())
			db, err := storage.Open(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			if scenario == "removed repository" {
				h.Cfg.CI.Repos = nil
			}
			poller := cipoll.NewCIPoller(db, daemontest.NewStaticConfig(h.Cfg), nil)
			poller.RepoResolver.CanonicalRepoFn = nil
			poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
				return []cipoll.GhPR{{Number: 7, HeadRefOid: "head-a"}}, nil
			}
			poller.PostPRCommentFn = h.Poller.PostPRCommentFn
			server := newServerWithLogs(db, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			var statuses []jobtest.CapturedStatus
			poller.SetCommitStatusFn = func(repo, sha, state, desc string) error {
				// An in-flight final write must finish before a successor owns this HEAD.
				response := serveHuma(t, server, http.MethodPost, "/api/job/rerun",
					[]byte(fmt.Sprintf(`{"job_id":%d}`, synth.ID)))
				assert.Equal(http.StatusConflict, response.Code, response.Body.String())
				statuses = append(statuses, jobtest.CapturedStatus{Repo: repo, SHA: sha, State: state, Desc: desc})
				return nil
			}
			poller.Poll(t.Context())
			var want []jobtest.CapturedStatus
			if scenario != "superseded" && scenario != "removed repository" {
				want = []jobtest.CapturedStatus{wantFinal}
			}
			assert.Equal(want, statuses)
			assert.Len(*comments, wantComments, "status retry must not repost the comment")
			poller.Poll(t.Context())
			assert.Equal(want, statuses, "acknowledged or superseded statuses must not retry")
			assert.Len(*comments, wantComments)
		})
	}
}
