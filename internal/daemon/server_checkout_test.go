package daemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleEnqueueIsolationDisablesReuse(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("file.txt", "base\n", "base")
	cfg := server.configWatcher.Config()
	cfg.ReuseReviewSession = new(true)
	cfg.IsolateReviews = true
	stored, err := db.GetOrCreateRepo(repo.Path(), config.ResolveRepoIdentity(repo.Path(), nil))
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(stored.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	prior, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: stored.ID, CommitID: commit.ID, GitRef: sha, Branch: "main", Agent: "test", Reasoning: "thorough", ReviewType: config.ReviewTypeDefault})
	require.NoError(t, err)
	_, err = db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NoError(t, db.SaveJobSessionID(prior.ID, jobtest.TestWorkerID, "prior-session"))
	require.NoError(t, testutil.CompleteReviewFixture(db, prior.ID, "test", "prompt", "No issues found."))
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: "HEAD", Branch: "main", Agent: "test"}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var job storage.ReviewJob
	testutil.DecodeJSON(t, w, &job)
	assert.Empty(t, job.SessionID)
	assert.Nil(t, job.ResumeSourceJobUUID)
	cfg.IsolateReviews = false
	w = serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: "HEAD", Branch: "main", Agent: "test"}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var reused storage.ReviewJob
	testutil.DecodeJSON(t, w, &reused)
	assert.Equal(t, "prior-session", reused.SessionID, "control: same review resumes when isolation is disabled")
	assert.Equal(t, prior.UUID, reused.ResumeSourceJobUUID)
}
