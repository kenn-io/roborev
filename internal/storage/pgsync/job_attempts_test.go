package pgsync

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestJobAttemptRejectsPromptBuiltBeforeReplacement(t *testing.T) {
	t.Parallel()
	for _, registered := range []bool{false, true} {
		t.Run(map[bool]string{false: "before registration", true: "during prompt build"}[registered], func(t *testing.T) {
			t.Parallel()
			env := setupJobEnv(t, t.TempDir(), "superseded-prompt")
			job := storagetest.ClaimJob(t, env.db, "old-worker")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if registered {
				release, err := env.db.StartJobAttempt(ctx, job, "old-worker", cancel)
				require.NoError(t, err)
				defer release()
			}
			remote := PulledJob{
				UUID: *job.UUID, SourceMachineID: storagetest.TestUUID("new-owner"),
				GitRef: job.GitRef, Agent: "test", JobType: job.JobType, Status: "done",
				Prompt: "new attempt prompt", EnqueuedAt: job.EnqueuedAt.Add(time.Hour), UpdatedAt: time.Now(),
			}
			require.NoError(t, UpsertPulledJob(env.db, remote, job.RepoID, job.CommitID))
			if registered {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			} else {
				_, err := env.db.StartJobAttempt(ctx, job, "old-worker", cancel)
				require.ErrorIs(t, err, sql.ErrNoRows)
			}
			saved, err := env.db.SaveJobPromptForAttempt(t.Context(), job, "old-worker", "old built prompt", nil)
			require.NoError(t, err)
			assert.False(t, saved)
			called := false
			ran, err := env.db.RunJobAttempt(job, "old-worker", func() { called = true })
			require.NoError(t, err)
			assert.False(t, ran)
			assert.False(t, called, "obsolete attempt ran completion effects")
			current, err := env.db.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, "new attempt prompt", current.Prompt)
		})
	}
}

func TestPulledCanceledAttemptReleasesUnregisteredClaim(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "unregistered-claim")
	job := storagetest.ClaimJob(t, env.db, "old-worker")
	require.NoError(t, UpsertPulledJob(env.db, PulledJob{
		UUID: *job.UUID, SourceMachineID: storagetest.TestUUID("new-owner"), GitRef: job.GitRef,
		Agent: "test", JobType: job.JobType, Status: "canceled",
		EnqueuedAt: job.EnqueuedAt.Add(time.Hour), UpdatedAt: time.Now(),
	}, job.RepoID, job.CommitID))
	current, err := env.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, current.WorkerID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = env.db.StartJobAttempt(ctx, job, "old-worker", cancel)
	require.ErrorIs(t, err, sql.ErrNoRows)
	rerun, _, err := env.db.EnqueueRerunJob(t.Context(), job.ID, storage.EnqueueOpts{
		RepoID: job.RepoID, CommitID: job.CommitIDValue(), GitRef: job.GitRef, Agent: job.Agent,
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	assert.NotEqual(t, job.ID, rerun.ID)
}
