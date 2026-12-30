package daemon

import (
	"context"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
)

func TestProcessClassifyJobLinkedWorktree(t *testing.T) {
	daemontest.SetupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	classifier := &jobtest.FakeSchemaAgent{NameValue: "linked-classifier"}
	agent.RegisterForTest(t, classifier)
	linked := filepath.Join(t.TempDir(), "linked")
	tc.GitRepo.RunGit("worktree", "add", "--detach", linked)
	tc.GitRepo.WriteFile(".roborev.toml", `classify_model = "main-model"`)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`
classify_model = "linked-model"
design_agent = "test"
design_model = "linked-design-model"
`), 0o644))
	cfg := config.DefaultConfig()
	cfg.ClassifyAgent = classifier.Name()
	tc.reconfigurePool(cfg)
	srv := &Server{db: tc.DB}
	require.NoError(t, srv.enqueueClassifyJob(&storage.ReviewJob{
		RepoID: tc.Repo.ID, GitRef: tc.GitRepo.HeadSHA(), WorktreePath: linked,
	}))
	job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	classifier.ClassifyFn = func(context.Context) (jsontext.Value, error) {
		running, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, "linked-model", running.Model)
		return []byte(`{"design_review":true,"reason":"new package"}`), nil
	}
	tc.Pool.ProcessClassifyJob(t.Context(), jobtest.TestWorkerID, job)
	after, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert := assert.New(t)
	require.Equal(t, storage.JobStatusQueued, after.Status, "%s: %s", after.SkipReason, after.Error)
	assert.Equal(storage.JobTypeReview, after.JobType)
	assert.Equal("test", after.Agent)
	assert.Equal("linked-design-model", after.Model)
	assert.Equal(linked, after.WorktreePath)
}
