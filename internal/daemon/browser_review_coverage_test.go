package daemon

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestBrowserReviewProjectionOmitsFileCoverage(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.CreateTestRepo(t, db)
	job := testutil.CreateCompletedReview(t, db, repo.ID, "coverage-api", "test", "PASS")
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET reviewed_file_count = 0, excluded_file_count = 3 WHERE job_id = ?`, job.ID)
	require.NoError(t, err)
	loopbackResponse := serveHuma(t, server, http.MethodGet,
		fmt.Sprintf("/api/review?job_id=%d", job.ID), nil)
	require.Equal(t, http.StatusOK, loopbackResponse.Code)
	assert.Contains(t, loopbackResponse.Body.String(), "file_coverage")

	browserResponse := httptest.NewRecorder()
	serveBrowserReview(browserResponse, httptest.NewRequestWithContext(t.Context(),
		http.MethodGet, "/api/review?job_id="+fmt.Sprint(job.ID), nil,
	), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(loopbackResponse.Body.Bytes())
	}))
	assert.Equal(t, http.StatusOK, browserResponse.Code)
	assert.NotContains(t, browserResponse.Body.String(), "file_coverage")
}
