package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGoalReviewCannotParentCodeFix(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.RunGit("commit", "--allow-empty", "-m", "Initial test commit")
	record, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: record.ID, Agent: "test", GitRef: "snapshot-digest", JobType: storage.JobTypeGoalReview, ReviewType: "goal"})
	require.NoError(t, err)
	_, err = db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "frozen prompt", "- medium: spec.md:1: Clarify the requirement"))
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/fix", daemonapi.FixJobRequest{ParentJobID: job.ID}))
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "goal reviews")
	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}
