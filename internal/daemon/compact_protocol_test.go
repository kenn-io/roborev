package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCompactWorkerAtomicResult(t *testing.T) {
	daemontest.SetupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	source, m := compactProtocolSource(t, tc)
	sha := tc.GitRepo.CommitFile("guard.txt", "guard\n", "fixture")
	const name = "compact-protocol-fixture"
	a := &jobtest.CompactProtocolAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
		manifest, err := review.ParseCompactPrompt(prompt)
		require.NoError(t, err)
		require.NotNil(t, manifest)
		assert.Equal(t, m, *manifest)
		return `{"version":1,"summary":"checked","decisions":[{"id":"F1","status":"false_positive","reason":"guard exists","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
	}}
	agent.RegisterForTest(t, a)
	text, err := review.BuildCompactPrompt(m, "")
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: sha, Agent: name, JobType: storage.JobTypeCompact, Prompt: text, MinSeverity: "high"})
	require.NoError(t, err)
	subscriber, events := tc.Pool.Broadcaster.Subscribe("")
	defer tc.Pool.Broadcaster.Unsubscribe(subscriber)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	saved, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.NotContains(t, saved.Output, "dismissed high")
	assert.Contains(t, saved.Output, "retained low")
	assert.Equal(t, storage.VerdictFail, saved.Verdict())
	assert.Nil(t, saved.FileCoverage)
	jobLogBytes, err := os.ReadFile(joblog.JobLogPath(job.ID))
	require.NoError(t, err)
	assert.Contains(t, string(jobLogBytes), "retained low")
	sourceReview, err := tc.DB.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.True(t, sourceReview.Closed)
	found := false
	for len(events) > 0 {
		e := <-events
		if e.Type == "review.closed" && e.JobID == source.ID {
			found = true
			assert.True(t, e.SuppressHooks)
		}
	}
	assert.True(t, found)
	assert.Contains(t, string(a.Schema), "decisions")
	server := NewServer(tc.DB, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID, Agent: "test"})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	assertHandlerStatus(t, response, http.StatusConflict)
}
