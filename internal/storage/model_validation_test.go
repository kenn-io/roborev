package storage

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestJobFailureAndCommandLineRedactURLCredentials(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123", "Author", "subject", time.Now())
	require.NoError(t, err)

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   commit.SHA,
		Agent:    "test",
	})
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	require.NoError(t, db.MarkJobAgentInvoked(
		job.ID, "worker-1",
		"claude --model sonnet@https://user:cmdsecret@proxy.example.com/v1",
	))
	updated, err := db.FailJob(
		job.ID, "worker-1",
		"agent failed: model sonnet@https://user:errsecret@proxy.example.com/v1 is not available",
	)
	require.NoError(t, err)
	require.True(t, updated)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.NotContains(t, stored.CommandLine, "cmdsecret")
	assert.Contains(t, stored.CommandLine, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, stored.Error, "errsecret")
	assert.Contains(t, stored.Error, "https://REDACTED@proxy.example.com/v1")
}

func TestEnqueueRejectsCredentialedACPSnapshotModel(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "def456", "Author", "subject", time.Now())
	require.NoError(t, err)

	_, err = db.EnqueueJob(EnqueueOpts{
		RepoID:                repo.ID,
		CommitID:              commit.ID,
		GitRef:                commit.SHA,
		Agent:                 "acp.custom",
		PanelMemberConfigJSON: `{"acp":{"custom":{"Model":"sonnet@https://user:snap1@proxy.example.com"}}}`,
	})
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "snap1")

	_, err = db.EnqueueJob(EnqueueOpts{
		RepoID:                repo.ID,
		CommitID:              commit.ID,
		GitRef:                commit.SHA,
		Agent:                 "acp.custom",
		PanelMemberConfigJSON: `{"acp":{"custom":{"model":"https://user:snap2@proxy.example.com"}}}`,
	})
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "snap2")

	goodJob, err := db.EnqueueJob(EnqueueOpts{
		RepoID:                repo.ID,
		CommitID:              commit.ID,
		GitRef:                commit.SHA,
		Agent:                 "acp.custom",
		PanelMemberConfigJSON: `{"acp":{"custom":{"Model":"sonnet@https://proxy.example.com:8443"}}}`,
	})
	require.NoError(t, err)
	assert.Positive(t, goodJob.ID)
}

func TestInsertExperimentAssignmentRejectsUnusedCredentialedModel(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	unitUUID := uuid.New()

	err = InsertExperimentAssignmentTx(t.Context(), db, ReviewUnitJob, unitUUID, &ExperimentAssignmentInput{
		ExperimentID:        "exp-cred",
		Arm:                 "experiment",
		SubjectHash:         "subject-hash",
		DefinitionHash:      "def-hash",
		DefinitionJSON:      `{"config":{"unused_backup_model":"sonnet@https://user:expsecret@proxy.example.com"}}`,
		EffectiveConfigHash: "eff-hash",
		EffectiveConfigJSON: `{"Agent":"test","Model":""}`,
	}, machineID, time.Now())
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "expsecret")

	err = InsertExperimentAssignmentTx(t.Context(), db, ReviewUnitJob, unitUUID, &ExperimentAssignmentInput{
		ExperimentID:        "exp-cred-eff",
		Arm:                 "experiment",
		SubjectHash:         "subject-hash",
		DefinitionHash:      "def-hash",
		DefinitionJSON:      `{"config":{"review_agent":"test"}}`,
		EffectiveConfigHash: "eff-hash",
		EffectiveConfigJSON: `{"Agent":"acp.custom","Model":"","PanelMemberConfigJSON":"{\"acp\":{\"custom\":{\"Model\":\"https://user:effsecret@proxy.example.com\"}}}"}`,
	}, machineID, time.Now())
	require.ErrorIs(t, err, config.ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "effsecret")
}

func TestClassifySkipAndReviewInvocationRedactURLCredentials(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "ghi789", "Author", "subject", time.Now())
	require.NoError(t, err)

	classifyID, err := db.EnqueueAutoDesignJob(EnqueueOpts{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     commit.SHA,
		JobType:    JobTypeClassify,
		ReviewType: "design",
	})
	require.NoError(t, err)
	require.Positive(t, classifyID)

	claimed, err := db.ClaimJob("worker-classify")
	require.NoError(t, err)
	require.Equal(t, classifyID, claimed.ID)

	require.NoError(t, db.MarkClassifyAsSkippedDesign(
		classifyID,
		"worker-classify",
		"proxy failed at https://user:skipsecret@proxy.example.com/v1",
		"dial https://user:detailsecret@proxy.example.com/v1: connection refused",
	))
	storedClassify, err := db.GetJobByID(classifyID)
	require.NoError(t, err)
	assert.NotContains(t, storedClassify.SkipReason, "skipsecret")
	assert.Contains(t, storedClassify.SkipReason, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, storedClassify.Error, "detailsecret")
	assert.Contains(t, storedClassify.Error, "https://REDACTED@proxy.example.com/v1")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   commit.SHA,
		Agent:    "test",
	})
	require.NoError(t, err)
	claimedJob, err := db.ClaimJob("worker-inv")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimedJob.ID)

	claimedJob.Model = "sonnet@https://user:modelsecret@proxy.example.com/v1"
	inv, err := db.BeginReviewInvocation(t.Context(), claimedJob, "test")
	require.NoError(t, err)
	assert.NotContains(t, inv.Model, "modelsecret")
	assert.Contains(t, inv.Model, "https://REDACTED@proxy.example.com/v1")

	finishedAt := time.Now().UTC()
	inv.FinishedAt = &finishedAt
	inv.Status = "failed"
	inv.Model = "sonnet@https://user:finishmodel@proxy.example.com/v1"
	inv.Error = "request to https://user:inverr@proxy.example.com/v1 failed"
	inv.UsageError = "usage from https://user:usageerr@proxy.example.com/v1 failed"
	require.NoError(t, db.FinishReviewInvocation(t.Context(), inv))

	listed, err := db.ListReviewInvocations(t.Context(), job.ID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.NotContains(t, listed[0].Model, "finishmodel")
	assert.Contains(t, listed[0].Model, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, listed[0].Error, "inverr")
	assert.Contains(t, listed[0].Error, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, listed[0].UsageError, "usageerr")
	assert.Contains(t, listed[0].UsageError, "https://REDACTED@proxy.example.com/v1")
}
