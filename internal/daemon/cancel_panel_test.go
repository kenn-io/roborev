package daemon

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/testutil"
)

// panelRunOpts returns enqueue options for one panel run: memberCount members
// named m0, m1, ... and a synthesis, each a copy of base stamped with a new run
// UUID. EnqueuePanelRun assigns the panel roles and the synthesis job type.
func panelRunOpts(base storage.EnqueueOpts, memberCount int) ([]storage.EnqueueOpts, storage.EnqueueOpts) {
	runUUID := uuid.New()
	base.PanelRunUUID = &runUUID
	members := make([]storage.EnqueueOpts, memberCount)
	for i := range members {
		members[i] = base
		members[i].PanelMemberName = fmt.Sprintf("m%d", i)
		members[i].PanelMemberIndex = i
	}
	return members, base
}

// enqueueServerPanelRun builds a panel run (members queued, synthesis blocked)
// directly against the server's DB and returns the run UUID, member jobs, and
// the synthesis job.
func enqueueServerPanelRun(
	t *testing.T, db *storage.DB, memberCount int,
) (uuid.UUID, []*storage.ReviewJob, *storage.ReviewJob) {
	t.Helper()
	gitRepo := testutil.NewTestRepoWithCommit(t)
	sha := gitRepo.HeadSHA()
	repo, err := db.GetOrCreateRepo(gitRepo.Path())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	opts, synthesis := panelRunOpts(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "test",
		JobType: storage.JobTypeReview, PanelName: "panel",
	}, memberCount)
	members, synth, err := db.EnqueuePanelRun(opts, synthesis)
	require.NoError(t, err)
	require.Len(t, members, memberCount)
	require.NotNil(t, synth)
	return *synthesis.PanelRunUUID, members, synth
}

func enqueueServerCIPanelRun(
	t *testing.T, db *storage.DB, memberCount int,
) (*cistore.CIPanel, []*storage.ReviewJob, *storage.ReviewJob) {
	t.Helper()
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)

	opts := make([]storage.EnqueueOpts, 0, memberCount)
	for i := range memberCount {
		opts = append(opts, storage.EnqueueOpts{
			RepoID:           repo.ID,
			GitRef:           "base..headsha",
			Agent:            "test",
			JobType:          storage.JobTypeRange,
			PanelName:        "ci",
			PanelMemberName:  "member",
			PanelMemberIndex: i,
		})
	}
	synthesis := storage.EnqueueOpts{
		RepoID:  repo.ID,
		GitRef:  "base..headsha",
		Agent:   "test",
		JobType: storage.JobTypeSynthesis,
	}
	created, members, synth, err := cistore.CreateCIPanelRun(db, "acme/api", 17, "headsha", opts, synthesis)
	require.NoError(t, err)
	require.True(t, created, "CI panel should be created")
	panel, err := cistore.GetCIPanelByPRSHA(db, "acme/api", 17, "headsha")
	require.NoError(t, err)
	return panel, members, synth
}

func TestCancelSynthesisCascades(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	runUUID, members, synth := enqueueServerPanelRun(t, db, 2)

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: synth.ID},
	})
	require.NoError(t, err)

	for _, m := range members {
		got, err := db.GetJobByID(m.ID)
		require.NoError(t, err)
		assert.Equal(storage.JobStatusCanceled, got.Status, "member should be canceled")
	}
	gotSynth, err := db.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusCanceled, gotSynth.Status, "synthesis should be canceled")
	_ = runUUID
}

func TestCancelSynthesisCascadesAfterRequestEnds(t *testing.T) {
	server, db, _ := newTestServer(t)
	_, members, synth := enqueueServerPanelRun(t, db, 2)

	// A client that disconnects after sending the cancel ends the request
	// context before the handler loads the job.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := server.humaCancelJob(ctx, &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: synth.ID},
	})
	require.NoError(t, err)

	for _, m := range members {
		got, err := db.GetJobByID(m.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusCanceled, got.Status, "member should be canceled")
	}
}

func TestCancelSynthesisBroadcastsEveryCanceledJob(t *testing.T) {
	server, db, _ := newTestServer(t)
	_, members, synth := enqueueServerPanelRun(t, db, 2)
	_, eventCh := server.broadcaster.Subscribe("")

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: synth.ID},
	})
	require.NoError(t, err)

	wantIDs := map[int64]struct{}{
		synth.ID:      {},
		members[0].ID: {},
		members[1].ID: {},
	}
	for range 3 {
		select {
		case event := <-eventCh:
			assert.Equal(t, "review.canceled", event.Type)
			assert.Contains(t, wantIDs, event.JobID)
			assert.NotEmpty(t, event.Repo)
			assert.NotEmpty(t, event.RepoName)
			assert.Equal(t, synth.GitRef, event.SHA)
			delete(wantIDs, event.JobID)
		case <-time.After(time.Second):
			require.FailNow(t, "timed out waiting for review.canceled events")
		}
	}
	assert.Empty(t, wantIDs)
}

func TestCancelCISynthesisRetiresPanelMapping(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	panel, members, synth := enqueueServerCIPanelRun(t, db, 1)

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: synth.ID},
	})
	require.NoError(t, err)

	gotSynth, err := db.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusCanceled, gotSynth.Status, "synthesis should be canceled")
	gotMember, err := db.GetJobByID(members[0].ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusCanceled, gotMember.Status, "member should be canceled")

	_, err = cistore.GetActiveCIPanelByPRSHA(db, "acme/api", 17, "headsha")
	require.ErrorIs(t, err, sql.ErrNoRows, "canceled synthesis must not leave an active CI panel")
	gotPanel, err := cistore.GetCIPanelByPRSHA(db, "acme/api", 17, "headsha")
	require.NoError(t, err)
	assert.Equal(panel.ID, gotPanel.ID)
	assert.Nil(gotPanel.PostedAt, "canceled panel is not marked posted")
	assert.NotNil(gotPanel.RetiredAt, "canceled panel is retired for throttle memory")
	jobtest.AssertPanelRetireReason(t, db, panel.ID, "canceled")
	attempt, err := cistore.GetReviewAttempt(db, "acme/api", 17, "headsha")
	require.NoError(t, err)
	assert.Nil(attempt, "canceled CI panel deletes the reserved retry attempt")
}

func TestCancelQueuedMemberReleasesSynthesis(t *testing.T) {
	server, db, _ := newTestServer(t)

	runUUID, members, _ := enqueueServerPanelRun(t, db, 1)

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: members[0].ID},
	})
	require.NoError(t, err)

	got, err := db.GetJobByID(members[0].ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusCanceled, got.Status, "member should be canceled")

	synth, err := db.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	assert.False(t, synth.ClaimBlocked, "synthesis should be released immediately")
}

func TestCancelMemberDoesNotCascade(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	runUUID, members, _ := enqueueServerPanelRun(t, db, 2)

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: members[0].ID},
	})
	require.NoError(t, err)

	canceled, err := db.GetJobByID(members[0].ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusCanceled, canceled.Status, "canceled member")

	other, err := db.GetJobByID(members[1].ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusQueued, other.Status, "other member stays queued")

	synth, err := db.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	assert.True(synth.ClaimBlocked, "synthesis stays blocked while a member is alive")
}

func TestCancelGoalReviewBroadcastsGoalEvent(t *testing.T) {
	server, db, _ := newTestServer(t)
	job := createTestGoalReviewJob(t, db, t.TempDir())
	_, events := server.broadcaster.Subscribe("")

	_, err := server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: job.ID},
	})
	require.NoError(t, err)

	var event daemonapi.Event
	select {
	case event = <-events:
	default:
	}
	assert.Equal(t, "goal_review.canceled", event.Type)
	assert.Equal(t, job.ID, event.JobID)
	assert.Empty(t, events, "cancel should emit one goal-review event")
}

// TestListPanelRunReturnsFullRun verifies a panel_run expansion is not truncated
// at the default 50-row limit: a run with more than 50 rows returns every member
// plus the synthesis when the caller provides no explicit limit.
func TestListPanelRunReturnsFullRun(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	// 51 members + 1 synthesis = 52 rows, above the default 50-row cap.
	const memberCount = 51
	runUUID, _, _ := enqueueServerPanelRun(t, db, memberCount)

	// Mirror huma's query defaults for a request that omits id/limit/offset.
	out, err := server.humaListJobs(t.Context(), &daemonapi.ListJobsInput{
		ID:       -1,
		PanelRun: runUUID,
		Limit:    limitNotProvided,
		Offset:   -1,
	})
	require.NoError(t, err)
	assert.Len(out.Body.Jobs, memberCount+1, "full run returned, not truncated at 50")
	assert.False(out.Body.HasMore, "a limitless panel_run query has no further pages")
	for _, j := range out.Body.Jobs {
		assert.Equal(&runUUID, j.PanelRunUUID)
	}
}
