package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleFixJobPlanEnvelope(t *testing.T) {
	fixture := setupFixJobFixture(t, "planning-repo", "test-revision")
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/fix", daemonapi.FixJobRequest{ParentJobID: fixture.reviewJob.ID, PlanFirst: true, Prompt: "Preserve cancellation behavior"})
	w := httptest.NewRecorder()
	fixture.server.httpServer.Handler.ServeHTTP(w, req)
	assertHandlerStatus(t, w, http.StatusCreated)
	var job storage.ReviewJob
	testutil.DecodeJSON(t, w, &job)
	stored, err := fixture.db.GetJobByID(job.ID)
	require.NoError(t, err)
	planning, implementation, planned, err := prompt.DecodeFixPlan(stored.Prompt)
	require.NoError(t, err)
	assert.True(t, planned)
	assert.Contains(t, planning, "Fix Plan Request")
	assert.Contains(t, planning, fixture.reviewJob.GitRef)
	assert.Contains(t, planning, "Preserve cancellation behavior")
	assert.Contains(t, implementation, "FAIL: issues found")
}
