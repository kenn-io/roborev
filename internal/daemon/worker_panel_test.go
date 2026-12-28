package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

// memberSpec describes one panel member to enqueue in a test run.
type memberSpec struct {
	name         string
	reviewType   string
	agent        string
	instructions string
	timeout      string
	nonVoting    bool
	allowFailure bool
}

// enqueuePanelRun builds and enqueues a panel run (members + gated synthesis)
// for the given members against the repo HEAD. It returns the run UUID, the
// member jobs, and the synthesis job.
func enqueuePanelRun(
	t *testing.T, tc *workerTestContext, panelName string, members []memberSpec,
) (uuid.UUID, []*storage.ReviewJob, *storage.ReviewJob) {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	runUUID := uuid.New()
	opts := make([]storage.EnqueueOpts, 0, len(members))
	for i, m := range members {
		cfgJSON, err := json.Marshal(config.ResolvedMember{
			Name:         m.name,
			ReviewType:   m.reviewType,
			Index:        i,
			Agent:        m.agent,
			Instructions: m.instructions,
			Timeout:      m.timeout,
			NonVoting:    m.nonVoting,
			AllowFailure: m.allowFailure,
		})
		require.NoError(t, err)
		opts = append(opts, storage.EnqueueOpts{
			RepoID:                tc.Repo.ID,
			CommitID:              commit.ID,
			GitRef:                sha,
			Agent:                 m.agent,
			ReviewType:            m.reviewType,
			JobType:               storage.JobTypeReview,
			PanelRunUUID:          &runUUID,
			PanelRole:             storage.PanelRoleMember,
			PanelName:             panelName,
			PanelMemberName:       m.name,
			PanelMemberIndex:      i,
			PanelMemberConfigJSON: string(cfgJSON),
			NonVoting:             m.nonVoting,
		})
	}
	synthesis := storage.EnqueueOpts{
		RepoID:       tc.Repo.ID,
		CommitID:     commit.ID,
		GitRef:       sha,
		Agent:        "test",
		PanelRunUUID: &runUUID,
		PanelRole:    storage.PanelRoleSynthesis,
		PanelName:    panelName,
	}
	memberJobs, synthJob, err := tc.DB.EnqueuePanelRun(opts, synthesis)
	require.NoError(t, err)
	require.Len(t, memberJobs, len(members))
	require.NotNil(t, synthJob)
	return runUUID, memberJobs, synthJob
}

// registerCapturingAgent registers a FakeAgent that records the prompt it was
// handed into *captured and returns a clean "no issues" verdict.
func registerCapturingAgent(t *testing.T, name string, captured *string) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			*captured = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
}

// registerPassingAgent registers a FakeAgent that always returns a clean verdict.
func registerPassingAgent(t *testing.T, name string) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
}

// claimNext claims the next queued job, asserting one is available. ClaimJob
// skips the claim_blocked synthesis row, so this yields members only.
func claimNext(t *testing.T, tc *workerTestContext) *storage.ReviewJob {
	t.Helper()
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed, "expected a claimable member job")
	return claimed
}

func TestMemberInstructionsAppended(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	var captured string
	const agentName = "panel-member-capture"
	registerCapturingAgent(t, agentName, &captured)

	_, _, _ = enqueuePanelRun(t, tc, "security-panel", []memberSpec{
		{name: "auth-reviewer", agent: agentName, instructions: "Focus on auth boundaries."},
	})

	claimed := claimNext(t, tc)
	tc.Pool.processJob(testWorkerID, claimed)

	assert.Contains(captured, "Focus on auth boundaries.")
	assert.Contains(captured, "auth-reviewer")
	assert.Contains(captured, "Additional reviewer instructions")
}

func TestPanelMemberTimeoutOverridesDefaultJobTimeout(t *testing.T) {
	job := &storage.ReviewJob{
		PanelRole:             storage.PanelRoleMember,
		PanelMemberConfigJSON: `{"timeout":"90s"}`,
	}

	assert.Equal(t, 90*time.Second, resolveJobTimeoutDuration(job, 30))
}

func TestPanelMemberInvalidTimeoutFallsBackToDefaultJobTimeout(t *testing.T) {
	job := &storage.ReviewJob{
		PanelRole:             storage.PanelRoleMember,
		PanelMemberConfigJSON: `{"timeout":"later"}`,
	}

	assert.Equal(t, 30*time.Minute, resolveJobTimeoutDuration(job, 30))
}

func TestMemberInstructionsNotAppendedForNonPanelJob(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var captured string
	const agentName = "non-panel-capture"
	registerCapturingAgent(t, agentName, &captured)

	claimed := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)
	tc.Pool.processJob(testWorkerID, claimed)

	assert.NotContains(t, captured, "Additional reviewer instructions")
}

func TestReleaseOnLastMemberDone(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const agentName = "panel-pass"
	registerPassingAgent(t, agentName)

	runUUID, _, _ := enqueuePanelRun(t, tc, "two-member-panel", []memberSpec{
		{name: "m0", agent: agentName},
		{name: "m1", agent: agentName},
	})

	// First member done — one member still queued, synthesis stays blocked.
	first := claimNext(t, tc)
	tc.Pool.processJob(testWorkerID, first)
	tc.assertJobStatus(t, first.ID, storage.JobStatusDone)
	synth, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.True(synth.ClaimBlocked, "synthesis must stay blocked until all members terminal")

	// Second (last) member done — synthesis releases.
	second := claimNext(t, tc)
	tc.Pool.processJob(testWorkerID, second)
	tc.assertJobStatus(t, second.ID, storage.JobStatusDone)
	synth, err = tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.False(synth.ClaimBlocked, "synthesis must release after the last member is terminal")
}

func TestPanelMemberSavesTokenUsageBeforeRelease(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const agentName = "panel-member-token"
	agent.RegisterForTest(t, &sessionStreamingTestAgent{
		name:       agentName,
		streamLine: `{"type":"thread.started","thread_id":"member-session-123"}`,
	})

	runUUID, _, _ := enqueuePanelRun(t, tc, "member-token-panel", []memberSpec{
		{name: "m0", agent: agentName},
	})

	var fetchedSession string
	tc.Pool.tokenUsageFetcher = func(ctx context.Context, sessionID string) (*tokens.Usage, error) {
		fetchedSession = sessionID
		synth, err := tc.DB.GetSynthesisJob(runUUID)
		require.NoError(t, err)
		assert.True(synth.ClaimBlocked, "synthesis must stay blocked while member token usage is captured")
		return &tokens.Usage{CostUSD: 0.11, HasCost: true}, nil
	}

	member := claimNext(t, tc)
	tc.Pool.processJob(testWorkerID, member)

	updated := tc.assertJobStatus(t, member.ID, storage.JobStatusDone)
	assert.Equal("member-session-123", fetchedSession)
	assert.Contains(updated.TokenUsage, `"cost_usd":0.11`)
	synth, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.False(synth.ClaimBlocked, "synthesis releases after member token usage is captured")
}

func TestReleaseOnAllMembersFailed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	// Members use a FakeAgent so agent lookup succeeds; the failure is driven
	// through the real failOrRetryContext path, not the agent.
	const agentName = "panel-fail"
	registerPassingAgent(t, agentName)

	runUUID, _, _ := enqueuePanelRun(t, tc, "fail-panel", []memberSpec{
		{name: "m0", agent: agentName},
		{name: "m1", agent: agentName},
	})

	// Drive the first member to terminal failure via the real broadcastFailed
	// chokepoint: exhaust retries, then one non-retryable fail.
	first := claimNext(t, tc)
	first = tc.exhaustRetries(t, first, testWorkerID, agentName)
	tc.Pool.failOrRetryContext(t.Context(), testWorkerID, first, agentName, "terminal failure")
	tc.assertJobStatus(t, first.ID, storage.JobStatusFailed)
	synth, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.True(synth.ClaimBlocked, "synthesis stays blocked while a member is still alive")

	// Second member fails the same way — now all members terminal, release.
	second := claimNext(t, tc)
	second = tc.exhaustRetries(t, second, testWorkerID, agentName)
	tc.Pool.failOrRetryContext(t.Context(), testWorkerID, second, agentName, "terminal failure")
	tc.assertJobStatus(t, second.ID, storage.JobStatusFailed)
	synth, err = tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.False(synth.ClaimBlocked, "synthesis releases after the last member fails")
}

func TestPrebuiltPanelMemberStoresInstructionsOnce(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	const agentName = "prebuilt-member-capture"
	var prompts []string
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, reviewPrompt string, _ io.Writer) (string, error) {
			prompts = append(prompts, reviewPrompt)
			if len(prompts) == 1 {
				return "", errors.New("transient provider error")
			}
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	cfgJSON, err := json.Marshal(config.ResolvedMember{
		Name: "auth-reviewer", Agent: agentName, Instructions: "Focus on auth boundaries.",
	})
	require.NoError(t, err)
	runUUID := uuid.New()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	members, _, err := tc.DB.EnqueuePanelRun([]storage.EnqueueOpts{{
		RepoID: tc.Repo.ID, GitRef: "base.." + sha, Agent: agentName, JobType: storage.JobTypeRange,
		Prompt: "prebuilt CI prompt", PromptPrebuilt: true, Source: storage.JobSourceCI,
		PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleMember, PanelName: "security-panel",
		PanelMemberName: "auth-reviewer", PanelMemberConfigJSON: string(cfgJSON),
	}}, storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: "base.." + sha, Agent: "test",
		PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleSynthesis, PanelName: "security-panel",
	})
	require.NoError(t, err)

	tc.Pool.processJob(testWorkerID, claimNext(t, tc))
	tc.assertJobStatus(t, members[0].ID, storage.JobStatusQueued)
	tc.Pool.processJob(testWorkerID, claimNext(t, tc))
	tc.assertJobStatus(t, members[0].ID, storage.JobStatusDone)

	require.Len(t, prompts, 2)
	for _, sent := range prompts {
		assert.Equal(t, 1, strings.Count(sent, "Focus on auth boundaries."))
	}
	review, err := tc.DB.GetReviewByJobID(members[0].ID)
	require.NoError(t, err)
	assert.Equal(t,
		"prebuilt CI prompt\n\n## Additional reviewer instructions (panel: security-panel / member: auth-reviewer)\nFocus on auth boundaries.\n",
		review.Prompt)
}

func TestReleaseWhenMemberResultCannotBeStored(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const agentName = "panel-store-failure"
	registerPassingAgent(t, agentName)

	runUUID, _, _ := enqueuePanelRun(t, tc, "store-failure-panel", []memberSpec{
		{name: "m0", agent: agentName},
	})
	_, err := tc.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_review_insert BEFORE INSERT ON reviews
		BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	require.NoError(t, err)

	member := claimNext(t, tc)
	tc.Pool.processJob(testWorkerID, member)

	failed := tc.assertJobStatus(t, member.ID, storage.JobStatusFailed)
	assert.Contains(failed.Error, "store review: ")
	assert.Contains(failed.Error, "database or disk is full")
	synth, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.False(synth.ClaimBlocked, "synthesis must release once the member fails")
}
