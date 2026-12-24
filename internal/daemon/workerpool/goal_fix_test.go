package workerpool

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
)

func TestGoalWorkerHonorsQuotaCooldown(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	c.Pool.CfgGetter.Config().DefaultBackupAgent = ""
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, Agent: "test", GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, ReviewType: "goal", Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	c.Pool.cooldownAgent("test", time.Now().Add(time.Hour))
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	completed, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusFailed, completed.Status)
	assert.Contains(t, completed.Error, "quota cooldown")
}
