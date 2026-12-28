package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestBudgetRoutingRerunRestoresAgent(t *testing.T) {
	for _, selected := range []string{"", "gemini"} {
		t.Run("selected="+selected, func(t *testing.T) {
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)
			cfg, now := configureUnpricedBudgetRouting(t, tc)
			cfg.DefaultAgent = "codex"
			cfg.DefaultModel = "primary-model"
			cfg.DefaultBackupAgent = "gemini"
			cfg.DefaultBackupModel = "backup-model"
			activity, err := events.NewActivityLog(filepath.Join(t.TempDir(), "activity.log"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, activity.Close()) })
			tc.Pool.ActivityLog = activity
			job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "codex")
			job.Model = "primary-model"
			job.BackupAgent = "gemini"
			job.BackupModel = "backup-model"
			_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET model=?,backup_agent=?,backup_model=? WHERE id=?`,
				job.Model, job.BackupAgent, job.BackupModel, job.ID)
			require.NoError(t, err)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
			done := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			require.Equal(t, "gemini", done.Agent)
			var startedAgent string
			for _, entry := range activity.Recent() {
				if entry.Event == "job.started" {
					startedAgent = entry.Details["agent"]
				}
			}
			assert.Equal("gemini", startedAgent)

			// A new day is below the reserve threshold. Exercise the rerun API
			// so model resolution and persisted agent restoration agree.
			cfg.Budget.ReserveFloorCents = 20
			tc.Pool.BudgetRouter.Now = func() time.Time { return now.AddDate(0, 0, 1) }
			server := NewServer(tc.DB, cfg, "")
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			subscriberID, events := server.broadcaster.Subscribe("")
			defer server.broadcaster.Unsubscribe(subscriberID)
			req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{
				JobID: job.ID, Agent: selected,
			})
			w := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			rerun, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, rerun)
			wantAgent, wantModel := "codex", "primary-model"
			if selected != "" {
				wantAgent, wantModel = "gemini", "backup-model"
			}
			assert.Equal(wantAgent, rerun.Agent)
			require.Len(t, events, 1)
			assert.Equal(wantAgent, (<-events).Agent)
			assert.Equal(wantModel, rerun.Model)
			assert.Equal("gemini", rerun.BackupAgent)
			assert.Equal("backup-model", rerun.BackupModel)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, rerun)
			done = tc.assertJobStatus(t, rerun.ID, storage.JobStatusDone)
			assert.Equal(wantAgent, done.Agent)
			assert.Equal(wantModel, done.Model)
		})
	}
}
