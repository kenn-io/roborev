package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleEnqueueRejectsStrictToolsWithUnsupportedAgent(t *testing.T) {
	const agentName = "strict-tools-enqueue"
	agent.RegisterForTest(t, &jobtest.StructuredWorkerTestAgent{NameValue: agentName})
	repoDir := t.TempDir()
	testutil.InitTestGitRepo(t, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))

	db, _ := testutil.OpenTestDBWithDir(t)
	server := NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir, GitRef: "HEAD", Agent: agentName, ReviewType: "custom",
	}))

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "does not support strict review tools")
	queued, _, _, _, _, _, _, _, _ := db.GetJobCounts()
	assert.Zero(t, queued)
}

func TestRerunWithAgentThatCannotEnforceStrictToolsKeepsReview(t *testing.T) {
	server, db, repoDir := newTestServer(t)
	const current, unsupported, supported = "strict-rerun-current", "strict-rerun-unsupported", "strict-rerun-supported"
	agent.RegisterForTest(t, &jobtest.StrictWorkerTestAgent{StructuredWorkerTestAgent: &jobtest.StructuredWorkerTestAgent{NameValue: current}})
	agent.RegisterForTest(t, &jobtest.StructuredWorkerTestAgent{NameValue: unsupported})
	agent.RegisterForTest(t, &jobtest.StrictWorkerTestAgent{StructuredWorkerTestAgent: &jobtest.StructuredWorkerTestAgent{NameValue: supported}})
	testutil.InitTestGitRepo(t, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))

	repo, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)
	sha := testutil.GetHeadSHA(t, repoDir)
	commit, err := db.GetOrCreateCommit(repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: sha, Agent: current, ReviewType: "custom",
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("test-worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, current, "prompt", "the stored findings"))

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID, Agent: unsupported}))

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "does not support strict review tools")
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Output, "the stored findings")

	w = serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID, Agent: supported}))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rerunID := decodeRerunJobID(t, w)
	require.NotEqual(t, job.ID, rerunID)
	rerun, err := db.GetJobByID(rerunID)
	require.NoError(t, err)
	assert.Equal(t, supported, rerun.Agent)
	assert.Equal(t, storage.JobStatusQueued, rerun.Status)
	origReview, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, origReview.Output, "the stored findings")
}

func TestPanelRerunKeepsFrozenToolPolicy(t *testing.T) {
	server, db, _ := newTestServer(t)
	oldRunUUID, members, synth := enqueueServerPanelRun(t, db, 1)
	_, err := db.ExecContext(t.Context(),
		"UPDATE review_jobs SET review_type = 'custom', panel_member_config_json = ? WHERE id = ?",
		`{"name":"member","tools":{"mode":"read-only","mcp":{}}}`, members[0].ID,
	)
	require.NoError(t, err)
	member, err := db.GetJobByID(members[0].ID)
	require.NoError(t, err)
	// The type no longer declares tools; the queued member keeps its policy.
	require.NoError(t, os.WriteFile(filepath.Join(member.RepoPath, ".roborev.toml"),
		[]byte("[review.types.custom]\ntemplate = \"custom.md\"\n"), 0o644))

	_, rerunMembers := rerunAndLoadNewRun(t, server, db, oldRunUUID, synth.ID)
	require.Len(t, rerunMembers, 1)
	cfg := config.DefaultConfig()
	settings, err := workerpool.ReviewJobSettings(t.Context(), &rerunMembers[0], member.RepoPath, cfg)
	require.NoError(t, err)
	assert.Equal(t, &config.ReviewToolPolicy{Mode: "read-only", MCP: map[string][]string{}}, settings.Tools)
}
