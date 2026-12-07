package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/testutil"
)

func enableKataConnection(server *Server, fake *katafake.Server) {
	server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{
		Enabled: true, Endpoint: fake.URL(), APIKey: "synthetic-kata-credential",
		DefaultProject: "reviews", Teammate: "roborev",
	}
}

// kataAPIServer is a daemon whose Kata connection points at a fake Kata.
func kataAPIServer(t *testing.T) (*Server, *katafake.Server) {
	t.Helper()
	fake := katafake.New(t)
	server, _, _ := newTestServer(t)
	enableKataConnection(server, fake)
	return server, fake
}

// bindToReviews commits a Kata binding to repo and registers the alias Kata
// derives from its Git remote for project "reviews", as `kata init` does.
func bindToReviews(t *testing.T, repo *testutil.TestRepo, fake *katafake.Server) {
	t.Helper()
	repo.RunGit("remote", "add", "origin", "https://code.example/team/feature.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"reviews\"\n")
	fake.RegisterAlias("code.example/team/feature", 7)
}

// A goal review enqueued while the connection is on captures the bound
// project's open Kata graph through the API.
func TestGoalEnqueueCapturesTheOpenGraphThroughTheConnection(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "ab12", "Open requirement", "Body of the requirement")
	closed := fake.AddIssue(7, "cd34", "Finished", "")
	closed.Out.Status = "closed"
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)

	job := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), ReviewType: config.ReviewTypeGoal, Agent: "pi"})
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	require.NoError(t, err)
	assert.Equal(t, "reviews", snapshot.Project)
	require.Len(t, snapshot.Issues, 1)
	assert.Equal(t, "ab12", snapshot.Issues[0].ShortID)
	assert.Equal(t, "Body of the requirement", snapshot.Issues[0].Body)
	for _, r := range fake.Requests() {
		if r.Method != http.MethodGet {
			assert.Equal(t, "/api/v1/projects/resolve", r.Path, "capturing the graph writes nothing")
		}
	}
}

// default_project is where review hooks file issues for repositories with no
// binding. Its open issues are not requirements for those repositories.
func TestGoalEnqueueIgnoresTheDefaultProjectForAnUnboundRepository(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "ab12", "A requirement of another repository", "")
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())

	job := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), ReviewType: config.ReviewTypeGoal, Agent: "pi"})
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	require.NoError(t, err)
	assert.Empty(t, snapshot.Project)
	assert.Empty(t, snapshot.Issues)
	assert.Empty(t, fake.AllRequests(), "an unbound repository reads nothing from Kata")
}

func TestGoalGateCapturesTheOpenGraphThroughTheConnection(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "ab12", "Open requirement", "Body")
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("review_agent = \"pi\"\n"), 0o600))
	var seen goalreview.Snapshot
	server.workerPool.goalReviewRunner = goalReviewTestRunner(func(_ context.Context, snapshot goalreview.Snapshot, _ prompt.SnapshotResult) ([]goalreview.Finding, error) {
		seen = snapshot
		return nil, nil
	})
	server.workerPool.Start()

	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review", GoalGateRequest{RepoPath: repo.Path()}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "reviews", seen.Project)
	require.Len(t, seen.Issues, 1)
	assert.Equal(t, "ab12", seen.Issues[0].ShortID)
}

// An enabled but unusable connection stops the goal review of a bound
// repository, which fails closed when its ledger is unavailable. A repository
// with no binding does not use Kata and is reviewed as before.
func TestGoalEnqueueWithABrokenConnection(t *testing.T) {
	server, _, _ := newTestServer(t)
	registerGoalReviewPi(t, server.configWatcher.Config())
	server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: filepath.Join(t.TempDir(), "missing"), Teammate: "roborev"}

	bound := testutil.NewGitRepo(t)
	goalArtifacts(t, bound.Path())
	bound.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"reviews\"\n")
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{RepoPath: bound.Path(), ReviewType: config.ReviewTypeGoal, Agent: "pi"}))
	assert.GreaterOrEqual(t, w.Code, http.StatusBadRequest, w.Body.String())
	assert.Contains(t, w.Body.String(), "api_key_file")

	unbound := testutil.NewGitRepo(t)
	goalArtifacts(t, unbound.Path())
	job := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: unbound.Path(), ReviewType: config.ReviewTypeGoal, Agent: "pi"})
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	require.NoError(t, err)
	assert.Empty(t, snapshot.Project)
}
